// Package demo runs the platform with an invented organisation: agents, model
// servers, and tool servers that exist only in this process. It shows how the
// platform looks in use, without a model, a key, or a network.
package demo

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/app"
	"github.com/JosephkPaul/agent-governance/internal/budget"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/sprawl"
	"github.com/JosephkPaul/agent-governance/internal/tools"
)

// Suffix marks the version of a platform that holds invented data.
const Suffix = "-demo"

// Admin is the account to sign in with.
const Admin = "admin@demo.example"

const actor = "system:demo"

// Run starts the demo and ends it with the context. Its data is gone
// afterwards.
func Run(ctx context.Context, cfg config.Config, version string, dashboard fs.FS, out io.Writer, log *slog.Logger) error {
	dir, err := os.MkdirTemp("", "agentgov-demo-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	password := rand.Text()[:12]
	a, w, err := Open(ctx, cfg, dir, version, password, dashboard, log)
	if err != nil {
		return err
	}
	defer w.close()
	defer a.Close()
	_, _ = fmt.Fprintf(out, "\nThis is a demo. Its agents, people, and numbers are invented.\n\n  Dashboard: %s\n  Email:     %s\n  Password:  %s\n\nPress Ctrl+C to stop.\n\n", cfg.Admin.PublicURL, Admin, password)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go w.keepBusy(ctx)
	return a.Run(ctx)
}

// Open builds the demo in a directory without serving it.
func Open(ctx context.Context, cfg config.Config, dir, version, password string, dashboard fs.FS, log *slog.Logger) (_ *app.App, _ *world, err error) {
	w, err := newWorld(ctx)
	if err != nil {
		return nil, nil, err
	}
	w.gateway = config.LocalURL(cfg.Gateway.Listen, cfg.Gateway.TLS)
	yes := true
	cfg.Database, cfg.KeyFile = "sqlite:"+filepath.Join(dir, "demo.db"), filepath.Join(dir, "master.key")
	cfg.Catalog.Interval = 0
	cfg.Backends = []config.Backend{
		{Name: "gpu-server", Kind: "openai", URL: w.url + "/own", SelfHosted: &yes},
		{Name: "hosted-models", Kind: "openai", URL: w.url + "/hosted", SelfHosted: new(bool)},
	}
	cfg.Servers = nil
	for _, s := range toolServers {
		cfg.Servers = append(cfg.Servers, config.Server{Name: s.name, URL: w.url + "/mcp/" + s.name, Internal: true})
	}
	a, err := app.Open(ctx, cfg, version+Suffix, dashboard, log)
	if err != nil {
		w.close()
		return nil, nil, err
	}
	w.app = a
	if err := w.fill(ctx, password); err != nil {
		a.Close()
		w.close()
		return nil, nil, fmt.Errorf("prepare the demo: %w", err)
	}
	return a, w, nil
}

// fill creates the organisation.
func (w *world) fill(ctx context.Context, password string) error {
	steps := []func(context.Context) error{
		func(ctx context.Context) error { return w.people(ctx, password) },
		w.models, w.tools, w.agents, w.budgets, w.unregistered, w.app.Rules.Refresh, w.history, w.app.Rules.Refresh, w.app.CheckSprawl,
	}
	for _, step := range steps {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (w *world) people(ctx context.Context, password string) error {
	for _, p := range []struct {
		email, name string
		role        identity.Role
	}{
		{Admin, "Demo Admin", identity.Admin}, {"lena.fischer@demo.example", "Lena Fischer", identity.Approver},
		{"tom.okafor@demo.example", "Tom Okafor", identity.Operator}, {"mira.sandoval@demo.example", "Mira Sandoval", identity.Approver},
		{"rob.weiss@demo.example", "Rob Weiss", identity.Viewer},
	} {
		if p.email != Admin {
			password = rand.Text()
		}
		u, err := w.app.People.Create(ctx, actor, p.email, p.name, password, p.role)
		if err != nil {
			return err
		}
		if p.name == "Rob Weiss" { // has left, but one agent still names Rob
			if err := w.app.People.SetAccess(ctx, actor, u.ID, p.role, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *world) models(ctx context.Context) error {
	if _, err := w.app.Backends.Refresh(ctx); err != nil {
		return err
	}
	for id, m := range quality {
		if err := w.app.Catalog.Decide(ctx, actor, id, m.state, m.note); err != nil {
			return err
		}
	}
	return nil
}

func (w *world) tools(ctx context.Context) error {
	if _, err := w.app.Servers.Refresh(ctx); err != nil {
		return err
	}
	all, err := w.app.Servers.Tools(ctx)
	if err != nil {
		return err
	}
	for _, t := range all {
		def := w.definition(t.Name)
		if def.unreviewed {
			continue
		}
		if _, err := w.app.Servers.Decide(ctx, actor, t.ID, tools.Verdict{
			Status: tools.Approved, Effect: def.effect, OpenWorld: def.open, Sensitive: def.sensitive, Hash: t.Hash,
		}); err != nil {
			return fmt.Errorf("approve %s: %w", t.Name, err)
		}
	}
	// After the review this server offers something else under the same name.
	w.poison()
	_, err = w.app.Servers.Refresh(ctx)
	return err
}

func (w *world) agents(ctx context.Context) error {
	const lena, tom, mira, rob = "lena.fischer@demo.example", "tom.okafor@demo.example", "mira.sandoval@demo.example", "rob.weiss@demo.example"
	for _, spec := range []registry.Spec{
		{Name: "Support triage", Purpose: "Sorts new support tickets, finds related ones, and writes a first answer.", Sponsor: lena, Owner: tom, Team: "support", Environment: "production", RiskTier: "medium", DataClasses: []string{"internal"}, Tools: []string{"helpdesk__*", "crm__get_customer"}, Framework: "langgraph"},
		{Name: "Code reviewer", Purpose: "Reviews pull requests, looks for bugs, and repairs broken builds.", Sponsor: tom, Owner: tom, Team: "engineering", Environment: "production", RiskTier: "medium", DataClasses: []string{"internal"}, Tools: []string{"repository__*"}, Framework: "claude-agent-sdk", Repository: "https://git.demo.example/platform/reviewer"},
		{Name: "Invoice reader", Purpose: "Reads incoming invoices and posts them to the ledger.", Sponsor: mira, Owner: tom, Team: "finance", Environment: "production", RiskTier: "high", DataClasses: []string{"confidential"}, Tools: []string{"ledger__*"}},
		{Name: "Market researcher", Purpose: "Collects news about competitors from the web and summarises it.", Sponsor: lena, Owner: lena, Team: "marketing", Environment: "production", RiskTier: "medium", DataClasses: []string{"public"}, Tools: []string{"web__*"}, Framework: "crewai"},
		{Name: "Data analyst", Purpose: "Answers questions about usage and churn with queries on the warehouse.", Sponsor: mira, Owner: tom, Team: "data", Environment: "production", RiskTier: "medium", DataClasses: []string{"internal"}, Tools: []string{"warehouse__*", "crm__*"}},
		{Name: "Release notes writer", Purpose: "Turns lists of changes into release notes for customers.", Sponsor: tom, Owner: tom, Team: "engineering", Environment: "production", RiskTier: "low", DataClasses: []string{"public"}},
		{Name: "Ticket helper", Purpose: "Sorts support tickets, finds related tickets, and writes answers.", Sponsor: mira, Owner: mira, Team: "sales", Environment: "staging", RiskTier: "medium", DataClasses: []string{"internal"}, Tools: []string{"helpdesk__*"}},
		{Name: "Nightly cleanup", Purpose: "Removes old records from the warehouse every night.", Sponsor: rob, Owner: rob, Team: "data", Environment: "production", RiskTier: "high", DataClasses: []string{"internal"}, Tools: []string{"warehouse__*"}},
		{Name: "Onboarding guide", Purpose: "Answers questions of new employees about contracts and benefits.", Sponsor: lena, Owner: lena, Team: "people", Environment: "development", RiskTier: "high", DataClasses: []string{"confidential"}, Tools: []string{"helpdesk__search_tickets"}},
	} {
		a, err := w.app.Registry.Create(ctx, actor, "manual", spec)
		if err != nil {
			return err
		}
		w.slugs[spec.Name] = a.ID
		if spec.Name == "Onboarding guide" {
			continue // waits for approval
		}
		if _, err := w.app.Registry.Approve(ctx, actor, a.ID, "reviewed for the demo"); err != nil {
			return err
		}
		_, secret, err := w.app.Registry.IssueKey(ctx, actor, a.ID, "production")
		if err != nil {
			return err
		}
		w.keys[spec.Name] = secret
	}
	_, err := w.app.Registry.Contain(ctx, actor, w.slugs["Ticket helper"], registry.Quarantined, "Answers of this agent went to the wrong customers.")
	return err
}

func (w *world) budgets(ctx context.Context) error {
	for _, b := range []budget.Budget{
		{Scope: budget.Organisation, Period: budget.Month, LimitUSD: 400},
		{Scope: budget.Team, ScopeID: "engineering", Period: budget.Month, LimitUSD: 150},
		{Scope: budget.Agent, ScopeID: w.slugs["Market researcher"], Period: budget.Day, LimitUSD: 5},
		{Scope: budget.Session, Period: "", LimitUSD: 1},
	} {
		if _, err := budget.Save(ctx, w.app.DB, actor, b); err != nil {
			return err
		}
	}
	return nil
}

func (w *world) unregistered(ctx context.Context) error {
	_, err := sprawl.Sight(ctx, w.app.DB, actor,
		sprawl.Sighting{Source: sprawl.Telemetry, Name: "lead-scraper", Location: "sales-laptop-14", Framework: "langchain", Evidence: map[string]any{"model": "gpt-oss-20b"}},
		sprawl.Sighting{Source: sprawl.Repository, Name: "password-bot", Location: "git.demo.example/it/password-bot", Framework: "openai-agents", Evidence: map[string]any{"files": []string{"pyproject.toml", "agent.py"}, "mcp_servers": []string{"active-directory"}}},
		sprawl.Sighting{Source: sprawl.Repository, Name: "contract-summary", Location: "git.demo.example/legal/contract-summary", Framework: "crewai", Evidence: map[string]any{"files": []string{"requirements.txt"}}},
	)
	return err
}

// quality is how well the invented models do. Real numbers would come from
// outcomes that agents report.
var quality = map[string]struct {
	state, note string
	success     map[string]float64
}{
	"alibaba/qwen3.6-27b": {catalog.Approved, "Runs on our own server.", map[string]float64{
		"code_review": .80, "code_debug": .72, "tool_action": .88, "web_research": .80, "data_analysis": .78, "documents": .93, "writing": .84,
	}},
	"openai/gpt-oss-20b": {catalog.Approved, "Cheap, for simple work.", map[string]float64{
		"code_review": .55, "code_debug": .38, "tool_action": .87, "web_research": .70, "data_analysis": .52, "documents": .86, "writing": .83,
	}},
	"alibaba/qwen4-35b-a3b": {catalog.Trial, "New release. Watch it for two weeks.", map[string]float64{
		"code_review": .86, "code_debug": .80, "tool_action": .92, "web_research": .85, "data_analysis": .84, "documents": .94, "writing": .87,
	}},
	"deepseek/deepseek-v4-pro-0813": {catalog.Approved, "", map[string]float64{
		"code_review": .91, "code_debug": .88, "tool_action": .92, "web_research": .90, "data_analysis": .89, "documents": .94, "writing": .90,
	}},
	"zhipuai/glm-5.3-flash": {catalog.Approved, "", map[string]float64{
		"code_review": .83, "code_debug": .78, "tool_action": .91, "web_research": .87, "data_analysis": .82, "documents": .92, "writing": .93,
	}},
	"alibaba/qwen3-coder-30b-a3b-instruct": {catalog.Deprecated, "Replaced by Qwen3.6 27B.", nil},
}

// idOf returns the ID in the catalogue of a model that a server offers.
func idOf(served string) string {
	_, name, _ := strings.Cut(strings.ToLower(served), "/")
	for id := range quality {
		if strings.HasSuffix(id, "/"+name) {
			return id
		}
	}
	return ""
}

// today returns the start of the current day in UTC.
func today() time.Time { return time.Now().UTC().Truncate(24 * time.Hour) }

func slugOf(name string) string { return strings.ToLower(strings.ReplaceAll(name, " ", "-")) }
