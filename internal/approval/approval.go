// Package approval lets people decide about actions that a rule does not let
// an agent take on its own.
package approval

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Kinds of request.
const (
	ToolCall = "tool_call" // one call with exactly the arguments shown
	ModelUse = "model_use" // an agent wants to use a model that needs permission
)

// States of a request.
const (
	Pending  = "pending"
	Approved = "approved"
	Rejected = "rejected"
	Used     = "used" // approved, and the call was made
	Expired  = "expired"
)

// How long a request waits for a decision, and how long an approval lasts.
const (
	waitFor  = 24 * time.Hour
	callFor  = time.Hour
	modelFor = 30 * 24 * time.Hour
	// Arguments of tool calls are removed some time after the decision. The
	// audit log keeps their digest.
	keepDetail = 7 * 24 * time.Hour
)

// ErrState is returned for a request that is no longer open.
var ErrState = errors.New("this request is no longer open")

// Request is an action that waits for a decision.
type Request struct {
	ID          string                     `db:"id" json:"id"`
	Kind        string                     `db:"kind" json:"kind"`
	AgentID     string                     `db:"agent_id" json:"agent_id"`
	SessionID   string                     `db:"session_id" json:"session_id"`
	Subject     string                     `db:"subject" json:"subject"` // name of the tool or model
	Digest      string                     `db:"digest" json:"digest"`   // of the arguments
	Reason      string                     `db:"reason" json:"reason"`
	Detail      store.JSON[map[string]any] `db:"detail" json:"detail"`
	Status      string                     `db:"status" json:"status"`
	RequestedAt store.Time                 `db:"requested_at" json:"requested_at"`
	ExpiresAt   store.Time                 `db:"expires_at" json:"expires_at"`
	DecidedBy   string                     `db:"decided_by" json:"decided_by"`
	DecidedAt   store.Time                 `db:"decided_at" json:"decided_at,omitzero"`
	Note        string                     `db:"note" json:"note"`
}

func (r *Request) event(kind, actor, decision string) audit.Event {
	resource := "tool:"
	if r.Kind == ModelUse {
		resource = "model:"
	}
	return audit.Event{
		Kind: kind, Actor: actor, AgentID: r.AgentID, SessionID: r.SessionID, Resource: resource + r.Subject, Decision: decision,
		Detail: map[string]any{"approval": r.ID, "digest": r.Digest, "reason": r.Reason, "note": r.Note},
	}
}

// Obtain returns the open request for an action and creates one if there is
// none. An approved tool call is marked as used in the same step, so that one
// approval never allows two calls: the caller must go ahead when the returned
// status is Approved, and only then.
func Obtain(ctx context.Context, db *store.DB, want Request) (Request, error) {
	settled := func(r Request, err error) bool { return err == nil && (r.Status != Approved || r.Kind != ToolCall) }
	r, err := find(ctx, db, want)
	if settled(r, err) {
		return r, nil // agents ask again and again while they wait
	}
	err = db.Change(ctx, func(tx *store.Tx) error {
		if r, err = find(ctx, tx, want); settled(r, err) {
			return nil
		}
		if err == nil {
			n, err := tx.Exec(ctx, `UPDATE approvals SET status = ? WHERE id = ? AND status = ?`, Used, r.ID, Approved)
			if err == nil && n == 0 {
				return ErrState // another call was quicker
			}
			return err
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		now := store.Now()
		r = want
		r.ID, r.Status, r.RequestedAt, r.ExpiresAt = ids.New("apr"), Pending, now, store.At(now.Add(waitFor))
		if err := store.Insert(ctx, tx, "approvals", r); err != nil {
			return err
		}
		return audit.Write(ctx, tx, r.event("approval.request", "agent:"+r.AgentID, audit.NeedsApproval))
	})
	return r, err
}

// GiveBack makes an approval valid again whose call could not be made.
func GiveBack(ctx context.Context, tx *store.Tx, id string) error {
	_, err := tx.Exec(ctx, `UPDATE approvals SET status = ? WHERE id = ? AND status = ?`, Approved, id, Used)
	return err
}

func find(ctx context.Context, q store.Queryer, want Request) (Request, error) {
	return store.Get[Request](ctx, q, `SELECT `+store.Columns[Request]()+` FROM approvals
		WHERE agent_id = ? AND subject = ? AND digest = ? AND status IN ('pending', 'approved', 'rejected') AND expires_at > ?
		ORDER BY requested_at DESC LIMIT 1`, want.AgentID, want.Subject, want.Digest, store.Now())
}

// Granted returns the subjects that an agent may use because of approvals that
// hold for some time.
func Granted(ctx context.Context, q store.Queryer, agentID string) (map[string]bool, error) {
	rows, err := store.Select[Request](ctx, q, `SELECT `+store.Columns[Request]()+` FROM approvals WHERE agent_id = ? AND kind = ? AND status = ? AND expires_at > ?`,
		agentID, ModelUse, Approved, store.Now())
	out := make(map[string]bool)
	for _, r := range rows {
		out[r.Subject] = true
	}
	return out, err
}

// Get returns one request.
func Get(ctx context.Context, q store.Queryer, id string) (Request, error) {
	return store.Get[Request](ctx, q, `SELECT `+store.Columns[Request]()+` FROM approvals WHERE id = ?`, id)
}

// List returns requests, newest first. An empty status matches all.
func List(ctx context.Context, q store.Queryer, status string, limit int) ([]Request, error) {
	query, args := `SELECT `+store.Columns[Request]()+` FROM approvals`, []any{}
	if status != "" {
		query += ` WHERE status = ?`
		args = append(args, status)
	}
	return store.Select[Request](ctx, q, query+` ORDER BY requested_at DESC, id DESC LIMIT ?`, append(args, min(max(limit, 1), 500))...)
}

// Decide approves or rejects a request.
func Decide(ctx context.Context, db *store.DB, actor, id string, approve bool, note string) (Request, error) {
	var r Request
	err := db.Tx(ctx, func(tx *store.Tx) error {
		var err error
		if r, err = Get(ctx, tx, id); err != nil {
			return err
		}
		now := store.Now()
		if r.Status == Pending && r.ExpiresAt.Before(now.Time) {
			r.Status = Expired // Sweep has not come across it yet
		}
		if r.Status != Pending {
			return fmt.Errorf("%w: it is %s", ErrState, r.Status)
		}
		r.Status, r.DecidedBy, r.DecidedAt, r.Note = Rejected, actor, now, note
		decision := audit.Deny
		if approve {
			r.Status, decision = Approved, audit.Allow
			r.ExpiresAt = store.At(now.Add(callFor))
			if r.Kind == ModelUse {
				r.ExpiresAt = store.At(now.Add(modelFor))
			}
		}
		n, err := tx.Exec(ctx, `UPDATE approvals SET status = ?, decided_by = ?, decided_at = ?, note = ?, expires_at = ? WHERE id = ? AND status = ?`,
			r.Status, r.DecidedBy, r.DecidedAt, r.Note, r.ExpiresAt, r.ID, Pending)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrState // somebody else was quicker
		}
		return audit.Write(ctx, tx, r.event("approval.decide", actor, decision))
	})
	return r, err
}

// Sweep closes requests that nobody decided in time and removes the arguments
// of old ones.
func Sweep(ctx context.Context, db *store.DB) error {
	now := time.Now()
	if _, err := db.Exec(ctx, `UPDATE approvals SET status = ? WHERE status = ? AND expires_at < ?`, Expired, Pending, store.At(now)); err != nil {
		return err
	}
	_, err := db.Exec(ctx, `UPDATE approvals SET detail = '{}' WHERE detail <> '{}' AND status <> ? AND requested_at < ?`, Pending, store.At(now.Add(-keepDetail)))
	return err
}
