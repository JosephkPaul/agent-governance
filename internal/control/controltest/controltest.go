// Package controltest sets up everything that the gateways depend on, for
// their tests.
package controltest

import (
	"bytes"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tools"
)

// Kit is a platform without its network interfaces.
type Kit struct {
	*testing.T
	DB       *store.DB
	Keys     *secrets.Keyring
	Registry *registry.Registry
	Catalog  *catalog.Catalog
	Backends *backend.Manager
	Servers  *tools.Manager
	People   *identity.People
	Tokens   *identity.Tokens
	Rules    *control.Watcher
	Audit    *audit.Log
	Logger   *slog.Logger
}

// New returns a platform with the default policy and nothing else in it.
func New(t *testing.T, db *store.DB) *Kit {
	t.Helper()
	k := &Kit{T: t, DB: db, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var err error
	k.Keys, err = secrets.New(bytes.Repeat([]byte{7}, 32))
	k.Check(err)
	k.Check(policy.EnsureDefault(t.Context(), db))
	k.Registry = registry.New(db, k.Keys, registry.Rules{KeyLifetime: time.Hour, ReviewInterval: time.Hour})
	k.Catalog = catalog.New(db)
	k.Backends = backend.NewManager(db, k.Keys, k.Logger)
	k.Servers = tools.NewManager(db, k.Keys, k.Logger)
	k.People = identity.NewPeople(db, k.Keys)
	k.Tokens = identity.NewTokens(k.Keys.TokenKey(), "https://gateway.example")
	k.Audit = audit.Start(db, k.Logger)
	t.Cleanup(k.Audit.Close)
	t.Cleanup(k.Servers.Close)
	k.Rules, err = control.NewWatcher(t.Context(), control.Sources{
		DB: db, Registry: k.Registry, Catalog: k.Catalog, Backends: k.Backends, Tools: k.Servers, Log: k.Logger, Patience: time.Second,
	})
	k.Check(err)
	return k
}

// Check stops the test on an error.
func (k *Kit) Check(err error) {
	k.Helper()
	if err != nil {
		k.Fatal(err)
	}
}

// Refresh applies the changes that were made since the last call.
func (k *Kit) Refresh() {
	k.Helper()
	k.Check(k.Rules.Refresh(k.Context()))
}

// Agent registers and approves an agent and returns it with a key.
func (k *Kit) Agent(name string, change ...func(*registry.Spec)) (registry.Agent, string) {
	k.Helper()
	spec := registry.Spec{Name: name, Purpose: "Helps to test the platform.", Sponsor: "sponsor@example.org", Owner: "owner@example.org", Team: "qa", RiskTier: "high"}
	for _, fn := range change {
		fn(&spec)
	}
	a, err := k.Registry.Create(k.Context(), "test", "manual", spec)
	k.Check(err)
	_, err = k.Registry.Approve(k.Context(), "test", a.ID, "")
	k.Check(err)
	_, key, err := k.Registry.IssueKey(k.Context(), "test", a.ID, "test")
	k.Check(err)
	a, err = k.Registry.Get(k.Context(), a.ID)
	k.Check(err)
	k.Refresh()
	return a, key
}

// Events returns the audit events of a kind, newest first.
func (k *Kit) Events(kind string) []audit.Row {
	k.Helper()
	rows, err := audit.List(k.Context(), k.DB, audit.Filter{Kind: kind})
	k.Check(err)
	return rows
}
