package access

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/control/controltest"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

type fixture struct {
	*controltest.Kit
	*Gate
}

func setup(t *testing.T, limits config.Limits) *fixture {
	k := controltest.New(t, storetest.Open(t))
	return &fixture{k, New(k.Rules, k.Keys, k.Tokens, limits, k.Audit, k.Logger)}
}

func (f *fixture) agent(name string) (id, key string) {
	f.Helper()
	a, key := f.Agent(name)
	return a.ID, key
}

func code(err error) string {
	var r *Refusal
	if errors.As(err, &r) {
		return r.Code
	}
	return ""
}

func TestCredentials(t *testing.T) {
	f := setup(t, config.Limits{})
	id, key := f.agent("one")
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Api-Key", key)
	if c, err := f.Authenticate(Credential(r)); err != nil || c.Agent.ID != id || c.KeyID == "" {
		t.Errorf("got %+v, %v", c, err)
	}
	r.Header.Set("Authorization", "bearer  "+key)
	if Credential(r) != key {
		t.Errorf("got %q", Credential(r))
	}
	for _, wrong := range []string{"", "x", key + "x", key[:len(key)-1], "agk_unknown_" + key} {
		if _, err := f.Authenticate(wrong); code(err) != Unauthenticated {
			t.Errorf("%q was accepted: %v", wrong, err)
		}
	}
}

func TestTokenEndsWithTheAgentsKey(t *testing.T) {
	f := setup(t, config.Limits{})
	id, key := f.agent("one")
	c, err := f.Authenticate(key)
	f.Check(err)
	token, err := f.Tokens.Issue(id, c.KeyID, "ann")
	f.Check(err)
	if c, err := f.Authenticate(token); err != nil || c.Agent.ID != id || c.OnBehalfOf != "ann" {
		t.Fatalf("got %+v, %v", c, err)
	}
	f.Check(f.Registry.RevokeKey(t.Context(), "test", id, c.KeyID))
	f.Refresh()
	if _, err := f.Authenticate(token); code(err) != Unauthenticated {
		t.Errorf("the token outlives its key: %v", err)
	}
}

func TestRunningRequestsEnd(t *testing.T) {
	f := setup(t, config.Limits{})
	id, key := f.agent("one")
	_, other := f.agent("two")
	start := func(key string) (context.Context, *Caller) {
		ctx, c, _, err := f.Admit(t.Context(), key)
		f.Check(err)
		return ctx, c
	}
	first, caller := start(key)
	bystander, _ := start(other)
	if f.Running()[id] != 1 {
		t.Errorf("got %v", f.Running())
	}
	f.Check(f.Registry.RevokeKey(t.Context(), "test", id, caller.KeyID))
	f.Refresh()
	if code(context.Cause(first)) != Unauthenticated {
		t.Errorf("a revoked key keeps working: %v", context.Cause(first))
	}
	if bystander.Err() != nil {
		t.Error("the request of another agent was stopped")
	}
	f.Check(f.Registry.Halt(t.Context(), "test", true, "drill"))
	f.Refresh()
	if code(context.Cause(bystander)) != AgentBlocked {
		t.Errorf("a request outlives the stop of all agents: %v", context.Cause(bystander))
	}
	if _, _, _, err := f.Admit(t.Context(), other); code(err) != AgentBlocked {
		t.Errorf("got %v", err)
	}
}

func TestLimits(t *testing.T) {
	f := setup(t, config.Limits{RequestsPerMinute: 1, Concurrency: 2})
	id, key := f.agent("one")
	var ends []func()
	for range 2 {
		_, _, done, err := f.Admit(t.Context(), key)
		f.Check(err)
		ends = append(ends, done)
	}
	if _, _, _, err := f.Admit(t.Context(), key); code(err) != RateLimited {
		t.Errorf("a third request runs at the same time: %v", err)
	}
	for _, done := range ends {
		done()
	}
	for range 8 {
		_, _, done, err := f.Admit(t.Context(), key)
		f.Check(err)
		done()
	}
	_, _, _, err := f.Admit(t.Context(), key)
	var r *Refusal
	if !errors.As(err, &r) || r.Status != http.StatusTooManyRequests || r.RetryAfter < 50*time.Second || r.RetryAfter > time.Minute {
		t.Errorf("got %+v", r)
	}
	agents, keys := f.Seen()
	if len(agents) != 1 || agents[id].IsZero() || len(keys) != 1 {
		t.Errorf("got %v and %v", agents, keys)
	}
	if agents, keys = f.Seen(); len(agents)+len(keys) != 0 {
		t.Errorf("the same use was reported twice: %v, %v", agents, keys)
	}
}

func TestRepeatedRefusalsAreAuditedOnce(t *testing.T) {
	f := setup(t, config.Limits{})
	id, key := f.agent("one")
	_, err := f.Registry.Contain(t.Context(), "test", id, registry.Suspended, "")
	f.Check(err)
	f.Refresh()
	for range 20 {
		if _, _, _, err := f.Admit(t.Context(), key); code(err) != AgentBlocked {
			t.Fatalf("got %v", err)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		rows, err := audit.List(t.Context(), f.DB, audit.Filter{Kind: "access.refuse", AgentID: id})
		f.Check(err)
		if len(rows) == 1 {
			break
		}
		if len(rows) > 1 || time.Now().After(deadline) {
			t.Fatalf("got %d events", len(rows))
		}
	}
}
