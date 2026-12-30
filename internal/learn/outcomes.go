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
	// TakenOver means that another model got stuck in the session before. Only
	// hard work is handed over like that, so such an outcome says nothing
	// about how the model compares with others.
	TakenOver bool   `db:"taken_over" json:"taken_over"`
	Note      string `db:"note" json:"note"`
}

// Report stores the outcome of a session. A second report from the same source
// replaces the first one. It counts for the model that finished the session,
// unless that one had to take over from a model that got stuck: then the task
// is a failure of the first model, however well the second one did.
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
	if stuck := s.State.V.Stuck; stuck != "" && stuck != s.ModelID {
		if err := confirm(ctx, tx, s.ID, stuck, tier); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE sessions SET outcome = ?, outcome_tier = ? WHERE id = ?`, value, tier, s.ID)
	return err
}

const escalation = "escalation:"

// Abandoned records that a model got stuck and another one had to take over.
func Abandoned(ctx context.Context, tx *store.Tx, s *session.Session, modelID, note string) error {
	return record(ctx, tx, s, modelID, Behaviour, escalation+modelID, 0, note)
}

// confirm gives the failure of a model that got stuck the weight of the
// outcome of the session. If it kept the weight of a mere sign, a model would
// look the better the more of its hard work is taken away from it.
func confirm(ctx context.Context, tx *store.Tx, sessionID, modelID, tier string) error {
	failed, err := find(ctx, tx, sessionID, escalation+modelID)
	if errors.Is(err, store.ErrNotFound) || err == nil && trust[tier] <= trust[failed.Tier] {
		return nil
	}
	if err != nil {
		return err
	}
	if err := router.Correct(ctx, tx, failed.evidence(trust[tier]-trust[failed.Tier])); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE outcomes SET tier = ? WHERE id = ?`, tier, failed.ID)
	return err
}

func find(ctx context.Context, tx *store.Tx, sessionID, source string) (Outcome, error) {
	return store.Get[Outcome](ctx, tx, `SELECT `+store.Columns[Outcome]()+` FROM outcomes WHERE session_id = ? AND source = ?`, sessionID, source)
}

func record(ctx context.Context, tx *store.Tx, s *session.Session, modelID, tier, source string, value float64, note string) error {
	if modelID == "" {
		return fmt.Errorf("%w: the session has not used a model yet", ErrInvalid)
	}
	old, err := find(ctx, tx, s.ID, source)
	switch {
	case err == nil && old.TakenOver:
	case err == nil:
		// Take the earlier report back before the new one counts.
		if err := router.Correct(ctx, tx, old.evidence(-trust[old.Tier])); err != nil {
			return err
		}
	case errors.Is(err, store.ErrNotFound):
		old.ID = ids.New("out")
	default:
		return err
	}
	o := Outcome{
		ID: old.ID, At: store.Now(), SessionID: s.ID, AgentID: s.AgentID, Task: s.Task, Complexity: s.Complexity, ModelID: modelID, Tier: tier, Source: source,
		Value: value, Propensity: s.State.V.Chosen, CostUSD: s.CostUSD, Steps: s.Steps, DurationMS: s.LastAt.Sub(s.StartedAt.Time).Milliseconds(),
		TakenOver: s.State.V.Stuck != "" && s.State.V.Stuck != modelID, Note: note,
	}
	if err := store.Upsert(ctx, tx, "outcomes", "session_id, source", o); err != nil || o.TakenOver {
		return err
	}
	return router.Observe(ctx, tx, o.evidence(trust[tier]))
}

func (o *Outcome) evidence(trust float64) router.Evidence {
	return router.Evidence{Task: o.Task, ModelID: o.ModelID, Complexity: o.Complexity, Value: o.Value, Trust: trust}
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
