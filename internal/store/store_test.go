package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

func TestTextFromOutsideIsCleaned(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		if err := store.Insert(t.Context(), db, "budgets", budget{ID: "b1", CreatedBy: "caf\xe9 \x00zero"}); err != nil {
			t.Fatal(err)
		}
		got, err := store.Get[budget](t.Context(), db, "SELECT * FROM budgets WHERE created_by = ?", "caf\xe9 \x00zero")
		if err != nil || got.CreatedBy != "caf\uFFFD zero" {
			t.Errorf("got %q, %v", got.CreatedBy, err)
		}
		if v, err := (store.JSON[string]{V: "caf\xe9 \x00"}).Value(); v != "\"caf\uFFFD \\u0000\"" || err != nil {
			t.Errorf("got %v, %v", v, err)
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

// What a change has read must still be true when it writes.
func TestChangesDoNotOverlap(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		ctx := t.Context()
		if err := store.Insert(ctx, db, "budgets", budget{ID: "b1"}); err != nil {
			t.Fatal(err)
		}
		const changes = 20
		var wg sync.WaitGroup
		for range changes {
			wg.Go(func() {
				if err := db.Change(ctx, func(tx *store.Tx) error {
					b, err := store.Get[budget](ctx, tx, "SELECT * FROM budgets WHERE id = 'b1'")
					if err != nil {
						return err
					}
					time.Sleep(time.Millisecond)
					b.LimitTokens++
					return store.Upsert(ctx, tx, "budgets", "id", b)
				}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if b, err := store.Get[budget](ctx, db, "SELECT * FROM budgets WHERE id = 'b1'"); err != nil || b.LimitTokens != changes {
			t.Errorf("%d of %d changes are left, %v", b.LimitTokens, changes, err)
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

// Another process learns of a change when it is committed, and not before.
func TestChangesAreAnnounced(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		ctx, cancel := context.WithCancel(t.Context())
		wake, done := make(chan struct{}, 1), make(chan error, 1)
		go func() { done <- db.Follow(ctx, wake) }()
		defer func() {
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Errorf("following ended with %v", err)
			}
		}()
		if db.Kind() == "sqlite" {
			return // it cannot announce anything, and must only end in time
		}
		woken := func(within time.Duration) bool {
			select {
			case <-wake:
				return true
			case <-time.After(within):
				return false
			}
		}
		if !woken(10 * time.Second) {
			t.Fatal("it does not listen")
		}
		if _, err := db.Exec(ctx, `SELECT pg_notify('agentgov_control', 'another_schema')`); err != nil || woken(100*time.Millisecond) {
			t.Errorf("another installation in the same database must not count, %v", err)
		}
		for name, change := range map[string]func(context.Context, *store.Tx) error{
			"bump": store.Bump,
			"halt": func(ctx context.Context, tx *store.Tx) error { return store.SetHalt(ctx, tx, true, "x", "y") },
		} {
			err := db.Tx(ctx, func(tx *store.Tx) error {
				if err := change(ctx, tx); err != nil {
					return err
				}
				if woken(100 * time.Millisecond) {
					t.Errorf("%s: a change that is not committed was announced", name)
				}
				return nil
			})
			if err != nil || !woken(10*time.Second) {
				t.Errorf("%s was not announced, %v", name, err)
			}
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

func TestOlderProgramRefusesNewerDatabase(t *testing.T) {
	url := "sqlite:" + filepath.Join(t.TempDir(), "test.db")
	db, err := store.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(t.Context(), `INSERT INTO schema_migrations (name, applied_at) VALUES ('migrations/9999_future.sql', 0)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = store.Open(t.Context(), url); err == nil || !strings.Contains(err.Error(), "newer version") {
		t.Errorf("got %v, %v", db, err)
	}
}
