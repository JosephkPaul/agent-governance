package budget

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

var subject = Subject{Team: "sales", Agent: "agt_1", Session: "ses_1"}

func need(usd float64, output int64) Need {
	return Need{InputUSD: usd / 2, InputTokens: 100, OutputPrice: usd / 2 / float64(output), OutputCap: output}
}

func settle(t *testing.T, db *store.DB, h *Hold, usd float64, tokens int64) {
	t.Helper()
	if err := db.Tx(t.Context(), func(tx *store.Tx) error { return h.Settle(t.Context(), tx, usd, tokens) }); err != nil {
		t.Fatal(err)
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestReserveAndSettle(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		ctx := t.Context()
		b, err := Save(ctx, db, "user:a", Budget{Scope: Team, ScopeID: "sales", Period: Day, LimitUSD: 1})
		if err != nil {
			t.Fatal(err)
		}
		budgets, err := List(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		h, err := Reserve(ctx, db, budgets, subject, need(0.6, 1000))
		if err != nil {
			t.Fatal(err)
		}
		if h.OutputCap != 0 || h.Pressure != 0 {
			t.Errorf("got cap %d and pressure %v, want none", h.OutputCap, h.Pressure)
		}
		// Only 0.4 is free, so the next call may write less.
		second, err := Reserve(ctx, db, budgets, subject, need(0.6, 1000))
		if err != nil || second.OutputCap != 333 {
			t.Errorf("got cap %d, %v, want 333", second.OutputCap, err)
		}
		var exceeded *Exceeded
		if _, err := Reserve(ctx, db, budgets, subject, need(0.6, 1000)); !errors.As(err, &exceeded) || exceeded.Budget.ID != b.ID || !exceeded.Resets.After(time.Now()) {
			t.Fatalf("got %v, want a full budget", err)
		}
		settle(t, db, h, 0.5, 700)
		settle(t, db, h, 0.5, 700) // a second time must not count
		settle(t, db, second, 0.4, 300)
		usage, err := Current(ctx, db, budgets)
		if err != nil {
			t.Fatal(err)
		}
		if u := usage[b.ID]; !near(u.UsedUSD, 0.9) || u.UsedTokens != 1000 || !near(u.HeldUSD, 0) || u.HeldTokens != 0 {
			t.Errorf("got %+v", u)
		}
		if h, err = Reserve(ctx, db, budgets, subject, need(0.01, 1000)); err != nil || !near(h.Pressure, 0.5) {
			t.Errorf("got pressure %v, %v, want 0.5", h.Pressure, err)
		}
		if h, err := Reserve(ctx, db, budgets, Subject{Team: "other"}, need(5, 1000)); err != nil || len(h.rows) != 0 {
			t.Errorf("another team is not limited, got %v", err)
		}
	})
}

func TestSessionsCountOnTheirOwn(t *testing.T) {
	db := storetest.Open(t)
	ctx := t.Context()
	if _, err := Save(ctx, db, "user:a", Budget{Scope: Session, LimitTokens: 1000}); err != nil {
		t.Fatal(err)
	}
	budgets, _ := List(ctx, db)
	h, err := Reserve(ctx, db, budgets, subject, need(1, 800))
	if err != nil {
		t.Fatal(err)
	}
	settle(t, db, h, 1, 950)
	var exceeded *Exceeded
	if _, err := Reserve(ctx, db, budgets, subject, need(1, 800)); !errors.As(err, &exceeded) {
		t.Errorf("got %v, want a full session budget", err)
	}
	if _, err := Reserve(ctx, db, budgets, Subject{Session: "ses_2"}, need(1, 800)); err != nil {
		t.Errorf("another session must have its own budget: %v", err)
	}
}

// Calls that start together must not spend more than the limit.
func TestConcurrentCallsStayWithinTheLimit(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		ctx := t.Context()
		for _, b := range []Budget{{Scope: Organisation, Period: Month, LimitUSD: 1}, {Scope: Agent, ScopeID: "agt_1", Period: Day, LimitUSD: 5}} {
			if _, err := Save(ctx, db, "user:a", b); err != nil {
				t.Fatal(err)
			}
		}
		budgets, _ := List(ctx, db)
		var admitted atomic.Int64
		var wg sync.WaitGroup
		for range 40 {
			wg.Go(func() {
				_, err := Reserve(ctx, db, budgets, subject, need(0.1, 100))
				var exceeded *Exceeded
				switch {
				case err == nil:
					admitted.Add(1)
				case !errors.As(err, &exceeded):
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if n := admitted.Load(); n < 9 || n > 10 {
			t.Errorf("%d calls of $0.10 passed a limit of $1", n)
		}
	})
}

func TestSweepChargesLostCalls(t *testing.T) {
	db := storetest.Open(t)
	ctx := t.Context()
	b, err := Save(ctx, db, "user:a", Budget{Scope: Organisation, Period: Total, LimitUSD: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Reserve(ctx, db, []Budget{b}, subject, need(2, 100)); err != nil {
		t.Fatal(err)
	}
	if n, err := Sweep(ctx, db); n != 0 || err != nil {
		t.Errorf("swept %d live holds, %v", n, err)
	}
	if _, err := db.Exec(ctx, `UPDATE budget_holds SET expires_at = 5`); err != nil {
		t.Fatal(err)
	}
	if n, err := Sweep(ctx, db); n != 1 || err != nil {
		t.Errorf("swept %d holds, %v, want 1", n, err)
	}
	usage, _ := Current(ctx, db, []Budget{b})
	if u := usage[b.ID]; !near(u.UsedUSD, 2) || !near(u.HeldUSD, 0) {
		t.Errorf("got %+v", u)
	}
}

func TestSaveValidatesAndReplaces(t *testing.T) {
	db := storetest.Open(t)
	ctx := context.Background()
	for _, bad := range []Budget{{Scope: "x", Period: Day, LimitUSD: 1}, {Scope: Team, Period: Day, LimitUSD: 1}, {Scope: Organisation, Period: Day}, {Scope: Organisation, Period: "week", LimitUSD: 1}} {
		if _, err := Save(ctx, db, "user:a", bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: got %v", bad, err)
		}
	}
	first, _ := Save(ctx, db, "user:a", Budget{Scope: Organisation, Period: Day, LimitUSD: 1})
	second, err := Save(ctx, db, "user:a", Budget{Scope: Organisation, Period: Day, LimitUSD: 2})
	if err != nil || first.ID != second.ID {
		t.Errorf("a budget for the same scope and period must be replaced: %v", err)
	}
	if err := Delete(ctx, db, "user:a", first.ID); err != nil {
		t.Error(err)
	}
	if err := Delete(ctx, db, "user:a", first.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("got %v", err)
	}
}
