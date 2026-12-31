// Package budget enforces spending limits.
//
// A call reserves its expected cost before it starts and settles the real cost
// when it ends. Without the reservation, many calls that start together could
// all pass a check that only one of them should pass.
package budget

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Scopes of a budget, widest first. The scope ID is the team name or the agent
// ID, and empty for the organisation. A session budget limits every single
// session of the agent named by the scope ID, or of all agents when it is
// empty.
const (
	Organisation = "organisation"
	Team         = "team"
	Agent        = "agent"
	Session      = "session"
)

// Periods after which a budget starts again. Session budgets have none.
const (
	Day   = "day"
	Month = "month"
	Total = "total"
)

const (
	warnAt  = 0.8           // share of a limit from which on the router looks more at cost
	holdFor = 6 * time.Hour // longer than any call takes
)

// ErrInvalid marks input that a caller can correct.
var ErrInvalid = errors.New("invalid budget")

// Budget is a limit in money, in tokens, or both. Zero means no limit.
type Budget struct {
	ID          string     `db:"id" json:"id"`
	Scope       string     `db:"scope" json:"scope"`
	ScopeID     string     `db:"scope_id" json:"scope_id"`
	Period      string     `db:"period" json:"period"`
	LimitUSD    float64    `db:"limit_usd" json:"limit_usd"`
	LimitTokens int64      `db:"limit_tokens" json:"limit_tokens"`
	CreatedBy   string     `db:"created_by" json:"created_by"`
	CreatedAt   store.Time `db:"created_at" json:"created_at"`
}

// start returns when the period that contains t began.
func (b *Budget) start(t time.Time) time.Time {
	t = t.UTC()
	switch b.Period {
	case Day:
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	case Month:
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	return time.UnixMilli(1)
}

// Resets returns when the budget starts again, or the zero time.
func (b *Budget) Resets(t time.Time) time.Time {
	switch s := b.start(t); b.Period {
	case Day:
		return s.AddDate(0, 0, 1)
	case Month:
		return s.AddDate(0, 1, 0)
	}
	return time.Time{}
}

// Subject is what a call belongs to.
type Subject struct{ Team, Agent, Session string }

// key returns the row that counts the usage of a budget for a subject. A
// session budget counts every session on its own.
func (b *Budget) key(s Subject) string {
	if b.Scope == Session {
		return b.ID + ":" + s.Session
	}
	return b.ID
}

// Covers reports whether the budget limits a subject.
func (b *Budget) Covers(s Subject) bool {
	switch b.Scope {
	case Organisation:
		return true
	case Team:
		return b.ScopeID == s.Team
	case Agent:
		return b.ScopeID == s.Agent
	case Session:
		return b.ScopeID == "" || b.ScopeID == s.Agent
	}
	return false
}

// List returns every budget.
func List(ctx context.Context, q store.Queryer) ([]Budget, error) {
	return store.Select[Budget](ctx, q, `SELECT `+store.Columns[Budget]()+` FROM budgets ORDER BY scope, scope_id, period`)
}

// Save adds a budget, or replaces the one with the same scope and period.
func Save(ctx context.Context, db *store.DB, actor string, b Budget) (Budget, error) {
	if b.Scope == Session {
		b.Period = Total
	}
	switch {
	case !slices.Contains([]string{Organisation, Team, Agent, Session}, b.Scope):
		return b, fmt.Errorf("%w: scope must be organisation, team, agent, or session", ErrInvalid)
	case (b.Scope == Team || b.Scope == Agent) && b.ScopeID == "":
		return b, fmt.Errorf("%w: name the %s", ErrInvalid, b.Scope)
	case !slices.Contains([]string{Day, Month, Total}, b.Period):
		return b, fmt.Errorf("%w: period must be day, month, or total", ErrInvalid)
	case b.LimitUSD < 0 || b.LimitTokens < 0 || b.LimitUSD == 0 && b.LimitTokens == 0 || math.IsNaN(b.LimitUSD) || math.IsInf(b.LimitUSD, 0):
		return b, fmt.Errorf("%w: set a limit in US dollars, in tokens, or both", ErrInvalid)
	}
	if b.Scope == Organisation {
		b.ScopeID = ""
	}
	b.CreatedBy, b.CreatedAt = actor, store.Now()
	err := db.Change(ctx, func(tx *store.Tx) error {
		b.ID = ids.New("bdg")
		if err := store.Scalar(ctx, tx, &b.ID, `SELECT id FROM budgets WHERE scope = ? AND scope_id = ? AND period = ?`, b.Scope, b.ScopeID, b.Period); err != nil {
			return err
		}
		if err := store.Upsert(ctx, tx, "budgets", "id", b); err != nil {
			return err
		}
		return changed(ctx, tx, "budget.save", actor, b)
	})
	return b, err
}

// Delete removes a budget.
func Delete(ctx context.Context, db *store.DB, actor, id string) error {
	return db.Change(ctx, func(tx *store.Tx) error {
		b, err := store.Get[Budget](ctx, tx, `SELECT `+store.Columns[Budget]()+` FROM budgets WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM budgets WHERE id = ?`, id); err != nil {
			return err
		}
		return changed(ctx, tx, "budget.delete", actor, b)
	})
}

func changed(ctx context.Context, tx *store.Tx, kind, actor string, b Budget) error {
	if err := store.Bump(ctx, tx); err != nil {
		return err
	}
	return audit.Write(ctx, tx, audit.Event{Kind: kind, Actor: actor, Resource: "budget:" + b.ID, Detail: map[string]any{
		"scope": b.Scope, "scope_id": b.ScopeID, "period": b.Period, "limit_usd": b.LimitUSD, "limit_tokens": b.LimitTokens,
	}})
}

// Usage is what counts against a budget in one period.
type Usage struct {
	BudgetID    string     `db:"budget_id" json:"budget_id"`
	Key         string     `db:"usage_key" json:"-"`
	PeriodStart store.Time `db:"period_start" json:"period_start"`
	UsedUSD     float64    `db:"used_usd" json:"used_usd"`
	UsedTokens  int64      `db:"used_tokens" json:"used_tokens"`
	HeldUSD     float64    `db:"held_usd" json:"held_usd"`
	HeldTokens  int64      `db:"held_tokens" json:"held_tokens"`
}

// Current returns the usage of the running period of every budget. Session
// budgets are left out, because they count each session on its own.
func Current(ctx context.Context, q store.Queryer, budgets []Budget) (map[string]Usage, error) {
	rows, err := store.Select[Usage](ctx, q, `SELECT `+store.Columns[Usage]()+` FROM budget_usage WHERE usage_key = budget_id`)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := make(map[string]Usage)
	for _, b := range budgets {
		for _, r := range rows {
			if r.BudgetID == b.ID && r.PeriodStart.Equal(b.start(now)) {
				out[b.ID] = r
			}
		}
	}
	return out, nil
}

// Exceeded says which budget has no room for a call.
type Exceeded struct {
	Budget Budget
	Used   Usage
	Resets time.Time
}

func (e *Exceeded) Error() string {
	name := e.Budget.Scope
	if e.Budget.ScopeID != "" && e.Budget.Scope != Session {
		name += " " + e.Budget.ScopeID
	}
	limit := fmt.Sprintf("$%.2f", e.Budget.LimitUSD)
	if e.Budget.LimitUSD == 0 {
		limit = fmt.Sprintf("%d tokens", e.Budget.LimitTokens)
	}
	period := " per " + e.Budget.Period
	if e.Budget.Period == Total {
		period = ""
	}
	return fmt.Sprintf("the %s budget of %s%s is used up", name, limit, period)
}

// Need is the expected size of a call. Input is certain to be billed; the
// output is limited by a cap that can be lowered when little money is left.
type Need struct {
	InputUSD    float64
	InputTokens int64
	OutputPrice float64 // US dollars per token
	OutputCap   int64   // 0 when the call has no output, as for embeddings
}

// minOutput is the least number of output tokens worth starting a call for.
const minOutput = 256

// Hold is the reservation of one call.
type Hold struct {
	ID        string
	OutputCap int64   // 0 when the full output fits
	Pressure  float64 // 0 to 1: how far the fullest budget is into its last part
	rows      []holdRow
}

type holdRow struct {
	ID          string     `db:"id"`
	BudgetID    string     `db:"budget_id"`
	Key         string     `db:"usage_key"`
	PeriodStart store.Time `db:"period_start"`
	USD         float64    `db:"usd"`
	Tokens      int64      `db:"tokens"`
	ExpiresAt   store.Time `db:"expires_at"`
}

// Reserve holds the expected cost of a call on every budget that covers the
// subject. It returns *Exceeded when one of them has no room. Without any
// budget it does nothing and returns an empty hold.
func Reserve(ctx context.Context, db *store.DB, budgets []Budget, s Subject, n Need) (*Hold, error) {
	h := &Hold{ID: ids.New("hld")}
	budgets = slices.DeleteFunc(slices.Clone(budgets), func(b Budget) bool { return !b.Covers(s) })
	if len(budgets) == 0 {
		return h, nil
	}
	// One order for all callers, so that two calls never wait for each other.
	slices.SortFunc(budgets, func(a, b Budget) int { return cmp.Compare(a.ID, b.ID) })
	now := time.Now()
	err := db.Tx(ctx, func(tx *store.Tx) error {
		h.rows, h.Pressure = h.rows[:0], 0
		output := n.OutputCap
		for _, b := range budgets {
			row := holdRow{ID: h.ID, BudgetID: b.ID, Key: b.key(s), PeriodStart: store.At(b.start(now)), ExpiresAt: store.At(now.Add(holdFor))}
			// The write takes the row lock before the row is read.
			if _, err := tx.Exec(ctx, `INSERT INTO budget_usage (budget_id, usage_key, period_start, used_usd, used_tokens, held_usd, held_tokens) VALUES (?, ?, ?, 0, 0, 0, 0)
				ON CONFLICT (usage_key, period_start) DO UPDATE SET held_usd = budget_usage.held_usd`, row.BudgetID, row.Key, row.PeriodStart); err != nil {
				return err
			}
			u, err := store.Get[Usage](ctx, tx, `SELECT `+store.Columns[Usage]()+` FROM budget_usage WHERE usage_key = ? AND period_start = ?`, row.Key, row.PeriodStart)
			if err != nil {
				return err
			}
			if b.LimitUSD > 0 {
				switch room := b.LimitUSD - u.UsedUSD - u.HeldUSD - n.InputUSD; {
				case room < 0:
					output = -1 // not even the input fits
				case n.OutputPrice > 0:
					output = int64(min(float64(output), room/n.OutputPrice))
				}
				h.Pressure = max(h.Pressure, pressure(u.UsedUSD/b.LimitUSD))
			}
			if b.LimitTokens > 0 {
				output = min(output, b.LimitTokens-u.UsedTokens-u.HeldTokens-n.InputTokens)
				h.Pressure = max(h.Pressure, pressure(float64(u.UsedTokens)/float64(b.LimitTokens)))
			}
			if output < min(minOutput, n.OutputCap) {
				return &Exceeded{Budget: b, Used: u, Resets: b.Resets(now)}
			}
			h.rows = append(h.rows, row)
		}
		if output < n.OutputCap {
			h.OutputCap = output
		}
		for i := range h.rows {
			row := &h.rows[i]
			row.USD, row.Tokens = n.InputUSD+float64(output)*n.OutputPrice, n.InputTokens+output
			if _, err := tx.Exec(ctx, `UPDATE budget_usage SET held_usd = held_usd + ?, held_tokens = held_tokens + ? WHERE usage_key = ? AND period_start = ?`,
				row.USD, row.Tokens, row.Key, row.PeriodStart); err != nil {
				return err
			}
		}
		return store.Insert(ctx, tx, "budget_holds", h.rows...)
	})
	return h, err
}

// pressure is 0 below 80 % of a limit and grows to 1 at the limit.
func pressure(share float64) float64 { return min(max((share-warnAt)/(1-warnAt), 0), 1) }

// Settle replaces the hold by the real cost. Settling twice has no effect.
func (h *Hold) Settle(ctx context.Context, tx *store.Tx, usd float64, tokens int64) error {
	for _, row := range h.rows {
		n, err := tx.Exec(ctx, `DELETE FROM budget_holds WHERE id = ? AND usage_key = ?`, h.ID, row.Key)
		if err != nil {
			return err
		}
		if n == 0 {
			continue // settled before, or expired and charged by Sweep
		}
		if _, err := tx.Exec(ctx, `UPDATE budget_usage SET held_usd = CASE WHEN held_usd > ? THEN held_usd - ? ELSE 0 END,
			held_tokens = CASE WHEN held_tokens > ? THEN held_tokens - ? ELSE 0 END, used_usd = used_usd + ?, used_tokens = used_tokens + ?
			WHERE usage_key = ? AND period_start = ?`, row.USD, row.USD, row.Tokens, row.Tokens, usd, tokens, row.Key, row.PeriodStart); err != nil {
			return err
		}
	}
	return nil
}

// Sweep charges holds whose call never settled, for example because the
// process stopped. The estimate is charged, because the call may well have
// been billed.
func Sweep(ctx context.Context, db *store.DB) (int, error) {
	rows, err := store.Select[holdRow](ctx, db, `SELECT `+store.Columns[holdRow]()+` FROM budget_holds WHERE expires_at < ?`, store.Now())
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	return len(rows), db.Tx(ctx, func(tx *store.Tx) error {
		for _, row := range rows {
			h := Hold{ID: row.ID, rows: []holdRow{row}}
			if err := h.Settle(ctx, tx, row.USD, row.Tokens); err != nil {
				return err
			}
		}
		return nil
	})
}

// Prune removes what was counted for sessions that are no longer kept.
func Prune(ctx context.Context, db *store.DB) error {
	_, err := db.Exec(ctx, `DELETE FROM budget_usage WHERE usage_key <> budget_id AND held_usd = 0 AND held_tokens = 0
		AND NOT EXISTS (SELECT 1 FROM sessions WHERE id = SUBSTR(budget_usage.usage_key, LENGTH(budget_usage.budget_id) + 2))`)
	return err
}
