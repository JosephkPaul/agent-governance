package control_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/control/controltest"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
	"github.com/JosephkPaul/agent-governance/internal/tools"
)

func TestSnapshotFollowsChanges(t *testing.T) {
	k := controltest.New(t, storetest.Open(t))
	changes := 0
	k.Rules.OnChange(func(*control.Snapshot) { changes++ })

	models := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"data":[{"id":"lab/one"}]}`)) }))
	defer models.Close()
	server := mcp.NewServer(&mcp.Implementation{Name: "x", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "look"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{}, nil, nil
	})
	upstream := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	defer upstream.Close()

	k.Check(k.Catalog.PutCustom(t.Context(), "test", catalog.Card{ID: "lab/one", Name: "One", License: "MIT", Kind: catalog.Chat, Context: 8000}))
	yes, token := true, "secret-of-the-server"
	in := backend.Input{Name: "local", Kind: backend.OpenAI, BaseURL: models.URL, APIKey: &token, SelfHosted: &yes, Enabled: true}
	b, err := k.Backends.Save(t.Context(), "test", "", in)
	k.Check(err)
	_, err = k.Backends.Refresh(t.Context())
	k.Check(err)
	s, err := k.Servers.Save(t.Context(), "test", "", tools.Input{Name: "x", URL: upstream.URL, Internal: true, Enabled: true})
	k.Check(err)
	_, err = k.Servers.Refresh(t.Context())
	k.Check(err)
	k.Refresh()
	first := k.Rules.Now()
	if len(first.Deployments) != 1 || len(first.Tools) != 0 {
		t.Fatalf("got %d deployments and %d tools, want 1 and none before a review", len(first.Deployments), len(first.Tools))
	}
	for _, d := range first.Deployments {
		if d.APIKey != token || d.Model == nil || d.Policy().License == "" {
			t.Errorf("got %+v", d)
		}
	}
	seen := changes
	k.Refresh()
	if k.Rules.Now() != first || changes != seen {
		t.Error("nothing has changed, so the snapshot must stay")
	}

	list, err := k.Servers.Tools(t.Context())
	k.Check(err)
	_, err = k.Servers.Decide(t.Context(), "test", list[0].ID, tools.Verdict{Status: tools.Approved, Effect: policy.Read, Hash: list[0].Hash})
	k.Check(err)
	k.Refresh()
	reviewed := k.Rules.Now().Tools["x__look"]
	if reviewed == nil || reviewed.Input == nil || changes != seen+1 {
		t.Fatalf("got %+v after %d changes", reviewed, changes-seen)
	}
	k.Agent("somebody")
	if again := k.Rules.Now().Tools["x__look"]; again.Input != reviewed.Input {
		t.Error("an unchanged tool must not be compiled again")
	}

	in.Enabled = false
	_, err = k.Backends.Save(t.Context(), "test", b.ID, in)
	k.Check(err)
	_, err = k.Servers.Save(t.Context(), "test", s.ID, tools.Input{Name: "x", URL: upstream.URL, Internal: true})
	k.Check(err)
	k.Refresh()
	if now := k.Rules.Now(); len(now.Deployments) != 0 || len(now.Tools) != 0 {
		t.Errorf("got %d deployments and %d tools of servers that are switched off", len(now.Deployments), len(now.Tools))
	}
	if first.Deployments == nil || len(first.Deployments) != 1 {
		t.Error("an older snapshot must stay as it was")
	}
}

// A process without its database could miss an emergency stop.
func TestLostDatabaseStopsEverything(t *testing.T) {
	k := controltest.New(t, storetest.Open(t))
	agent, _ := k.Agent("somebody")
	ctx, stop := context.WithCancel(t.Context())
	var watch sync.WaitGroup
	watch.Go(func() { k.Rules.Run(ctx) })
	defer watch.Wait()
	defer stop()

	blocked := func() bool { return k.Rules.Now().Blocked(agent.ID) != "" }
	wait := func(want bool, why string) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); blocked() != want; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal(why)
			}
		}
	}
	if blocked() {
		t.Fatal("the database works")
	}
	_, err := k.DB.Exec(t.Context(), `PRAGMA query_only = 1`)
	k.Check(err)
	k.Rules.Unrecorded()
	wait(true, "the database takes nothing in, but the agents go on")
	_, err = k.DB.Exec(t.Context(), `PRAGMA query_only = 0`)
	k.Check(err)
	wait(false, "the database works again, but the agents are still stopped")
	k.Check(k.DB.Close())
	wait(true, "the database is gone, but the agents go on")
}
