package approval

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

func TestOneApprovalAllowsOneCall(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		ctx := t.Context()
		want := Request{Kind: ToolCall, AgentID: "agt_1", Subject: "shop__cancel", Digest: "d1", Reason: "destructive"}
		obtain := func(r Request) Request {
			t.Helper()
			got, err := Obtain(ctx, db, r)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}
		first := obtain(want)
		if again := obtain(want); again.ID != first.ID || again.Status != Pending {
			t.Errorf("the same call must not ask twice, got %+v", again)
		}
		if _, err := Decide(ctx, db, "user:a", first.ID, true, "fine"); err != nil {
			t.Fatal(err)
		}
		if _, err := Decide(ctx, db, "user:b", first.ID, false, ""); !errors.Is(err, ErrState) {
			t.Errorf("got %v, want the first decision to stand", err)
		}
		other := want
		other.Digest = "d2"
		if r := obtain(other); r.Status != Pending {
			t.Errorf("an approval holds only for the arguments that were shown, got %s", r.Status)
		}
		if r := obtain(want); r.Status != Approved || r.ID != first.ID {
			t.Errorf("got %+v", r)
		}
		if r := obtain(want); r.Status != Pending || r.ID == first.ID {
			t.Errorf("the approval was used, so a new one is needed, got %+v", r)
		}
	})
}

func TestModelApprovalLasts(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		ctx := t.Context()
		r, err := Obtain(ctx, db, Request{Kind: ModelUse, AgentID: "agt_1", Subject: "lab/model"})
		if err != nil {
			t.Fatal(err)
		}
		if granted, _ := Granted(ctx, db, "agt_1"); granted["lab/model"] {
			t.Error("not decided yet")
		}
		if _, err := Decide(ctx, db, "user:a", r.ID, true, ""); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if granted, err := Granted(ctx, db, "agt_1"); !granted["lab/model"] || err != nil {
				t.Errorf("got %v, %v", granted, err)
			}
		}
		if granted, _ := Granted(ctx, db, "agt_2"); len(granted) > 0 {
			t.Error("another agent has no approval")
		}
	})
}

func TestParallelCallsShareOneRequest(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		ctx, call := t.Context(), Request{Kind: ToolCall, AgentID: "agt_1", Subject: "shop__cancel", Digest: "d"}
		ask := func() (allowed int64) {
			var n atomic.Int64
			var wg sync.WaitGroup
			for range 10 {
				wg.Go(func() {
					r, err := Obtain(ctx, db, call)
					if err != nil {
						t.Error(err)
					}
					if r.Status == Approved {
						n.Add(1)
					}
				})
			}
			wg.Wait()
			return n.Load()
		}
		ask()
		open, err := List(ctx, db, Pending, 10)
		if err != nil || len(open) != 1 {
			t.Fatalf("got %d requests, %v, want one", len(open), err)
		}
		if _, err := Decide(ctx, db, "user:a", open[0].ID, true, ""); err != nil {
			t.Fatal(err)
		}
		if n := ask(); n != 1 {
			t.Errorf("one approval allowed %d calls", n)
		}
	})
}

func TestExpiredRequest(t *testing.T) {
	db, ctx := storetest.Open(t), t.Context()
	r, err := Obtain(ctx, db, Request{Kind: ModelUse, AgentID: "agt_1", Subject: "lab/model"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, `UPDATE approvals SET expires_at = 5`); err != nil {
		t.Fatal(err)
	}
	if _, err := Decide(ctx, db, "user:a", r.ID, true, ""); !errors.Is(err, ErrState) || !strings.Contains(err.Error(), Expired) {
		t.Errorf("got %v, want to hear that it has expired", err)
	}
}
