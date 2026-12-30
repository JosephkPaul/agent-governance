// Package trace stores what agents did: model calls and tool calls that went
// through the gateway, and spans that agents send over OpenTelemetry. Spans
// never hold prompts or answers unless the operator switches that on.
package trace

import (
	"context"

	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Kinds of span.
const (
	Model = "model"
	Tool  = "tool"
	Agent = "agent"
	Step  = "step"
	Other = "other"
)

// Where a span comes from.
const (
	Gateway = "gateway"
	OTLP    = "otlp"
)

// Span states.
const (
	OK      = "ok"
	Error   = "error"
	Refused = "refused" // stopped by the gateway
)

// Span is one operation of an agent.
type Span struct {
	TraceID      string                     `db:"trace_id" json:"trace_id"`
	SpanID       string                     `db:"span_id" json:"span_id"`
	ParentID     string                     `db:"parent_id" json:"parent_id,omitzero"`
	SessionID    string                     `db:"session_id" json:"session_id"`
	AgentID      string                     `db:"agent_id" json:"agent_id"`
	Source       string                     `db:"source" json:"source"`
	Kind         string                     `db:"kind" json:"kind"`
	Name         string                     `db:"name" json:"name"`
	ModelID      string                     `db:"model_id" json:"model_id,omitzero"`
	Tool         string                     `db:"tool" json:"tool,omitzero"`
	Status       string                     `db:"status" json:"status"`
	Message      string                     `db:"message" json:"message,omitzero"`
	StartedAt    store.Time                 `db:"started_at" json:"started_at"`
	DurationMS   int64                      `db:"duration_ms" json:"duration_ms"`
	FirstMS      int64                      `db:"first_ms" json:"first_ms,omitzero"` // time to the first token
	TokensIn     int64                      `db:"tokens_in" json:"tokens_in,omitzero"`
	TokensCached int64                      `db:"tokens_cached" json:"tokens_cached,omitzero"`
	TokensOut    int64                      `db:"tokens_out" json:"tokens_out,omitzero"`
	CostUSD      float64                    `db:"cost_usd" json:"cost_usd,omitzero"`
	Attributes   store.JSON[map[string]any] `db:"attributes" json:"attributes,omitzero"`
}

// Save stores spans. A span that arrives again replaces the earlier copy.
func Save(ctx context.Context, q store.Queryer, spans ...Span) error {
	return store.Upsert(ctx, q, "spans", "trace_id, span_id", spans...)
}

// OfSession returns the spans of a session in the order they started.
func OfSession(ctx context.Context, q store.Queryer, sessionID string) ([]Span, error) {
	return store.Select[Span](ctx, q, `SELECT `+store.Columns[Span]()+` FROM spans WHERE session_id = ? ORDER BY started_at, span_id LIMIT 5000`, sessionID)
}

// Prune removes spans, sessions, and routing decisions that started before a
// point in time. Outcomes stay, because the learned evidence rests on them.
func Prune(ctx context.Context, db *store.DB, before store.Time) (int64, error) {
	n, err := db.Exec(ctx, `DELETE FROM spans WHERE started_at < ?`, before)
	if err != nil {
		return n, err
	}
	if _, err := db.Exec(ctx, `DELETE FROM decisions WHERE at < ?`, before); err != nil {
		return n, err
	}
	_, err = db.Exec(ctx, `DELETE FROM sessions WHERE last_at < ?`, before)
	return n, err
}
