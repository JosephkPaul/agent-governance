package registry

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// maxActiveKeys allows a rotation without downtime but no pile of old keys.
const maxActiveKeys = 2

// Key is an agent credential. Only a keyed hash of its secret is stored.
type Key struct {
	ID         string     `db:"id" json:"id"`
	AgentID    string     `db:"agent_id" json:"agent_id"`
	Label      string     `db:"label" json:"label"`
	Hash       string     `db:"hash" json:"-"`
	CreatedBy  string     `db:"created_by" json:"created_by"`
	CreatedAt  store.Time `db:"created_at" json:"created_at"`
	ExpiresAt  store.Time `db:"expires_at" json:"expires_at"`
	RevokedAt  store.Time `db:"revoked_at" json:"revoked_at,omitzero"`
	LastUsedAt store.Time `db:"last_used_at" json:"last_used_at,omitzero"`
}

// Valid reports whether the key may be used at t.
func (k *Key) Valid(t time.Time) bool { return k.RevokedAt.IsZero() && t.Before(k.ExpiresAt.Time) }

const keyPrefix = "agk"

// ParseKey splits an agent key into its ID and its secret. It reports false
// for other credentials, such as access tokens.
func ParseKey(s string) (id, secret string, ok bool) {
	if !strings.HasPrefix(s, keyPrefix+"_") {
		return "", "", false
	}
	return ids.Split(s)
}

// Keys lists the keys of an agent, newest first.
func (r *Registry) Keys(ctx context.Context, agentID string) ([]Key, error) {
	return store.Select[Key](ctx, r.db, `SELECT * FROM agent_keys WHERE agent_id = ? ORDER BY created_at DESC, id DESC`, agentID)
}

// IssueKey creates a key and returns its secret, which is shown only once.
func (r *Registry) IssueKey(ctx context.Context, actor, agentID, label string) (Key, string, error) {
	secret, now := ids.Secret(32), store.Now()
	k := Key{
		ID: ids.New(keyPrefix), AgentID: agentID, Label: strings.TrimSpace(label), Hash: r.keys.HashSecret(secret),
		CreatedBy: actor, CreatedAt: now, ExpiresAt: store.At(now.Add(r.rules.KeyLifetime)),
	}
	err := r.db.Change(ctx, func(tx *store.Tx) error {
		a, err := get(ctx, tx, agentID)
		if err != nil {
			return err
		}
		if a.Containment == Retired {
			return fmt.Errorf("%w: the agent is retired", ErrState)
		}
		k.AgentID = a.ID
		var active int
		if err := store.Scalar(ctx, tx, &active, `SELECT COUNT(*) FROM agent_keys WHERE agent_id = ? AND revoked_at = 0 AND expires_at > ?`, a.ID, now); err != nil {
			return err
		}
		if active >= maxActiveKeys {
			return fmt.Errorf("%w: the agent already has %d active keys; revoke one first", ErrState, active)
		}
		if err := store.Insert(ctx, tx, "agent_keys", k); err != nil {
			return err
		}
		return r.changed(ctx, tx, "agent.key.issue", actor, a, map[string]any{"key": k.ID, "label": k.Label, "expires_at": k.ExpiresAt})
	})
	return k, k.ID + "_" + secret, err
}

// RevokeKey ends a key. Access tokens that were issued for it stop working too.
func (r *Registry) RevokeKey(ctx context.Context, actor, agentID, keyID string) error {
	return r.db.Change(ctx, func(tx *store.Tx) error {
		a, err := get(ctx, tx, agentID)
		if err != nil {
			return err
		}
		n, err := tx.Exec(ctx, `UPDATE agent_keys SET revoked_at = ? WHERE id = ? AND agent_id = ? AND revoked_at = 0`, store.Now(), keyID, a.ID)
		if err != nil {
			return err
		}
		if n == 0 {
			return store.ErrNotFound
		}
		return r.changed(ctx, tx, "agent.key.revoke", actor, a, map[string]any{"key": keyID})
	})
}

// Halt sets or lifts the emergency stop for every agent.
func (r *Registry) Halt(ctx context.Context, actor string, halted bool, reason string) error {
	return r.db.Tx(ctx, func(tx *store.Tx) error {
		if err := store.SetHalt(ctx, tx, halted, actor, reason); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Event{Kind: "platform.halt", Actor: actor, Resource: "platform", Detail: map[string]any{"halted": halted, "reason": reason}})
	})
}
