// Package session keeps one row per task that an agent works on, and the
// counters that reports are made of.
package session

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/continuity"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

// Session is a task.
type Session struct {
	ID           string            `db:"id" json:"id"`
	AgentID      string            `db:"agent_id" json:"agent_id"`
	ExternalID   string            `db:"external_id" json:"external_id"`
	Task         string            `db:"task" json:"task"`
	Complexity   string            `db:"complexity" json:"complexity"`
	ModelID      string            `db:"model_id" json:"model_id"`
	DeploymentID string            `db:"deployment_id" json:"deployment_id"`
	State        store.JSON[State] `db:"state" json:"-"`
	Capsule      string            `db:"capsule" json:"-"`
	Steps        int64             `db:"steps" json:"steps"`
	Errors       int64             `db:"errors" json:"errors"`
	Switches     int64             `db:"switches" json:"switches"`
	TokensIn     int64             `db:"tokens_in" json:"tokens_in"`
	TokensCached int64             `db:"tokens_cached" json:"tokens_cached"`
	TokensOut    int64             `db:"tokens_out" json:"tokens_out"`
	TokensSaved  int64             `db:"tokens_saved" json:"tokens_saved"`
	CostUSD      float64           `db:"cost_usd" json:"cost_usd"`
	SavedUSD     float64           `db:"saved_usd" json:"saved_usd"`
	Untrusted    bool              `db:"untrusted" json:"untrusted"`
	Sensitive    bool              `db:"sensitive" json:"sensitive"`
	Outcome      float64           `db:"outcome" json:"outcome"`
	OutcomeTier  string            `db:"outcome_tier" json:"outcome_tier"`
	StartedAt    store.Time        `db:"started_at" json:"started_at"`
	LastAt       store.Time        `db:"last_at" json:"last_at"`
}

// State is what the gateway needs to continue a session. It holds digests and
// positions, never text of the conversation.
type State struct {
	View continuity.View `json:"view,omitzero"`
	// Since is the number of messages that the conversation had when the
	// current model took over. Reasoning in earlier messages is not its own.
	Since int `json:"since,omitzero"`
	// Last and Calls are digests of the last answer and of the tool calls in
	// it. They connect later requests to the right one of several sessions.
	Last  string   `json:"last,omitzero"`
	Calls []string `json:"calls,omitzero"`
	// Head is the digest of the system prompt and the tool list. Every change
	// of it voids the prompt cache.
	Head        string `json:"head,omitzero"`
	HeadChanges int    `json:"head_changes,omitzero"`
	// Canary counts the answers of a new model that are still to be checked,
	// and Previous is the deployment to return to when one is unusable.
	Canary   int     `json:"canary,omitzero"`
	Previous string  `json:"previous,omitzero"`
	Rejected string  `json:"rejected,omitzero"` // deployment that failed the check
	Stuck    string  `json:"stuck,omitzero"`    // first model that made no progress
	Rescuer  string  `json:"rescuer,omitzero"`  // model that has the work since then
	Signal   string  `json:"signal,omitzero"`   // how the work looks: passed, failed, or nothing
	Decision string  `json:"decision,omitzero"`
	Chosen   float64 `json:"chosen,omitzero"` // probability with which the first model was chosen
}

// Signals about the work, from the last test or build and open failures.
const (
	Passed = "passed"
	Failed = "failed"
)

// Digest returns a short digest of texts.
func Digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// CallDigest identifies a tool call by its name and arguments, whatever the
// order and spacing of the arguments.
func CallDigest(tool, arguments string) string {
	v := jsontext.Value(cmp.Or(arguments, "{}"))
	if v.Canonicalize() != nil {
		return Digest(tool, arguments)
	}
	return Digest(tool, string(v))
}

// AnswerDigest identifies an answer of a model. Clients that send it back may
// have trimmed the text and formatted the arguments of tool calls anew.
func AnswerDigest(m *llm.Message) string {
	parts := []string{strings.TrimSpace(m.Content.Text())}
	for _, c := range m.ToolCalls {
		parts = append(parts, CallDigest(c.Function.Name, c.Function.Arguments))
	}
	return Digest(parts...)
}

// bounded returns a client's name for a session, or a digest of a long one.
func bounded(name string) string {
	if len(name) > 200 {
		return Digest(name)
	}
	return name
}

// New returns a session that is not stored yet.
func New(agentID, externalID string) *Session {
	now := store.Now()
	return &Session{ID: ids.New("ses"), AgentID: agentID, ExternalID: bounded(externalID), StartedAt: now, LastAt: now}
}

// openFor is how long a session may pause and still be continued.
const openFor = 14 * 24 * time.Hour

// Find returns the session that a request continues, or nil. A client may name
// it with a name of its own or with the ID that it got from the gateway. When it
// does neither, sessions with the same beginning share the external ID; the
// last answer in the request then tells them apart.
func Find(ctx context.Context, q store.Queryer, agentID, name, lastAnswer string) (*Session, error) {
	if strings.HasPrefix(name, "ses_") {
		s, err := store.Get[Session](ctx, q, `SELECT `+store.Columns[Session]()+` FROM sessions WHERE id = ? AND agent_id = ?`, name, agentID)
		if !errors.Is(err, store.ErrNotFound) {
			return &s, err
		}
	}
	rows, err := store.Select[Session](ctx, q, `SELECT `+store.Columns[Session]()+` FROM sessions
		WHERE agent_id = ? AND external_id = ? AND last_at > ? ORDER BY last_at DESC LIMIT 20`, agentID, bounded(name), store.At(time.Now().Add(-openFor)))
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	i := max(slices.IndexFunc(rows, func(s Session) bool { return lastAnswer != "" && s.State.V.Last == lastAnswer }), 0)
	return &rows[i], nil
}

// OfAnswer returns the session whose last answer has the given digest or ID, or
// nil.
func OfAnswer(ctx context.Context, q store.Queryer, agentID, last string) (*Session, error) {
	rows, err := recent(ctx, q, agentID)
	if i := slices.IndexFunc(rows, func(s Session) bool { return s.State.V.Last == last }); i >= 0 {
		return &rows[i], nil
	}
	return nil, err
}

func recent(ctx context.Context, q store.Queryer, agentID string) ([]Session, error) {
	return store.Select[Session](ctx, q, `SELECT `+store.Columns[Session]()+` FROM sessions
		WHERE agent_id = ? AND last_at > ? ORDER BY last_at DESC LIMIT 50`, agentID, store.At(time.Now().Add(-time.Hour)))
}

// Get returns a session.
func Get(ctx context.Context, q store.Queryer, id string) (Session, error) {
	return store.Get[Session](ctx, q, `SELECT `+store.Columns[Session]()+` FROM sessions WHERE id = ?`, id)
}

// OfCall returns the session whose last answer asked for a tool call. Without
// a match it returns the session that the agent used last, if that was within
// the last few minutes, and otherwise nil.
func OfCall(ctx context.Context, q store.Queryer, agentID, call string) (*Session, error) {
	rows, err := recent(ctx, q, agentID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	for i := range rows {
		if slices.Contains(rows[i].State.V.Calls, call) {
			return &rows[i], nil
		}
	}
	if time.Since(rows[0].LastAt.Time) < 10*time.Minute {
		return &rows[0], nil
	}
	return nil, nil
}

// Delta is what one request adds to a session.
type Delta struct {
	Steps, Errors, Switches, Denied, ToolCalls int64
	Tokens                                     llm.Tokens
	TokensSaved                                int64
	CostUSD, SavedUSD                          float64
}

// Record stores a request: the session, its spans, and the daily counters.
// Counters are added in the database, so parallel requests of a session do not
// overwrite each other.
func Record(ctx context.Context, tx *store.Tx, s *Session, d Delta, spans ...trace.Span) error {
	s.LastAt = store.Now()
	row := *s
	row.Steps, row.Errors, row.Switches = d.Steps, d.Errors, d.Switches
	row.TokensIn, row.TokensCached, row.TokensOut, row.TokensSaved = d.Tokens.In, d.Tokens.Cached, d.Tokens.Out, d.TokensSaved
	row.CostUSD, row.SavedUSD = d.CostUSD, d.SavedUSD
	if err := add(ctx, tx, row, addAll); err != nil {
		return err
	}
	if len(spans) > 0 {
		if err := trace.Save(ctx, tx, spans...); err != nil {
			return err
		}
	}
	return Count(ctx, tx, s.AgentID, s.ModelID, s.Task, d)
}

// addAll adds the counters of a new row to those of a stored session.
const addAll = `task = excluded.task, complexity = excluded.complexity, model_id = excluded.model_id, deployment_id = excluded.deployment_id,
	state = excluded.state, capsule = excluded.capsule, steps = sessions.steps + excluded.steps, errors = sessions.errors + excluded.errors,
	switches = sessions.switches + excluded.switches, tokens_in = sessions.tokens_in + excluded.tokens_in, tokens_cached = sessions.tokens_cached + excluded.tokens_cached,
	tokens_out = sessions.tokens_out + excluded.tokens_out, tokens_saved = sessions.tokens_saved + excluded.tokens_saved, cost_usd = sessions.cost_usd + excluded.cost_usd,
	saved_usd = sessions.saved_usd + excluded.saved_usd, untrusted = sessions.untrusted OR excluded.untrusted, sensitive = sessions.sensitive OR excluded.sensitive,
	last_at = excluded.last_at`

// add stores a session. For a known one, update says what changes.
func add(ctx context.Context, tx *store.Tx, row Session, update string) error {
	_, err := tx.Exec(ctx, `INSERT INTO sessions (`+store.Columns[Session]()+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET `+update,
		row.ID, row.AgentID, row.ExternalID, row.Task, row.Complexity, row.ModelID, row.DeploymentID, row.State, row.Capsule, row.Steps, row.Errors, row.Switches,
		row.TokensIn, row.TokensCached, row.TokensOut, row.TokensSaved, row.CostUSD, row.SavedUSD, row.Untrusted, row.Sensitive, row.Outcome, row.OutcomeTier, row.StartedAt, row.LastAt)
	return err
}

// Observe records a tool call that went through the tool gateway, and what its
// result has exposed the session to. Unlike Record it leaves the state of a
// known session alone, which a model call may be changing at the same time.
func Observe(ctx context.Context, tx *store.Tx, s *Session, untrusted, sensitive bool, span trace.Span) error {
	s.Untrusted, s.Sensitive, s.LastAt = s.Untrusted || untrusted, s.Sensitive || sensitive, store.Now()
	if err := add(ctx, tx, *s, `untrusted = sessions.untrusted OR excluded.untrusted, sensitive = sessions.sensitive OR excluded.sensitive, last_at = excluded.last_at`); err != nil {
		return err
	}
	if err := trace.Save(ctx, tx, span); err != nil {
		return err
	}
	return Count(ctx, tx, s.AgentID, s.ModelID, s.Task, Delta{ToolCalls: 1})
}

// Count adds to the daily counters.
func Count(ctx context.Context, tx *store.Tx, agentID, modelID, task string, d Delta) error {
	_, err := tx.Exec(ctx, `INSERT INTO usage_daily (day, agent_id, model_id, task, calls, errors, denied, tool_calls, tokens_in, tokens_cached, tokens_out, tokens_saved, cost_usd, saved_usd)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (day, agent_id, model_id, task) DO UPDATE SET calls = usage_daily.calls + excluded.calls, errors = usage_daily.errors + excluded.errors,
		denied = usage_daily.denied + excluded.denied, tool_calls = usage_daily.tool_calls + excluded.tool_calls, tokens_in = usage_daily.tokens_in + excluded.tokens_in,
		tokens_cached = usage_daily.tokens_cached + excluded.tokens_cached, tokens_out = usage_daily.tokens_out + excluded.tokens_out,
		tokens_saved = usage_daily.tokens_saved + excluded.tokens_saved, cost_usd = usage_daily.cost_usd + excluded.cost_usd, saved_usd = usage_daily.saved_usd + excluded.saved_usd`,
		time.Now().UTC().Format(time.DateOnly), agentID, modelID, task, d.Steps, d.Errors, d.Denied, d.ToolCalls, d.Tokens.In, d.Tokens.Cached, d.Tokens.Out, d.TokensSaved, d.CostUSD, d.SavedUSD)
	return err
}

// Decision is a stored routing decision.
type Decision struct {
	ID           string          `db:"id" json:"id"`
	At           store.Time      `db:"at" json:"at"`
	SessionID    string          `db:"session_id" json:"session_id"`
	AgentID      string          `db:"agent_id" json:"agent_id"`
	Task         string          `db:"task" json:"task"`
	Complexity   string          `db:"complexity" json:"complexity"`
	Requested    string          `db:"requested" json:"requested"`
	ModelID      string          `db:"model_id" json:"model_id"`
	DeploymentID string          `db:"deployment_id" json:"deployment_id"`
	Previous     string          `db:"previous" json:"previous"`
	Reason       string          `db:"reason" json:"reason"`
	Propensity   float64         `db:"propensity" json:"propensity"`
	Candidates   store.JSON[any] `db:"candidates" json:"candidates"`
	Handoff      store.JSON[any] `db:"handoff" json:"handoff"`
}

// SaveDecision stores a routing decision.
func SaveDecision(ctx context.Context, tx *store.Tx, d Decision) error {
	return store.Insert(ctx, tx, "decisions", d)
}

// Decisions returns the routing decisions of a session, or the latest ones of
// all sessions.
func Decisions(ctx context.Context, q store.Queryer, sessionID string, limit int) ([]Decision, error) {
	if sessionID != "" {
		return store.Select[Decision](ctx, q, `SELECT `+store.Columns[Decision]()+` FROM decisions WHERE session_id = ? ORDER BY at LIMIT ?`, sessionID, limit)
	}
	return store.Select[Decision](ctx, q, `SELECT `+store.Columns[Decision]()+` FROM decisions ORDER BY at DESC, id DESC LIMIT ?`, limit)
}

// Filter selects sessions. Empty fields match everything.
type Filter struct {
	AgentID string
	Task    string
	Model   string // a part of its ID is enough
	Before  store.Time
	Limit   int
}

// List returns sessions, most recently used first.
func List(ctx context.Context, q store.Queryer, f Filter) ([]Session, error) {
	query, args := `SELECT `+store.Columns[Session]()+` FROM sessions WHERE 1 = 1`, []any{}
	where := func(column, value string) {
		if value != "" {
			query += " AND " + column + " = ?"
			args = append(args, value)
		}
	}
	where("agent_id", f.AgentID)
	where("task", f.Task)
	if f.Model != "" {
		query += ` AND LOWER(model_id) LIKE ? ESCAPE '\'`
		args = append(args, "%"+strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.ToLower(f.Model))+"%")
	}
	if !f.Before.IsZero() {
		query += " AND last_at < ?"
		args = append(args, f.Before)
	}
	limit := cmp.Or(f.Limit, 50)
	return store.Select[Session](ctx, q, query+` ORDER BY last_at DESC, id DESC LIMIT ?`, append(args, min(limit, 500))...)
}

// Resolver connects names in foreign spans to what the platform knows.
type Resolver struct {
	Agent func(name string) (id string, task string)
	Model func(name string) (id string, price func(llm.Tokens) float64)
}

// Ingest stores spans that programs sent. Spans of a trace that also went
// through the gateway join that session without being counted a second time.
// Other traces become sessions of their own.
func Ingest(ctx context.Context, db *store.DB, received []trace.Received, resolve Resolver) error {
	if len(received) == 0 {
		return nil
	}
	return db.Tx(ctx, func(tx *store.Tx) error {
		sessions := make(map[string]*Session) // by agent and conversation
		deltas := make(map[string]*Delta)
		gateway := make(map[string]string) // trace ID to session ID
		known := make(map[string]bool)     // spans that were stored before
		for _, r := range received {
			if _, asked := gateway[r.TraceID]; asked {
				continue
			}
			rows, err := store.Select[trace.Span](ctx, tx, `SELECT `+store.Columns[trace.Span]()+` FROM spans WHERE trace_id = ?`, r.TraceID)
			if err != nil {
				return err
			}
			gateway[r.TraceID] = ""
			for _, s := range rows {
				known[s.TraceID+s.SpanID] = true
				if s.Source == trace.Gateway {
					gateway[r.TraceID] = s.SessionID
				}
			}
		}
		spans := make([]trace.Span, 0, len(received))
		for _, r := range received {
			key := r.TraceID + r.SpanID
			if known[key] {
				continue
			}
			known[key] = true
			span, price := r.Span, func(llm.Tokens) float64 { return 0 }
			agentID, task := resolve.Agent(r.Agent)
			span.AgentID = agentID
			if r.Model != "" {
				span.ModelID, price = resolve.Model(r.Model)
			}
			used := llm.Tokens{In: r.TokensIn, Cached: min(r.TokensCached, r.TokensIn), Out: r.TokensOut}
			if span.CostUSD == 0 {
				span.CostUSD = price(used)
			}
			if id := gateway[r.TraceID]; id != "" {
				span.SessionID = id
				spans = append(spans, span)
				continue
			}
			external := "otlp:" + cmp.Or(r.Conversation, r.TraceID)
			s := sessions[agentID+external]
			if s == nil {
				var err error
				if s, err = Find(ctx, tx, agentID, external, ""); err != nil {
					return err
				}
				if s == nil {
					s = New(agentID, external)
					s.Task, s.StartedAt = cmp.Or(r.Task, task, "unknown"), r.StartedAt
				}
				sessions[agentID+external], deltas[agentID+external] = s, new(Delta)
			}
			span.SessionID = s.ID
			spans = append(spans, span)
			d := deltas[agentID+external]
			switch r.Kind {
			case trace.Model:
				d.Steps++
				d.Tokens.In, d.Tokens.Cached, d.Tokens.Out = d.Tokens.In+used.In, d.Tokens.Cached+used.Cached, d.Tokens.Out+used.Out
				d.CostUSD += span.CostUSD
				s.ModelID = cmp.Or(span.ModelID, s.ModelID)
			case trace.Tool:
				d.ToolCalls++
			}
			if r.Status == trace.Error {
				d.Errors++
			}
		}
		for key, s := range sessions {
			if err := Record(ctx, tx, s, *deltas[key]); err != nil {
				return err
			}
		}
		return trace.Save(ctx, tx, spans...)
	})
}
