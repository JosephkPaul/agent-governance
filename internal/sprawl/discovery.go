// Package sprawl finds the agents that nobody governs and the problems of the
// ones that somebody does: duplicates, idle agents, missing owners, and unused
// permissions.
package sprawl

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Where an unregistered agent was seen.
const (
	Telemetry  = "telemetry"
	Repository = "repository"
)

// States of a discovery.
const (
	Open       = "open"
	Registered = "registered"
	Ignored    = "ignored"
)

// Discovery is an agent that was seen but is not registered.
type Discovery struct {
	ID          string                     `db:"id" json:"id"`
	Fingerprint string                     `db:"fingerprint" json:"-"`
	Source      string                     `db:"source" json:"source"`
	Name        string                     `db:"name" json:"name"`
	Location    string                     `db:"location" json:"location"`
	Framework   string                     `db:"framework" json:"framework"`
	Evidence    store.JSON[map[string]any] `db:"evidence" json:"evidence"`
	Status      string                     `db:"status" json:"status"`
	AgentID     string                     `db:"agent_id" json:"agent_id"`
	Sightings   int64                      `db:"sightings" json:"sightings"`
	FirstSeen   store.Time                 `db:"first_seen" json:"first_seen"`
	LastSeen    store.Time                 `db:"last_seen" json:"last_seen"`
}

// Sighting is evidence of an agent.
type Sighting struct {
	Source    string         `json:"source"`
	Name      string         `json:"name"`
	Location  string         `json:"location"`
	Framework string         `json:"framework"`
	Evidence  map[string]any `json:"evidence"`
}

// ErrSighting is returned for a sighting that names nothing.
var ErrSighting = errors.New("a sighting needs a name")

// Sight records sightings and returns their discoveries in the same order.
// The same agent in the same place is recorded once and counted.
func Sight(ctx context.Context, db *store.DB, actor string, sightings ...Sighting) ([]Discovery, error) {
	out := make([]Discovery, len(sightings))
	return out, db.Change(ctx, func(tx *store.Tx) error {
		for i, s := range sightings {
			if s.Name = strings.TrimSpace(s.Name); s.Name == "" {
				return ErrSighting
			}
			now := store.Now()
			fingerprint := session.Digest(s.Source, strings.ToLower(s.Name), s.Location)
			d, err := store.Get[Discovery](ctx, tx, `SELECT `+store.Columns[Discovery]()+` FROM discoveries WHERE fingerprint = ?`, fingerprint)
			switch {
			case err == nil:
				d.Sightings++
				d.LastSeen, d.Framework = now, cmp.Or(s.Framework, d.Framework)
				if len(s.Evidence) > 0 {
					d.Evidence.V = s.Evidence
				}
				if err := store.Upsert(ctx, tx, "discoveries", "id", d); err != nil {
					return err
				}
			case errors.Is(err, store.ErrNotFound):
				d = Discovery{
					ID: ids.New("dsc"), Fingerprint: fingerprint, Source: s.Source, Name: s.Name, Location: s.Location, Framework: s.Framework,
					Evidence: store.JSON[map[string]any]{V: s.Evidence}, Status: Open, Sightings: 1, FirstSeen: now, LastSeen: now,
				}
				if err := store.Insert(ctx, tx, "discoveries", d); err != nil {
					return err
				}
				if err := audit.Write(ctx, tx, audit.Event{Kind: "agent.discover", Actor: actor, Resource: "discovery:" + d.ID, Detail: map[string]any{
					"name": d.Name, "source": d.Source, "location": d.Location, "framework": d.Framework,
				}}); err != nil {
					return err
				}
			default:
				return err
			}
			out[i] = d
		}
		return nil
	})
}

// Discoveries returns the discoveries with a status, or all of them.
func Discoveries(ctx context.Context, q store.Queryer, status string) ([]Discovery, error) {
	if status == "" {
		return store.Select[Discovery](ctx, q, `SELECT `+store.Columns[Discovery]()+` FROM discoveries ORDER BY last_seen DESC, id LIMIT 1000`)
	}
	return store.Select[Discovery](ctx, q, `SELECT `+store.Columns[Discovery]()+` FROM discoveries WHERE status = ? ORDER BY last_seen DESC, id LIMIT 1000`, status)
}

// Resolve closes a discovery. When it turned out to be a registered agent, what
// was recorded about it so far moves to that agent.
func Resolve(ctx context.Context, db *store.DB, actor, id, status, agentID string) error {
	return db.Change(ctx, func(tx *store.Tx) error {
		d, err := store.Get[Discovery](ctx, tx, `SELECT `+store.Columns[Discovery]()+` FROM discoveries WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if status != Registered {
			agentID = ""
		}
		if _, err := tx.Exec(ctx, `UPDATE discoveries SET status = ?, agent_id = ? WHERE id = ?`, status, agentID, id); err != nil {
			return err
		}
		if agentID != "" {
			for _, table := range []string{"sessions", "spans", "outcomes"} {
				if _, err := tx.Exec(ctx, `UPDATE `+table+` SET agent_id = ? WHERE agent_id = ?`, agentID, id); err != nil {
					return err
				}
			}
			if err := moveUsage(ctx, tx, id, agentID); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Event{Kind: "discovery.resolve", Actor: actor, AgentID: agentID, Resource: "discovery:" + id, Detail: map[string]any{
			"name": d.Name, "status": status,
		}})
	})
}

// moveUsage adds the daily counters of one agent to another.
func moveUsage(ctx context.Context, tx *store.Tx, from, to string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO usage_daily (day, agent_id, model_id, task, calls, errors, denied, tool_calls, tokens_in, tokens_cached, tokens_out, tokens_saved, cost_usd, saved_usd)
		SELECT day, ?, model_id, task, calls, errors, denied, tool_calls, tokens_in, tokens_cached, tokens_out, tokens_saved, cost_usd, saved_usd FROM usage_daily WHERE agent_id = ?
		ON CONFLICT (day, agent_id, model_id, task) DO UPDATE SET calls = usage_daily.calls + excluded.calls, errors = usage_daily.errors + excluded.errors,
		denied = usage_daily.denied + excluded.denied, tool_calls = usage_daily.tool_calls + excluded.tool_calls, tokens_in = usage_daily.tokens_in + excluded.tokens_in,
		tokens_cached = usage_daily.tokens_cached + excluded.tokens_cached, tokens_out = usage_daily.tokens_out + excluded.tokens_out,
		tokens_saved = usage_daily.tokens_saved + excluded.tokens_saved, cost_usd = usage_daily.cost_usd + excluded.cost_usd, saved_usd = usage_daily.saved_usd + excluded.saved_usd`,
		to, from); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM usage_daily WHERE agent_id = ?`, from)
	return err
}
