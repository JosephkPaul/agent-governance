package registry

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

func newRegistry(t *testing.T, db *store.DB, rules Rules) *Registry {
	t.Helper()
	keys, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if rules.KeyLifetime == 0 {
		rules.KeyLifetime = time.Hour
	}
	return New(db, keys, rules)
}

func validSpec() Spec {
	return Spec{Name: "Invoice Bot", Purpose: "Reads invoices and files them", Sponsor: "dana@example.com", Models: []string{"qwen/*"}, Tools: []string{"files__read_*"}}
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func TestApprovalKeepsOldPermissionsUntilApproved(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		r, ctx, agent := newRegistry(t, db, Rules{ReviewInterval: time.Hour}), t.Context(), must[Agent](t)
		a := agent(r.Create(ctx, "user:a", "registered", validSpec()))
		if a.Blocked() == "" {
			t.Fatal("a new agent must be blocked until it is approved")
		}
		a = agent(r.Approve(ctx, "user:b", a.ID, "ok"))
		if a.Blocked() != "" || a.Revision != 1 || a.ReviewDue.IsZero() {
			t.Fatalf("after approval: %+v", a)
		}

		// A new description applies at once; a new permission waits.
		spec := a.Spec.V
		spec.Repository = "https://example.com/repo"
		if a = agent(r.Update(ctx, "user:a", a.ID, spec)); a.Proposed.V != nil || a.Spec.V.Repository == "" {
			t.Fatalf("a change without new rights must apply at once: %+v", a)
		}
		spec.Tools = []string{"files__*"}
		a = agent(r.Update(ctx, "user:a", a.ID, spec))
		if a.Proposed.V == nil || a.Spec.V.MayUseTool("files__delete") || !a.Spec.V.MayUseTool("files__read_all") {
			t.Fatalf("a new permission must wait while the old ones stay in force: %+v", a)
		}
		if a = agent(r.Reject(ctx, "user:b", a.ID, "too broad")); a.Proposed.V != nil || a.Approval != Approved {
			t.Fatalf("a rejected change must keep the approved spec: %+v", a)
		}
		agent(r.Update(ctx, "user:a", a.ID, spec))
		if a = agent(r.Approve(ctx, "user:b", a.ID, "")); !a.Spec.V.MayUseTool("files__delete") || a.Revision != 2 {
			t.Fatalf("after the second approval: %+v", a)
		}
		if revs := must[[]Revision](t)(r.Revisions(ctx, a.ID)); len(revs) != 2 || revs[1].Spec.V.MayUseTool("files__delete") {
			t.Fatalf("history must keep both specs, got %+v", revs)
		}
		events := must[[]audit.Row](t)(audit.List(ctx, db, audit.Filter{AgentID: a.ID, Limit: 10}))
		var kinds []string
		for _, e := range events {
			kinds = append(kinds, e.Kind)
		}
		want := []string{"agent.approve", "agent.propose", "agent.reject", "agent.propose", "agent.update", "agent.approve", "agent.register"}
		if !slices.Equal(kinds, want) {
			t.Fatalf("audit events: got %v, want %v", kinds, want)
		}
	})
}

func TestSecondPersonRule(t *testing.T) {
	r := newRegistry(t, storetest.Open(t), Rules{SecondPerson: true})
	a := must[Agent](t)(r.Create(t.Context(), "user:a", "registered", validSpec()))
	if _, err := r.Approve(t.Context(), "user:a", a.ID, ""); !errors.Is(err, ErrSecondPerson) {
		t.Fatalf("got %v, want ErrSecondPerson", err)
	}
	// Whoever changes the registration cannot approve the result either.
	spec := validSpec()
	spec.Tools = []string{"*"}
	must[Agent](t)(r.Update(t.Context(), "user:b", a.ID, spec))
	if _, err := r.Approve(t.Context(), "user:b", a.ID, ""); !errors.Is(err, ErrSecondPerson) {
		t.Fatalf("got %v, want ErrSecondPerson", err)
	}
	if _, err := r.Approve(t.Context(), "user:a", a.ID, ""); err != nil {
		t.Fatal(err)
	}
}

func TestContainment(t *testing.T) {
	db := storetest.Open(t)
	r, ctx, agent := newRegistry(t, db, Rules{}), t.Context(), must[Agent](t)
	a := agent(r.Create(ctx, "user:a", "registered", validSpec()))
	agent(r.Approve(ctx, "user:a", a.ID, ""))
	before := must[store.Control](t)(store.GetControl(ctx, db))
	if a = agent(r.Contain(ctx, "user:a", a.ID, Suspended, "incident")); a.Blocked() == "" || a.TokensValidFrom.IsZero() {
		t.Fatalf("a suspended agent must be blocked and lose its tokens: %+v", a)
	}
	if after := must[store.Control](t)(store.GetControl(ctx, db)); after.Version <= before.Version {
		t.Fatal("containment must bump the control version")
	}
	if a = agent(r.Contain(ctx, "user:a", a.ID, Active, "resolved")); a.Blocked() != "" {
		t.Fatalf("got %q", a.Blocked())
	}
	if _, _, err := r.IssueKey(ctx, "user:a", a.ID, "one"); err != nil {
		t.Fatal(err)
	}
	agent(r.Contain(ctx, "user:a", a.ID, Retired, "replaced"))
	if keys := must[[]Key](t)(r.Keys(ctx, a.ID)); len(keys) != 1 || keys[0].Valid(time.Now()) {
		t.Fatalf("retiring must revoke all keys, got %+v", keys)
	}
	if _, err := r.Contain(ctx, "user:a", a.ID, Active, ""); !errors.Is(err, ErrState) {
		t.Fatalf("a retired agent must not return, got %v", err)
	}
}

func TestKeyRotation(t *testing.T) {
	r, ctx := newRegistry(t, storetest.Open(t), Rules{}), t.Context()
	a := must[Agent](t)(r.Create(ctx, "user:a", "registered", validSpec()))
	first, plain, err := r.IssueKey(ctx, "user:a", a.Slug, "first")
	if err != nil {
		t.Fatal(err)
	}
	id, secret, ok := ParseKey(plain)
	if !ok || id != first.ID || !r.keys.CheckSecret(secret, first.Hash) {
		t.Fatalf("the plain key must match its record: %q", plain)
	}
	if _, _, err := r.IssueKey(ctx, "user:a", a.ID, "second"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.IssueKey(ctx, "user:a", a.ID, "third"); !errors.Is(err, ErrState) {
		t.Fatalf("a third active key must be refused, got %v", err)
	}
	if err := r.RevokeKey(ctx, "user:a", a.ID, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.RevokeKey(ctx, "user:a", a.ID, first.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoking twice: got %v", err)
	}
}

func TestSpecValidation(t *testing.T) {
	r := newRegistry(t, storetest.Open(t), Rules{})
	for name, change := range map[string]func(*Spec){
		"no name":        func(s *Spec) { s.Name = " - " },
		"short purpose":  func(s *Spec) { s.Purpose = "stuff" },
		"bad tier":       func(s *Spec) { s.RiskTier = "extreme" },
		"bad data class": func(s *Spec) { s.DataClasses = []string{"secret"} },
		"bad pattern":    func(s *Spec) { s.Tools = []string{"files__["} },
	} {
		spec := validSpec()
		change(&spec)
		if _, err := r.Create(t.Context(), "user:a", "registered", spec); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
	if _, err := r.Create(t.Context(), "user:a", "registered", validSpec()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Create(t.Context(), "user:a", "registered", validSpec()); !errors.Is(err, ErrInvalid) {
		t.Errorf("a duplicate name must be refused, got %v", err)
	}
}
