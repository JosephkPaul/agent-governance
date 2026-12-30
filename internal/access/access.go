// Package access admits agents to the gateway. It checks their credentials
// and state, limits how much they ask for, and ends their running requests when
// they are stopped.
package access

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
)

// Refusal says why a request was turned away. Every API renders it in its own
// error format.
type Refusal struct {
	Status     int
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (r *Refusal) Error() string { return r.Message }

// Refuse returns a refusal.
func Refuse(status int, code, format string, args ...any) *Refusal {
	return &Refusal{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

// Codes of refusals that callers test for.
const (
	Unauthenticated = "invalid_api_key"
	AgentBlocked    = "agent_blocked"
	RateLimited     = "rate_limit_exceeded"
	Lost            = "platform_unavailable"
)

// Caller is an agent whose credential was checked.
type Caller struct {
	Agent      *registry.Agent
	KeyID      string
	OnBehalfOf string            // the person the agent says it works for
	Rules      *control.Snapshot // the rules that apply to this request
}

// Gate admits agents.
type Gate struct {
	rules  *control.Watcher
	keys   *secrets.Keyring
	tokens *identity.Tokens
	limits config.Limits
	audit  *audit.Log
	log    *slog.Logger

	mu       sync.Mutex
	agents   map[string]*activity
	usedKeys map[string]time.Time
	refused  map[string]*repeated
}

// activity is what one agent is doing.
type activity struct {
	allowance float64 // requests that may start now
	counted   time.Time
	running   map[*running]struct{}
	seen      time.Time
	unsaved   bool
}

type running struct {
	keyID  string
	cancel context.CancelCauseFunc
}

// repeated counts equal refusals, so that an agent that does not give up fills
// neither the audit log nor the disk.
type repeated struct {
	last  time.Time
	count int
}

// New returns a gate that follows the watcher.
func New(rules *control.Watcher, keys *secrets.Keyring, tokens *identity.Tokens, limits config.Limits, log *audit.Log, logger *slog.Logger) *Gate {
	g := &Gate{
		rules: rules, keys: keys, tokens: tokens, limits: limits, audit: log, log: logger,
		agents: make(map[string]*activity), usedKeys: make(map[string]time.Time), refused: make(map[string]*repeated),
	}
	rules.OnChange(g.stopBlocked)
	return g
}

// Credential returns the credential that a request carries.
func Credential(r *http.Request) string {
	if scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
		return strings.TrimSpace(token)
	}
	return r.Header.Get("X-Api-Key")
}

// Authenticate finds the agent behind a key or an access token. It does not
// check whether the agent may run.
func (g *Gate) Authenticate(credential string) (*Caller, error) {
	rules := g.rules.Now()
	c, known, problem := g.identify(rules, credential)
	if problem == "" {
		return c, nil
	}
	g.record("key:"+known+problem, audit.Event{
		Kind: "access.refuse", Actor: "system", AgentID: agentID(c), Resource: "key:" + known, Decision: audit.Deny, Detail: map[string]any{"reason": problem},
	})
	return nil, Refuse(http.StatusUnauthorized, Unauthenticated, "%s", problem)
}

func agentID(c *Caller) string {
	if c == nil || c.Agent == nil {
		return ""
	}
	return c.Agent.ID
}

// identify returns the caller, the ID of the key if it is a real one, and what
// is wrong with the credential.
func (g *Gate) identify(rules *control.Snapshot, credential string) (*Caller, string, string) {
	if credential == "" {
		return nil, "", "Send an agent key as a bearer token."
	}
	c := &Caller{Rules: rules}
	keyID, secret, isKey := registry.ParseKey(credential)
	if !isKey {
		claims, err := g.tokens.Verify(credential)
		if err != nil {
			return nil, "", "The credential is not valid."
		}
		keyID, c.OnBehalfOf = claims.KeyID, claims.OnBehalfOf
		c.Agent = rules.Agents[claims.Subject]
		// Tokens carry whole seconds, so the comparison is made in seconds too.
		if c.Agent == nil || claims.IssuedAt.Before(c.Agent.TokensValidFrom.Truncate(time.Second)) {
			return nil, "", "The access token has been withdrawn."
		}
	}
	key := rules.Keys[keyID]
	switch {
	case key == nil && !isKey:
		return nil, keyID, "The key behind this access token has been revoked."
	case key == nil:
		return nil, "", "The agent key is unknown, expired, or revoked."
	case isKey && !g.keys.CheckSecret(secret, key.Hash):
		return nil, "", "The agent key is unknown, expired, or revoked."
	case !key.Valid(time.Now()) || rules.Agents[key.AgentID] == nil:
		return c, keyID, "The agent key has expired."
	case !isKey && key.AgentID != c.Agent.ID:
		return nil, keyID, "The credential is not valid."
	}
	c.Agent, c.KeyID = rules.Agents[key.AgentID], keyID
	return c, keyID, ""
}

// Admit checks a request and counts it. The returned context ends when the
// agent is stopped. Call done when the request is over.
func (g *Gate) Admit(ctx context.Context, credential string) (context.Context, *Caller, func(), error) {
	c, err := g.Authenticate(credential)
	if err != nil {
		return ctx, nil, nil, err
	}
	if why := c.Rules.Blocked(c.Agent.ID); why != "" {
		g.record("agent:"+c.Agent.ID+why, audit.Event{
			Kind: "access.refuse", Actor: "agent:" + c.Agent.ID, AgentID: c.Agent.ID, Resource: "agent:" + c.Agent.Slug, Decision: audit.Deny, Detail: map[string]any{"reason": why},
		})
		return ctx, nil, nil, blocked(c.Rules, why)
	}
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	// The rules may have changed since the credential was checked. From here on
	// stopBlocked waits for the lock and then finds this request.
	if err := stopped(g.rules.Now(), c.Agent.ID, c.KeyID); err != nil {
		return ctx, nil, nil, err
	}
	a := g.agents[c.Agent.ID]
	if a == nil {
		a = &activity{allowance: g.burst(), counted: now, running: make(map[*running]struct{})}
		g.agents[c.Agent.ID] = a
	}
	a.seen, a.unsaved = now, true
	g.usedKeys[c.KeyID] = now
	if perSecond := float64(g.limits.RequestsPerMinute) / 60; perSecond > 0 {
		a.allowance = min(a.allowance+now.Sub(a.counted).Seconds()*perSecond, g.burst())
		a.counted = now
		if a.allowance < 1 {
			r := Refuse(http.StatusTooManyRequests, RateLimited, "The agent sends more than %d requests per minute.", g.limits.RequestsPerMinute)
			r.RetryAfter = time.Duration(math.Ceil((1-a.allowance)/perSecond)) * time.Second
			return ctx, nil, nil, r
		}
	}
	if g.limits.Concurrency > 0 && len(a.running) >= g.limits.Concurrency {
		r := Refuse(http.StatusTooManyRequests, RateLimited, "The agent already has %d requests running.", len(a.running))
		r.RetryAfter = 2 * time.Second
		return ctx, nil, nil, r
	}
	a.allowance--
	ctx, cancel := context.WithCancelCause(ctx)
	run := &running{keyID: c.KeyID, cancel: cancel}
	a.running[run] = struct{}{}
	return ctx, c, func() {
		cancel(nil)
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(a.running, run)
	}, nil
}

// burst is the number of requests that an agent may start at once.
func (g *Gate) burst() float64 { return max(float64(g.limits.RequestsPerMinute)/4, 10) }

func blocked(rules *control.Snapshot, why string) *Refusal {
	if rules.Lost && !rules.Halted {
		r := Refuse(http.StatusServiceUnavailable, Lost, "The gateway cannot check or record anything at the moment, so it serves no agents. Try again soon.")
		r.RetryAfter = 5 * time.Second
		return r
	}
	return Refuse(http.StatusForbidden, AgentBlocked, "The gateway does not serve this agent: %s.", why)
}

// stopBlocked ends the requests of agents that were stopped and of keys that
// were revoked.
func (g *Gate) stopBlocked(rules *control.Snapshot) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, a := range g.agents {
		for run := range a.running {
			if err := stopped(rules, id, run.keyID); err != nil {
				run.cancel(err)
			}
		}
	}
}

// stopped returns why a request that was admitted may not go on.
func stopped(rules *control.Snapshot, agentID, keyID string) error {
	if why := rules.Blocked(agentID); why != "" {
		return blocked(rules, why)
	}
	if rules.Keys[keyID] == nil {
		return Refuse(http.StatusUnauthorized, Unauthenticated, "The agent key was revoked.")
	}
	return nil
}

// Running returns the number of requests in progress per agent.
func (g *Gate) Running() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int)
	for id, a := range g.agents {
		if len(a.running) > 0 {
			out[id] = len(a.running)
		}
	}
	return out
}

const (
	quiet    = time.Minute // between audit events about the same refusal
	forget   = time.Hour
	maxKinds = 10_000
)

// record writes an audit event for a refusal, at most one per minute for equal
// ones. The refusal stands whether or not the event can be stored.
func (g *Gate) record(key string, e audit.Event) {
	now := time.Now()
	g.mu.Lock()
	r := g.refused[key]
	if r == nil {
		if len(g.refused) >= maxKinds {
			clear(g.refused)
		}
		r = new(repeated)
		g.refused[key] = r
	}
	r.count++
	if now.Sub(r.last) < quiet {
		g.mu.Unlock()
		return
	}
	e.Detail["times"] = r.count
	r.last, r.count = now, 0
	g.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := g.audit.Append(ctx, e); err != nil {
			g.log.Error("cannot store an audit event", "kind", e.Kind, "error", err)
		}
	}()
}

// Seen returns when agents and keys were used since the last call, and forgets
// agents that have been quiet for long.
func (g *Gate) Seen() (agents, keys map[string]time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	agents = make(map[string]time.Time)
	for id, a := range g.agents {
		if a.unsaved {
			agents[id], a.unsaved = a.seen, false
		} else if len(a.running) == 0 && time.Since(a.seen) > forget {
			delete(g.agents, id)
		}
	}
	keys, g.usedKeys = g.usedKeys, make(map[string]time.Time)
	return agents, keys
}
