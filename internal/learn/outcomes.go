// Package learn finds out from outcomes which model is best for which task.
package learn

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Tiers say how an outcome was determined.
const (
	Verified  = "verified"  // a deterministic check, such as a test suite
	Delayed   = "delayed"   // what became of the work, such as a merged change
	Human     = "human"     // a person's rating
	Judge     = "judge"     // a rating by another model
	Behaviour = "behaviour" // derived from the course of the session
)

// trust is the weight of an outcome of each tier. Judges and behaviour agree
// with the truth only a little better than chance in published tests, so they
// can break a tie but not outvote real checks.
var trust = map[string]float64{Verified: 1, Delayed: 0.8, Human: 0.5, Judge: 0.3, Behaviour: 0.1}

// ErrInvalid marks input that a caller can correct.
var ErrInvalid = errors.New("invalid outcome")

// Outcome says how well a session went, from 0 to 1.
type Outcome struct {
	ID         string     `db:"id" json:"id"`
	At         store.Time `db:"at" json:"at"`
	SessionID  string     `db:"session_id" json:"session_id"`
	AgentID    string     `db:"agent_id" json:"agent_id"`
	Task       string     `db:"task" json:"task"`
	Complexity string     `db:"complexity" json:"complexity"`
	ModelID    string     `db:"model_id" json:"model_id"`
	Tier       string     `db:"tier" json:"tier"`
	Source     string     `db:"source" json:"source"`
	Value      float64    `db:"value" json:"value"`
	Propensity float64    `db:"propensity" json:"propensity"`
	CostUSD    float64    `db:"cost_usd" json:"cost_usd"`
	Steps      int64      `db:"steps" json:"steps"`
	DurationMS int64      `db:"duration_ms" json:"duration_ms"`
	Note       string     `db:"note" json:"note"`
}

// Report stores the outcome of a session. A second report from the same source
// replaces the first one. Credit goes to the model that finished the session.
func Report(ctx context.Context, tx *store.Tx, s *session.Session, tier, source string, value float64, note string) error {
	if trust[tier] == 0 {
		return fmt.Errorf("%w: the tier must be verified, delayed, human, judge, or behaviour", ErrInvalid)
	}
	if source = strings.TrimSpace(source); source == "" || len(source) > 100 {
		return fmt.Errorf("%w: name the source of the outcome", ErrInvalid)
	}
	if math.IsNaN(value) || value < 0 || value > 1 {
		return fmt.Errorf("%w: the value must be between 0 and 1", ErrInvalid)
	}
	if err := record(ctx, tx, s, s.ModelID, tier, source, value, note); err != nil {
		return err
	}
	if trust[tier] < trust[s.OutcomeTier] {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE sessions SET outcome = ?, outcome_tier = ? WHERE id = ?`, value, tier, s.ID)
	return err
}

// Abandoned records that a model got stuck and another one had to take over.
func Abandoned(ctx context.Context, tx *store.Tx, s *session.Session, modelID, note string) error {
	return record(ctx, tx, s, modelID, Behaviour, "escalation:"+modelID, 0, note)
}

func record(ctx context.Context, tx *store.Tx, s *session.Session, modelID, tier, source string, value float64, note string) error {
	if modelID == "" {
		return fmt.Errorf("%w: the session has not used a model yet", ErrInvalid)
	}
	old, err := store.Get[Outcome](ctx, tx, `SELECT `+store.Columns[Outcome]()+` FROM outcomes WHERE session_id = ? AND source = ?`, s.ID, source)
	switch {
	case err == nil:
		// Take the earlier report back before the new one counts.
		if err := router.Correct(ctx, tx, old.Task, old.ModelID, -trust[old.Tier], -trust[old.Tier]*old.Value); err != nil {
			return err
		}
	case errors.Is(err, store.ErrNotFound):
		old.ID = ids.New("out")
	default:
		return err
	}
	o := Outcome{
		ID: old.ID, At: store.Now(), SessionID: s.ID, AgentID: s.AgentID, Task: s.Task, Complexity: s.Complexity, ModelID: modelID, Tier: tier, Source: source,
		Value: value, Propensity: s.State.V.Chosen, CostUSD: s.CostUSD, Steps: s.Steps, DurationMS: s.LastAt.Sub(s.StartedAt.Time).Milliseconds(), Note: note,
	}
	if err := store.Upsert(ctx, tx, "outcomes", "session_id, source", o); err != nil {
		return err
	}
	return router.Observe(ctx, tx, o.Task, o.ModelID, value, trust[tier])
}

// quiet is how long a session must be idle before its course is judged.
const quiet = 30 * time.Minute

// JudgeByBehaviour gives finished sessions without an outcome one that is
// derived from how they ended: whether the last test run passed, and whether
// failures were left open.
func JudgeByBehaviour(ctx context.Context, db *store.DB) (int, error) {
	now := time.Now()
	sessions, err := store.Select[session.Session](ctx, db, `SELECT `+store.Columns[session.Session]()+` FROM sessions
		WHERE outcome_tier = '' AND model_id <> '' AND last_at < ? AND last_at > ? ORDER BY last_at LIMIT 500`,
		store.At(now.Add(-quiet)), store.At(now.AddDate(0, 0, -2)))
	if err != nil {
		return 0, err
	}
	n := 0
	for i := range sessions {
		s := &sessions[i]
		value := 1.0
		switch s.State.V.Signal {
		case session.Failed:
			value = 0
		case session.Passed:
		default:
			continue // nothing is known, and a guess would only add noise
		}
		if err := db.Tx(ctx, func(tx *store.Tx) error {
			return Report(ctx, tx, s, Behaviour, "session", value, "Derived from the last test run and the failures left open.")
		}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
