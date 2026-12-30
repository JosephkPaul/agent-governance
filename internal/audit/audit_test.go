package audit

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

func newSigner(t testing.TB) *Signer {
	t.Helper()
	keys, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSigner(keys.AuditKey())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func fill(t testing.TB, db *store.DB, n int) {
	t.Helper()
	err := db.Tx(t.Context(), func(tx *store.Tx) error {
		for i := range n {
			e := Event{Kind: "tool.call", Actor: "agent:a", AgentID: "a", Resource: fmt.Sprintf("tool:t%d", i), Decision: Allow, Detail: map[string]any{"n": i}}
			if err := Write(t.Context(), tx, e); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentAppendsVerify(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		signer := newSigner(t)
		l := Start(db, slog.New(slog.DiscardHandler))
		var wg sync.WaitGroup
		for i := range 50 {
			wg.Go(func() {
				if err := l.Append(t.Context(), Event{Kind: "llm.call", Actor: "agent:a", Resource: strconv.Itoa(i)}, Event{Kind: "x", Actor: "system"}); err != nil {
					t.Error(err)
				}
			})
			if i == 25 {
				wg.Wait()
				if err := signer.Checkpoint(t.Context(), db, ""); err != nil {
					t.Fatal(err)
				}
			}
		}
		wg.Wait()
		l.Close()
		if err := l.Append(t.Context(), Event{Kind: "late"}); !errors.Is(err, ErrClosed) {
			t.Errorf("append after close: got %v, want ErrClosed", err)
		}
		if err := signer.Checkpoint(t.Context(), db, ""); err != nil {
			t.Fatal(err)
		}
		r, err := Verify(t.Context(), db, signer.VerifierKey, nil)
		if err != nil || !r.OK() || r.Events != 100 || r.Checked != 100 || r.Checkpoints != 2 {
			t.Fatalf("got %+v, %v", r, err)
		}
	})
}

// The log is checked while the platform goes on writing to it.
func TestVerifyWhileWriting(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		signer, done := newSigner(t), make(chan struct{})
		fill(t, db, 20)
		var wg sync.WaitGroup
		wg.Go(func() {
			defer close(done)
			for i := range 150 {
				fill(t, db, 1)
				if i%10 == 0 {
					if err := signer.Checkpoint(t.Context(), db, ""); err != nil {
						t.Error(err)
					}
				}
			}
		})
		defer wg.Wait()
		for running := true; running; {
			select {
			case <-done:
				running = false
			default:
			}
			if r, err := Verify(t.Context(), db, signer.VerifierKey, nil); err != nil || !r.OK() || r.Checked != r.Events {
				t.Fatalf("got %+v, %v", r, err)
			}
		}
	})
}

func TestVerifyFindsTampering(t *testing.T) {
	for name, tc := range map[string]struct{ change, want string }{
		"edited record":     {`UPDATE audit_events SET record = REPLACE(record, 'allow', 'deny') WHERE seq = 5`, "event 5 was changed"},
		"edited column":     {`UPDATE audit_events SET decision = 'deny' WHERE seq = 5`, "indexed columns differ"},
		"deleted event":     {`DELETE FROM audit_events WHERE seq = 5`, "events 5 to 5 are missing"},
		"deleted tail":      {`DELETE FROM audit_events WHERE seq >= 8`, "events 8 to 9 are missing"},
		"deleted hash":      {`DELETE FROM audit_hashes WHERE idx = 0`, "the hash of event 0 is missing"},
		"other root":        {`UPDATE audit_hashes SET hash = (SELECT hash FROM audit_hashes WHERE idx = 0) WHERE idx = 1`, "do not match the signed checkpoint"},
		"truncated log":     {`UPDATE audit_head SET size = 8`, "events were removed from the end"},
		"forged inner hash": {`UPDATE audit_hashes SET hash = (SELECT hash FROM audit_hashes WHERE idx = 0) WHERE idx = 2`, "does not match its children"},
		"forged signature":  {`UPDATE audit_checkpoints SET note = REPLACE(note, '10', '11')`, "invalid signature"},
	} {
		t.Run(name, func(t *testing.T) {
			db, signer := storetest.Open(t), newSigner(t)
			fill(t, db, 10)
			if err := signer.Checkpoint(t.Context(), db, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(t.Context(), tc.change); err != nil {
				t.Fatal(err)
			}
			r, err := Verify(t.Context(), db, signer.VerifierKey, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(strings.Join(r.Problems, "\n"), tc.want) {
				t.Errorf("got problems %q, want one about %q", r.Problems, tc.want)
			}
		})
	}
}

func TestAnchorExposesFullRewrite(t *testing.T) {
	signer, anchor := newSigner(t), filepath.Join(t.TempDir(), "checkpoints")
	original := storetest.Open(t)
	fill(t, original, 4)
	if err := signer.Checkpoint(t.Context(), original, anchor); err != nil {
		t.Fatal(err)
	}
	// Someone with the signing key builds a new, internally consistent log.
	forged := storetest.Open(t)
	fill(t, forged, 3)
	if err := forged.Tx(t.Context(), func(tx *store.Tx) error { return Write(t.Context(), tx, Event{Kind: "forged"}) }); err != nil {
		t.Fatal(err)
	}
	if err := signer.Checkpoint(t.Context(), forged, ""); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(anchor)
	if err != nil {
		t.Fatal(err)
	}
	r, err := Verify(t.Context(), forged, signer.VerifierKey, SplitNotes(string(body)))
	if err != nil || r.OK() {
		t.Fatalf("the anchored checkpoint must expose the rewrite, got %+v, %v", r, err)
	}
}

func TestPruneKeepsLogVerifiable(t *testing.T) {
	db, signer := storetest.Open(t), newSigner(t)
	fill(t, db, 6)
	if _, err := db.Exec(t.Context(), `UPDATE audit_events SET at = 1000 WHERE seq < 4`); err != nil {
		t.Fatal(err)
	}
	if n, err := Prune(t.Context(), db, store.At(time.UnixMilli(2000))); err != nil || n != 4 {
		t.Fatalf("pruned %d, %v; want 4", n, err)
	}
	if err := signer.Checkpoint(t.Context(), db, ""); err != nil {
		t.Fatal(err)
	}
	if r, err := Verify(t.Context(), db, signer.VerifierKey, nil); err != nil || !r.OK() || r.Checked != 2 {
		t.Fatalf("got %+v, %v", r, err)
	}
}

func BenchmarkAppend(b *testing.B) {
	l := Start(storetest.Open(b), slog.New(slog.DiscardHandler))
	defer l.Close()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := l.Append(b.Context(), Event{Kind: "llm.call", Actor: "agent:a"}); err != nil {
				b.Error(err)
			}
		}
	})
}
