package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

type budget struct {
	ID          string     `db:"id"`
	Scope       string     `db:"scope"`
	ScopeID     string     `db:"scope_id"`
	Period      string     `db:"period"`
	LimitUSD    float64    `db:"limit_usd"`
	LimitTokens int64      `db:"limit_tokens"`
	CreatedBy   string     `db:"created_by"`
	CreatedAt   store.Time `db:"created_at"`
}

func TestRoundTrip(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		ctx := t.Context()
		now := store.Now()
		want := budget{"b1", "agent", "a1", "day", 1.5, 10, "what's up?", now}
		if err := store.Insert(ctx, db, "budgets", want, budget{ID: "b2", Scope: "team"}); err != nil {
			t.Fatal(err)
		}
		got, err := store.Get[budget](ctx, db, "SELECT "+store.Columns[budget]()+" FROM budgets WHERE id = ? AND created_by <> '?'", "b1")
		if err != nil || got != want {
			t.Fatalf("got %+v, %v; want %+v", got, err, want)
		}
		want.LimitUSD = 9
		if err := store.Upsert(ctx, db, "budgets", "id", want); err != nil {
			t.Fatal(err)
		}
		all, err := store.Select[budget](ctx, db, "SELECT * FROM budgets ORDER BY id")
		if err != nil || len(all) != 2 || all[0].LimitUSD != 9 || !all[1].CreatedAt.IsZero() {
			t.Fatalf("got %+v, %v", all, err)
		}
		if _, err := store.Get[budget](ctx, db, "SELECT * FROM budgets WHERE id = 'none'"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("got %v, want ErrNotFound", err)
		}
	})
}

// The name of a directory may contain what has a meaning in a URL, and only the
// owner may read the files.
func TestDatabaseFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Agent Governance 100%41 #1")
	file := filepath.Join(dir, "agentgov.db")
	db, err := store.Open(t.Context(), "sqlite:"+file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 3 {
		t.Fatalf("got %v, %v; want the database and its two journals", files, err)
	}
	for _, f := range files {
		info, err := f.Info()
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v", f.Name(), info.Mode())
		}
	}
}

func TestTxRollsBack(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		boom := errors.New("boom")
		err := db.Tx(t.Context(), func(tx *store.Tx) error {
			if err := store.Insert(t.Context(), tx, "budgets", budget{ID: "x"}); err != nil {
				t.Fatal(err)
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("got %v", err)
		}
		var n int
		if err := store.Scalar(t.Context(), db, &n, "SELECT COUNT(*) FROM budgets"); err != nil || n != 0 {
			t.Fatalf("got %d rows, %v; want none", n, err)
		}
	})
}

func TestLeaseHasOneHolder(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		ctx := context.Background()
		for _, step := range []struct {
			holder string
			want   bool
		}{{"a", true}, {"b", false}, {"a", true}} {
			got, err := db.Lease(ctx, "sweep", step.holder, 0, time.Minute)
			if err != nil || got != step.want {
				t.Fatalf("lease by %s: got %v, %v; want %v", step.holder, got, err, step.want)
			}
		}
		if err := db.EndLease(ctx, "sweep", "a", errors.New("failed")); err != nil {
			t.Fatal(err)
		}
		if got, err := db.Lease(ctx, "sweep", "b", time.Hour, time.Minute); err != nil || !got {
			t.Fatalf("a job that failed may run again at once, got %v, %v", got, err)
		}
		if err := db.EndLease(ctx, "sweep", "b", nil); err != nil {
			t.Fatal(err)
		}
		if got, err := db.Lease(ctx, "sweep", "a", time.Hour, time.Minute); err != nil || got {
			t.Fatalf("a job that has just run must wait for its interval, got %v, %v", got, err)
		}
	})
}

func TestDatabaseAcceptsOneMasterKey(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		for _, step := range []struct {
			digest string
			want   error
		}{{"one", nil}, {"one", nil}, {"two", store.ErrKey}} {
			if err := db.BindKey(t.Context(), step.digest); !errors.Is(err, step.want) {
				t.Fatalf("key %s: got %v, want %v", step.digest, err, step.want)
			}
		}
	})
}
