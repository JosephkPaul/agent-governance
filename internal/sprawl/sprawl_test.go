package sprawl

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/budget"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/control/controltest"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
	"github.com/JosephkPaul/agent-governance/internal/tools"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

func inputs(k *controltest.Kit, now time.Time) Inputs {
	k.Helper()
	k.Refresh()
	people, err := k.People.List(k.Context())
	k.Check(err)
	servers, err := k.Servers.List(k.Context())
	k.Check(err)
	list, err := k.Servers.Tools(k.Context())
	k.Check(err)
	return Inputs{Rules: k.Rules.Now(), People: people, Servers: servers, Tools: list, Lifecycle: config.Default().Lifecycle, Now: now}
}

func kinds(found []Finding) map[string]Finding {
	out := make(map[string]Finding)
	for _, f := range found {
		out[f.Kind] = f
	}
	return out
}

func TestFindings(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		k := controltest.New(t, db)
		ctx := t.Context()
		k.Registry = registry.New(db, k.Keys, registry.Rules{KeyLifetime: 100 * 24 * time.Hour, ReviewInterval: 50 * 24 * time.Hour})
		addTools(k, "read_mail", "send_mail")
		addModels(k)

		mailer := func(s *registry.Spec) {
			s.Purpose, s.Tools = "Answers customer questions about invoices and refunds by mail", []string{"desk__*"}
		}
		first, _ := k.Agent("Invoice helper", mailer)
		k.Agent("Refund helper", mailer, func(s *registry.Spec) { s.Purpose += " and chat" })
		k.Agent("Reviewer", func(s *registry.Spec) {
			s.Purpose, s.Sponsor = "Reviews pull requests in the payment repository", "gone@example.org"
		})
		_, err := k.People.Create(ctx, "test", "admin@example.org", "Admin", "a long enough password", identity.Admin)
		k.Check(err)
		u, err := k.People.Create(ctx, "test", "gone@example.org", "Gone", "a long enough password", identity.Viewer)
		k.Check(err)
		k.Check(k.People.SetAccess(ctx, "test", u.ID, identity.Viewer, true))

		found, err := Check(ctx, db, inputs(k, time.Now()))
		k.Check(err)
		got := kinds(found)
		for _, kind := range []string{"ownerless", "overlap", "model_update", "model_review", "tool_review"} {
			if _, ok := got[kind]; !ok {
				t.Errorf("%s was not found in %+v", kind, found)
			}
		}
		for _, kind := range []string{"idle", "overdue_review", "unused_permissions", "key_expiring"} {
			if f, ok := got[kind]; ok {
				t.Errorf("found too early: %+v", f)
			}
		}

		// Sixty days later only the first agent has been working, and only
		// with one of its tools.
		later := time.Now().Add(60 * 24 * time.Hour)
		k.Check(k.Registry.Touch(ctx, map[string]time.Time{first.ID: later}, nil))
		s := session.New(first.ID, "x")
		k.Check(db.Tx(ctx, func(tx *store.Tx) error {
			s.State.V.HeadChanges = 25
			return session.Record(ctx, tx, s, session.Delta{Steps: 30, Denied: 12, Tokens: llm.Tokens{In: 1000}},
				trace.Span{TraceID: strings.Repeat("a", 32), SpanID: strings.Repeat("b", 16), AgentID: first.ID, Kind: trace.Tool, Tool: "desk__read_mail", StartedAt: store.At(later)})
		}))
		_, err = budget.Save(ctx, db, "test", budget.Budget{Scope: budget.Agent, ScopeID: first.ID, Period: budget.Total, LimitTokens: 1000})
		k.Check(err)
		k.Refresh()
		hold, err := budget.Reserve(ctx, db, k.Rules.Now().Budgets, budget.Subject{Agent: first.ID}, budget.Need{InputTokens: 10, OutputCap: 500})
		k.Check(err)
		k.Check(db.Tx(ctx, func(tx *store.Tx) error { return hold.Settle(ctx, tx, 0, 950) }))
		k.Check(k.Audit.Append(ctx, audit.Event{Kind: "model.refuse", Actor: "x", AgentID: first.ID, Decision: audit.Deny, Detail: map[string]any{"code": "loop_detected"}}))

		found, err = Check(ctx, db, inputs(k, later))
		k.Check(err)
		got = kinds(found)
		for kind, agent := range map[string]string{"idle": "", "overdue_review": "", "unused_permissions": first.ID, "over_budget": first.ID} {
			if f, ok := got[kind]; !ok || agent != "" && f.AgentID != agent {
				t.Errorf("%s was not found for the right agent, got %+v", kind, f)
			}
		}
		if unused := got["unused_permissions"].Detail.V["unused"]; !slices.Equal(unused.([]string), []string{"desk__send_mail"}) {
			t.Errorf("got %v", unused)
		}
		found, err = Check(ctx, db, inputs(k, time.Now())) // these look at the last days
		k.Check(err)
		got = kinds(found)
		for _, kind := range []string{"loop", "often_refused", "unstable_prompt"} {
			if got[kind].AgentID != first.ID {
				t.Errorf("%s was not found in %+v", kind, found)
			}
		}
	})
}

func addTools(k *controltest.Kit, names ...string) {
	server := mcp.NewServer(&mcp.Implementation{Name: "desk", Version: "1"}, nil)
	for _, name := range append(names, "unreviewed") {
		mcp.AddTool(server, &mcp.Tool{Name: name}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{}, nil, nil
		})
	}
	h := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	k.Cleanup(h.Close)
	_, err := k.Servers.Save(k.Context(), "test", "", tools.Input{Name: "desk", URL: h.URL, Internal: true, Enabled: true})
	k.Check(err)
	_, err = k.Servers.Refresh(k.Context())
	k.Check(err)
	list, err := k.Servers.Tools(k.Context())
	k.Check(err)
	for _, tool := range list {
		if slices.Contains(names, tool.Name) {
			_, err := k.Servers.Decide(k.Context(), "test", tool.ID, tools.Verdict{Status: tools.Approved, Effect: policy.Read, Hash: tool.Hash})
			k.Check(err)
		}
	}
}

func addModels(k *controltest.Kit) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"qwen3.6-27b"},{"id":"my-own-finetune"}]}`))
	}))
	k.Cleanup(h.Close)
	k.Check(k.Catalog.EnsureSeed(k.Context()))
	yes := true
	_, err := k.Backends.Save(k.Context(), "test", "", backend.Input{Name: "local", Kind: backend.OpenAI, BaseURL: h.URL, SelfHosted: &yes, Enabled: true})
	k.Check(err)
	_, err = k.Backends.Refresh(k.Context())
	k.Check(err)
	k.Check(k.Catalog.Decide(k.Context(), "test", "alibaba/qwen3.6-27b", catalog.Approved, ""))
}

func TestUpdate(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		ctx := t.Context()
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		status := func(want string, n int) []Finding {
			t.Helper()
			list, err := Findings(ctx, db, want)
			if err != nil || len(list) != n {
				t.Fatalf("got %+v, %v, want %d that are %s", list, err, n, want)
			}
			return list
		}
		a := Finding{Kind: "idle", Subject: "a", Severity: Medium, Title: "one"}
		b := Finding{Kind: "idle", Subject: "b", Severity: High, Title: "two"}
		check(Update(ctx, db, []Finding{a, b}))
		if list := status(Open, 2); list[0].Title != "two" {
			t.Errorf("the most severe one must come first, got %+v", list)
		} else {
			check(Dismiss(ctx, db, "user:x", list[1].ID, "Used once a year", true))
		}
		a.Title = "one, changed"
		check(Update(ctx, db, []Finding{a})) // b is gone
		if d := status(Dismissed, 1); d[0].Title != "one, changed" || d[0].Note != "Used once a year" {
			t.Errorf("got %+v", d)
		}
		status(Closed, 1)
		check(Update(ctx, db, []Finding{a, b})) // b is back
		status(Open, 1)
		if err := Dismiss(ctx, db, "user:x", "fnd_unknown", "", true); !errors.Is(err, ErrStatus) {
			t.Errorf("got %v", err)
		}
	})
}

func TestIdleAgentsAreSuspended(t *testing.T) {
	k := controltest.New(t, storetest.Open(t))
	a, _ := k.Agent("sleeper")
	in := inputs(k, time.Now().Add(100*24*time.Hour))
	if n, err := SuspendIdle(t.Context(), k.Registry, in); err != nil || n != 1 {
		t.Fatalf("got %d, %v", n, err)
	}
	a, err := k.Registry.Get(t.Context(), a.ID)
	k.Check(err)
	if a.Containment != registry.Suspended || !strings.Contains(a.ContainmentReason, "100 days") {
		t.Errorf("got %s: %s", a.Containment, a.ContainmentReason)
	}
	_, err = k.Registry.Contain(t.Context(), "user:x", a.ID, registry.Active, "Still needed")
	k.Check(err)
	if n, err := SuspendIdle(t.Context(), k.Registry, inputs(k, time.Now().Add(time.Hour))); err != nil || n != 0 {
		t.Errorf("an agent that was just woken up was stopped again: %d, %v", n, err)
	}
}

func TestDiscoveries(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		k := controltest.New(t, db)
		ctx := t.Context()
		seen, err := Sight(ctx, db, "test", Sighting{Source: Telemetry, Name: "Bot"}, Sighting{Source: Repository, Name: "bot", Location: "git/x"}, Sighting{Source: Telemetry, Name: "bot"})
		if err != nil || seen[0].ID != seen[2].ID || seen[0].ID == seen[1].ID || seen[2].Sightings != 2 {
			t.Fatalf("got %+v, %v", seen, err)
		}
		s := session.New(seen[0].ID, "x")
		k.Check(db.Tx(ctx, func(tx *store.Tx) error { return session.Record(ctx, tx, s, session.Delta{Steps: 3, CostUSD: 2}) }))
		found, err := Check(ctx, db, inputs(k, time.Now()))
		k.Check(err)
		k.Check(Update(ctx, db, found))
		a, _ := k.Agent("bot")
		k.Check(Resolve(ctx, db, "test", seen[0].ID, Registered, a.ID))
		if s, err := session.Get(ctx, db, s.ID); err != nil || s.AgentID != a.ID {
			t.Errorf("the history must move to the agent, got %+v, %v", s, err)
		}
		open, err := Findings(ctx, db, Open)
		k.Check(err)
		c := Cover(k.Rules.Now().Agents, open)
		if c.Known != 3 || c.Governed != 1 || c.Unregistered != 2 {
			t.Errorf("got %+v", c)
		}
		if left, err := Discoveries(ctx, db, Open); err != nil || len(left) != 1 {
			t.Errorf("got %+v, %v", left, err)
		}
	})
}

func TestSimilarTo(t *testing.T) {
	k := controltest.New(t, storetest.Open(t))
	k.Agent("Invoice bot", func(s *registry.Spec) { s.Purpose = "Answers customer questions about invoices and refunds" })
	k.Agent("Reviewer", func(s *registry.Spec) { s.Purpose = "Reviews pull requests in the payment repository" })
	list, err := k.Registry.List(t.Context())
	k.Check(err)
	agents := []*registry.Agent{&list[0], &list[1]}
	got := SimilarTo(registry.Spec{Name: "Refund bot", Purpose: "Answers questions of customers about refunds and invoices"}, agents)
	if len(got) != 1 || got[0].Agent.Spec.V.Name != "Invoice bot" {
		t.Errorf("got %+v", got)
	}
	if got := SimilarTo(registry.Spec{Name: "Bot", Purpose: "helps"}, agents); len(got) != 0 {
		t.Errorf("a purpose that says nothing resembles nothing, got %+v", got)
	}
}

func TestScan(t *testing.T) {
	root := t.TempDir()
	for name, text := range map[string]string{
		".git/config":                  "[core]\n\tbare = false\n[remote \"origin\"]\n\turl = https://user:secret@git.example/team/shop.git\n",
		"README.md":                    "crewai is great, see api.openai.com",
		"bot/pyproject.toml":           "[project]\ndependencies = [\"langgraph>=1.0\", \"openai\"]\n",
		"bot/src/main.py":              "import os\nfrom crewai import Agent\nclient = OpenAI(base_url='https://api.openai.com/v1')\n",
		"web/package.json":             `{"dependencies":{"ai":"7.0.0","react":"20"}}`,
		"web/node_modules/x/x.py":      "import langchain",
		"svc/go.mod":                   "module x\nrequire github.com/modelcontextprotocol/go-sdk v1.9.1\n",
		".mcp.json":                    `{"mcpServers":{"github":{"command":"x","env":{"TOKEN":"abc"}}}}`,
		".claude/agents/reviewer.md":   "---\nname: reviewer\n---\n",
		"docs/notes.txt":               "nothing",
		"plain/requirements-extra.txt": "requests==2\n",
	} {
		file := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Scan(root)
	if err != nil || len(got) != 4 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if s := got[0]; s.Name != "shop" || s.Location != "git.example/team/shop" || s.Framework != "Claude Code agent" || !slices.Equal(s.Evidence["mcp_servers"].([]string), []string{"github"}) {
		t.Errorf("got %+v", s)
	}
	if s := got[1]; s.Name != "bot" || s.Location != "git.example/team/shop/bot" || s.Framework != "LangGraph" ||
		!slices.Equal(s.Evidence["frameworks"].([]string), []string{"LangGraph", "CrewAI", "OpenAI client"}) || !slices.Equal(s.Evidence["hosted_services"].([]string), []string{"api.openai.com"}) {
		t.Errorf("got %+v", s)
	}
	if got[2].Framework != "MCP server or client" || got[3].Framework != "Vercel AI SDK" {
		t.Errorf("got %+v", got[2:])
	}
}
