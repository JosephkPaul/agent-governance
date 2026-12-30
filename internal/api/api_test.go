package api

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/approval"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/control/controltest"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/metrics"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

const password = "a long enough password"

// platform is the API with one account for every role.
type platform struct {
	*controltest.Kit
	url string
}

// person is somebody who uses the API, with a token or a browser.
type person struct {
	*platform
	token string
	jar   http.CookieJar
}

func newPlatform(t *testing.T, db *store.DB) *platform {
	t.Helper()
	k := controltest.New(t, db)
	cfg := config.Default()
	signer, err := audit.NewSigner(k.Keys.AuditKey())
	k.Check(err)
	h := New(Services{
		Config: cfg, Version: "test", DB: db, Keys: k.Keys, Registry: k.Registry, Catalog: k.Catalog, Backends: k.Backends,
		Servers: k.Servers, People: k.People, Rules: k.Rules, Gate: access.New(k.Rules, k.Keys, k.Tokens, cfg.Limits, k.Audit, k.Logger),
		Arms: router.NewArms(db), Signer: signer, Metrics: metrics.New(), Log: k.Logger,
		Dashboard:   fstest.MapFS{"index.html": {Data: []byte("the dashboard")}, "assets/app-1.js": {Data: []byte("code")}},
		CheckSprawl: func(context.Context) error { return nil },
		SyncModels:  func(context.Context) error { return nil },
	}).Handler()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return &platform{Kit: k, url: s.URL}
}

// as returns a person with a role who uses an API token.
func (p *platform) as(role identity.Role) *person {
	p.Helper()
	u, err := p.People.Create(p.Context(), "test", string(role)+"@example.org", "A Person", password, role)
	p.Check(err)
	_, token, err := p.People.IssueToken(p.Context(), u, "test", 1e12)
	p.Check(err)
	return &person{platform: p, token: token}
}

func (p *person) send(method, path string, in any, header ...string) *http.Response {
	p.Helper()
	body, err := json.Marshal(in)
	p.Check(err)
	r, err := http.NewRequestWithContext(p.Context(), method, p.url+path, bytes.NewReader(body))
	p.Check(err)
	if p.token != "" {
		r.Header.Set("Authorization", "Bearer "+p.token)
	}
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	res, err := (&http.Client{Jar: p.jar}).Do(r)
	p.Check(err)
	p.Cleanup(func() { _ = res.Body.Close() })
	return res
}

// do sends a request, checks the status, and decodes the answer.
func (p *person) do(status int, method, path string, in, out any) string {
	p.Helper()
	res := p.send(method, "/api/v1"+path, in)
	raw, err := io.ReadAll(res.Body)
	p.Check(err)
	if res.StatusCode != status {
		p.Fatalf("%s %s: status %d, want %d: %s", method, path, res.StatusCode, status, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			p.Fatalf("%s %s: %v in %s", method, path, err, raw)
		}
	}
	return string(raw)
}

type fields = map[string]any

var spec = fields{
	"name": "Invoice reader", "purpose": "Reads invoices and files them.", "sponsor": "boss@example.org",
	"owner": "dev@example.org", "team": "finance", "environment": "production", "risk_tier": "medium", "tools": []string{},
}

func TestFirstAccountNeedsTheSetupCode(t *testing.T) {
	p := newPlatform(t, storetest.Open(t))
	jar, err := cookiejar.New(nil)
	p.Check(err)
	browser := &person{platform: p, jar: jar}
	var status struct {
		NeedsSetup bool `json:"needs_setup"`
	}
	browser.do(200, "GET", "/status", nil, &status)
	if !status.NeedsSetup {
		t.Fatal("a new platform must ask for the first account")
	}
	first := fields{"token": "guess", "email": "a@example.org", "name": "A", "password": password}
	browser.do(403, "POST", "/setup", first, nil)
	first["token"] = SetupToken(p.Keys)
	browser.do(200, "POST", "/setup", first, nil)
	var me identity.User
	if browser.do(200, "GET", "/me", nil, &me); me.Role != identity.Admin {
		t.Fatalf("the first account must be an administrator, got %+v", me)
	}
	first["email"] = "b@example.org"
	browser.do(403, "POST", "/setup", first, nil)

	// The cookie is not enough for a request that another web page causes.
	if res := browser.send("POST", "/api/v1/halt", fields{"halted": true, "reason": "x"}, "Sec-Fetch-Site", "cross-site"); res.StatusCode != 403 {
		t.Fatalf("a request from another site was answered with %d", res.StatusCode)
	}
	browser.do(204, "POST", "/logout", nil, nil)
	browser.do(401, "GET", "/me", nil, nil)
}

func TestSignInIsLimited(t *testing.T) {
	p := newPlatform(t, storetest.Open(t))
	viewer := p.as(identity.Viewer)
	stranger := &person{platform: p}
	for range attemptsPerPair - 1 {
		stranger.do(401, "POST", "/login", fields{"email": "viewer@example.org", "password": "wrong"}, nil)
	}
	// Whoever holds a session cannot use it to guess the password either.
	change := fields{"current": "wrong", "new": "another long password"}
	viewer.do(400, "POST", "/me/password", change, nil)
	viewer.do(429, "POST", "/me/password", change, nil)
	stranger.do(429, "POST", "/login", fields{"email": "viewer@example.org", "password": password}, nil)
	if n := len(p.Events("person.login_failed")); n != attemptsPerPair {
		t.Fatalf("%d failed attempts in the audit log, want %d", n, attemptsPerPair)
	}
}

func TestStrangersCannotLockSomebodyOut(t *testing.T) {
	a := attempts{failed: make(map[string][]time.Time)}
	for range attemptsPerPair {
		a.fail("ana", "192.0.2.1")
	}
	if a.allowed("ana", "192.0.2.1") || !a.allowed("ana", "192.0.2.2") || !a.allowed("ben", "192.0.2.1") {
		t.Error("ten failures must block one account from one place, and nothing else")
	}
	for i := range attemptsPerPerson {
		a.fail("cem", strconv.Itoa(i))
	}
	if a.allowed("cem", "192.0.2.3") {
		t.Error("many places together must not be able to guess without end")
	}
}

func TestAddressBehindProxies(t *testing.T) {
	var a API
	a.Config.Admin.Proxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}
	for _, c := range []struct{ peer, forwarded, want string }{
		{"192.0.2.1:5", "", "192.0.2.1"},
		{"192.0.2.1:5", "198.51.100.7", "192.0.2.1"}, // not a proxy of ours, so its claim means nothing
		{"10.0.0.2:5", "", "10.0.0.2"},
		{"10.0.0.2:5", "198.51.100.7", "198.51.100.7"},
		{"10.0.0.2:5", "203.0.113.9, 198.51.100.7, 10.0.0.3", "198.51.100.7"}, // the first address is what the client claims
		{"10.0.0.2:5", "nonsense, 10.0.0.3", "10.0.0.3"},
		{"[::ffff:10.0.0.2]:5", "2001:db8::1", "2001:db8::1"},
	} {
		r := httptest.NewRequest("POST", "/login", http.NoBody)
		r.RemoteAddr = c.peer
		r.Header.Set("X-Forwarded-For", c.forwarded)
		if got := a.addressOf(r).String(); got != c.want {
			t.Errorf("%s with %q: got %s, want %s", c.peer, c.forwarded, got, c.want)
		}
	}
	if one, other := placeOf(netip.MustParseAddr("2001:db8::1")), placeOf(netip.MustParseAddr("2001:db8::ffff:2")); one != other || one != "2001:db8::/64" {
		t.Errorf("one network counts as %s and %s", one, other)
	}
}

func TestRoles(t *testing.T) {
	p := newPlatform(t, storetest.Open(t))
	nobody := &person{platform: p}
	people := []*person{nobody, p.as(identity.Viewer), p.as(identity.Operator), p.as(identity.Approver), p.as(identity.Admin)}
	// The first person in the list who gets past the role check.
	for _, c := range []struct {
		method, path string
		from         int
	}{
		{"GET", "/overview", 1}, {"GET", "/agents", 1}, {"GET", "/sessions", 1}, {"GET", "/audit", 1}, {"GET", "/settings", 1},
		{"GET", "/models", 1}, {"GET", "/backends", 1}, {"GET", "/servers", 1}, {"GET", "/routing", 1}, {"GET", "/audit/export", 1},
		{"GET", "/approvals", 1}, {"GET", "/policies", 1}, {"GET", "/budgets", 1}, {"GET", "/findings", 1}, {"GET", "/discoveries", 1},
		{"POST", "/agents", 2}, {"PUT", "/agents/x", 2}, {"POST", "/agents/x/contain", 2}, {"POST", "/agents/x/keys", 2}, {"DELETE", "/agents/x/keys/y", 2},
		{"POST", "/halt", 2}, {"POST", "/discoveries", 2}, {"POST", "/discoveries/x/resolve", 2}, {"POST", "/sessions/x/outcome", 2},
		{"POST", "/agents/x/approve", 3}, {"POST", "/agents/x/reject", 3}, {"POST", "/agents/x/confirm", 3}, {"POST", "/approvals/x", 3},
		{"POST", "/tools/x/decide", 3}, {"POST", "/models/decide", 3}, {"POST", "/findings/x/dismiss", 3},
		{"POST", "/policies", 4}, {"POST", "/budgets", 4}, {"DELETE", "/budgets/x", 4}, {"POST", "/backends", 4}, {"DELETE", "/backends/x", 4},
		{"POST", "/servers", 4}, {"DELETE", "/servers/x", 4}, {"POST", "/models/custom", 4}, {"GET", "/people", 4}, {"POST", "/people", 4}, {"PUT", "/people/x", 4},
	} {
		for i, person := range people {
			res := person.send(c.method, "/api/v1"+c.path, fields{})
			refused := res.StatusCode == 401 || res.StatusCode == 403
			if refused != (i < c.from) {
				t.Errorf("%s %s by person %d: status %d", c.method, c.path, i, res.StatusCode)
			}
			if res.StatusCode >= 500 {
				t.Errorf("%s %s by person %d: status %d", c.method, c.path, i, res.StatusCode)
			}
		}
	}
	if res := nobody.send("GET", "/metrics", nil); res.StatusCode != 401 {
		t.Errorf("metrics without an account: status %d", res.StatusCode)
	}
	if res := people[1].send("GET", "/metrics", nil); res.StatusCode != 200 {
		t.Errorf("metrics for a viewer: status %d", res.StatusCode)
	}
}

func TestLifeOfAnAgent(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		p := newPlatform(t, db)
		operator, approver, admin := p.as(identity.Operator), p.as(identity.Approver), p.as(identity.Admin)

		operator.do(400, "POST", "/agents", fields{"name": "X", "purpos": "misspelt"}, nil)
		var agent registry.Agent
		operator.do(200, "POST", "/agents", spec, &agent)
		if operator.do(403, "POST", "/agents/"+agent.ID+"/approve", fields{"note": ""}, nil); agent.Approval != registry.Pending {
			t.Fatalf("a new agent is %s", agent.Approval)
		}
		var alike []struct {
			Score float64 `json:"score"`
		}
		if operator.do(200, "POST", "/agents/similar", fields{"name": "Invoice reader 2", "purpose": "Reads invoices, files them"}, &alike); len(alike) != 1 {
			t.Fatalf("found %d similar agents, want 1", len(alike))
		}
		approver.do(200, "POST", "/agents/"+agent.ID+"/approve", fields{"note": "fine"}, &agent)
		var issued struct {
			Secret string `json:"secret"`
		}
		operator.do(200, "POST", "/agents/"+agent.ID+"/keys", fields{"label": "server"}, &issued)
		if !strings.HasPrefix(issued.Secret, "agk_") {
			t.Fatalf("unexpected key %q", issued.Secret)
		}

		// Anybody who operates agents can stop one. Lifting the stop takes an
		// administrator.
		stop, lift := fields{"state": "suspended", "reason": "strange calls"}, fields{"state": "active", "reason": "explained"}
		operator.do(400, "POST", "/agents/"+agent.ID+"/contain", fields{"state": "suspended", "reason": " "}, nil)
		operator.do(200, "POST", "/agents/"+agent.ID+"/contain", stop, nil)
		if p.Rules.Now().Blocked(agent.ID) == "" {
			t.Fatal("the stop must be in force when the request returns")
		}
		operator.do(403, "POST", "/agents/"+agent.ID+"/contain", lift, nil)
		admin.do(200, "POST", "/agents/"+agent.ID+"/contain", lift, nil)

		operator.do(204, "POST", "/halt", fields{"halted": true, "reason": "incident"}, nil)
		operator.do(403, "POST", "/halt", fields{"halted": false, "reason": "over"}, nil)
		admin.do(204, "POST", "/halt", fields{"halted": false, "reason": "over"}, nil)

		var page agentPage
		if operator.do(200, "GET", "/agents/"+agent.Slug, nil, &page); len(page.Keys) != 1 || len(page.Revisions) != 1 || page.Spec.V.Team != "finance" {
			t.Fatalf("incomplete page: %+v", page)
		}
		operator.do(204, "DELETE", "/agents/"+agent.ID+"/keys/"+page.Keys[0].ID, nil, nil)
		operator.do(404, "GET", "/agents/unknown", nil, nil)

		// Every step is in the audit log, which verifies and can be exported.
		var log []auditRow
		if operator.do(200, "GET", "/audit?agent="+agent.ID, nil, &log); len(log) < 6 || log[0].Agent != "Invoice reader" || !log[0].Record.IsValid() {
			t.Fatalf("%d events about the agent", len(log))
		}
		var check struct {
			OK     bool         `json:"ok"`
			Report audit.Report `json:"report"`
		}
		if operator.do(200, "POST", "/audit/verify", nil, &check); !check.OK || check.Report.Events < 10 {
			t.Fatalf("the log does not verify: %+v", check)
		}
		if lines := strings.Count(operator.do(200, "GET", "/audit/export", nil, nil), "\n"); int64(lines) != check.Report.Events {
			t.Fatalf("exported %d of %d events", lines, check.Report.Events)
		}
	})
}

func TestModelsAndServers(t *testing.T) {
	p := newPlatform(t, storetest.Open(t))
	models := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(401)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":[{"id":"qwen3-8b"}]}`)
	}))
	defer models.Close()
	p.Check(p.Catalog.PutCustom(p.Context(), "test", catalog.Card{ID: "alibaba/qwen3-8b", Name: "Qwen3 8B", Kind: catalog.Chat, License: "apache-2.0", Context: 40000}))
	admin := p.as(identity.Admin)
	var b backend.Backend
	in := fields{"name": "gpu", "kind": "openai", "base_url": models.URL, "api_key": "secret", "self_hosted": true, "enabled": true}
	if raw := admin.do(200, "POST", "/backends", in, &b); strings.Contains(raw, "secret") {
		t.Fatalf("the answer contains the key: %s", raw)
	}
	var list []backendRow
	if admin.do(200, "GET", "/backends", nil, &list); len(list) != 1 || !list[0].HasKey || !list[0].Healthy || len(list[0].Deployments) != 1 {
		t.Fatalf("unexpected servers: %+v", list)
	}
	admin.do(204, "POST", "/models/decide", fields{"id": "alibaba/qwen3-8b", "state": "approved", "note": "tested"}, nil)
	admin.do(400, "POST", "/models/decide", fields{"id": "alibaba/qwen3-8b", "state": "nonsense", "note": ""}, nil)
	admin.do(404, "POST", "/models/decide", fields{"id": "alibaba/unknown", "state": "approved", "note": ""}, nil)
	var known struct {
		Models []modelRow `json:"models"`
	}
	admin.do(200, "GET", "/models", nil, &known)
	if m := known.Models[0]; m.Lifecycle != catalog.Approved || m.Class != catalog.OpenSource || len(m.Servers) != 1 || m.Lab != "alibaba" {
		t.Fatalf("unexpected model: %+v", m)
	}
	admin.do(204, "DELETE", "/backends/"+b.ID, nil, nil)
	admin.do(400, "POST", "/servers", fields{"name": "Bad Name", "url": "https://tools.example", "enabled": true}, nil)
}

func TestPolicies(t *testing.T) {
	p := newPlatform(t, storetest.Open(t))
	models := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":[{"id":"qwen3-8b"}]}`)
	}))
	defer models.Close()
	const model = "alibaba/qwen3-8b"
	p.Check(p.Catalog.PutCustom(p.Context(), "test", catalog.Card{ID: model, Name: "Qwen3 8B", Kind: catalog.Chat, License: "apache-2.0", Context: 40000}))
	yes := true
	_, err := p.Backends.Save(p.Context(), "test", "", backend.Input{Name: "gpu", Kind: backend.OpenAI, BaseURL: models.URL, SelfHosted: &yes, Enabled: true})
	p.Check(err)
	_, err = p.Backends.Refresh(p.Context())
	p.Check(err)
	p.Check(p.Catalog.Decide(p.Context(), "test", model, catalog.Approved, ""))
	agent, _ := p.Agent("reader")
	admin := p.as(identity.Admin)

	var report draftReport
	if admin.do(200, "POST", "/policies/check", fields{"source": "permit(principal, action"}, &report); len(report.Errors) == 0 {
		t.Fatal("a broken policy must be reported")
	}
	stricter := policy.Default + "\n@id(\"nothing\")\n@reason(\"no models today\")\nforbid(principal, action == Gov::Action::\"use_model\", resource);\n"
	report = draftReport{}
	if admin.do(200, "POST", "/policies/check", fields{"source": stricter}, &report); len(report.Errors) > 0 || len(report.Changes) != 1 || report.Changes[0].After != audit.Deny {
		t.Fatalf("unexpected impact: %+v", report)
	}
	var d policy.Decision
	ask := fields{"agent_id": agent.ID, "model": model}
	if admin.do(200, "POST", "/policies/simulate", ask, &d); d.Outcome != audit.Allow {
		t.Fatalf("the policy in force says %+v", d)
	}
	ask["source"] = stricter
	if admin.do(200, "POST", "/policies/simulate", ask, &d); d.Outcome != audit.Deny || d.Reason != "no models today" {
		t.Fatalf("the draft says %+v", d)
	}
	admin.do(200, "POST", "/policies", fields{"source": stricter, "note": "test"}, nil)
	delete(ask, "source")
	if admin.do(200, "POST", "/policies/simulate", ask, &d); d.Outcome != audit.Deny {
		t.Fatalf("the new policy is not in force: %+v", d)
	}
	admin.do(400, "POST", "/policies", fields{"source": "nonsense", "note": ""}, nil)
}

func TestApprovalsAndBudgets(t *testing.T) {
	p := newPlatform(t, storetest.Open(t))
	agent, _ := p.Agent("reader")
	approver, admin := p.as(identity.Approver), p.as(identity.Admin)
	q, err := approval.Obtain(p.Context(), p.DB, approval.Request{Kind: approval.ToolCall, AgentID: agent.ID, Subject: "mail__send", Digest: "d", Reason: "writes", Detail: store.JSON[map[string]any]{V: fields{"arguments": fields{"to": "x"}}}})
	p.Check(err)
	var open []approvalRow
	if approver.do(200, "GET", "/approvals?status=pending", nil, &open); len(open) != 1 || open[0].Agent != "reader" {
		t.Fatalf("unexpected list: %+v", open)
	}
	approver.do(200, "POST", "/approvals/"+q.ID, fields{"approve": true, "note": "go"}, nil)
	approver.do(409, "POST", "/approvals/"+q.ID, fields{"approve": false, "note": ""}, nil)

	admin.do(400, "POST", "/budgets", fields{"scope": "agent", "scope_id": agent.ID, "period": "day"}, nil)
	admin.do(200, "POST", "/budgets", fields{"scope": "agent", "scope_id": agent.ID, "period": "day", "limit_usd": 5}, nil)
	var budgets []budgetRow
	if approver.do(200, "GET", "/budgets", nil, &budgets); len(budgets) != 1 || budgets[0].Name != "reader" || budgets[0].ResetsAt.IsZero() {
		t.Fatalf("unexpected budgets: %+v", budgets)
	}
	admin.do(204, "DELETE", "/budgets/"+budgets[0].ID, nil, nil)
}

func TestSessionsAndOverview(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		p := newPlatform(t, db)
		agent, _ := p.Agent("reader")
		s := session.New(agent.ID, "x")
		s.Task, s.ModelID = "question", "alibaba/qwen3-8b"
		p.Check(db.Tx(p.Context(), func(tx *store.Tx) error {
			return session.Record(p.Context(), tx, s, session.Delta{Steps: 1, CostUSD: 0.5}, trace.Span{
				TraceID: trace.IDOfSession(s.ID), SpanID: trace.NewSpanID(), SessionID: s.ID, AgentID: agent.ID, Source: trace.Gateway, Kind: trace.Model, Name: "chat", Status: trace.OK, StartedAt: store.Now(),
			})
		}))
		operator := p.as(identity.Operator)
		var list []sessionRow
		if operator.do(200, "GET", "/sessions?agent="+agent.ID, nil, &list); len(list) != 1 || list[0].Agent != "reader" {
			t.Fatalf("unexpected sessions: %+v", list)
		}
		operator.do(204, "POST", "/sessions/"+s.ID+"/outcome", fields{"value": 1, "note": "good"}, nil)
		operator.do(400, "POST", "/sessions/"+s.ID+"/outcome", fields{"value": 3, "note": ""}, nil)
		var page sessionPage
		if operator.do(200, "GET", "/sessions/"+s.ID, nil, &page); len(page.Spans) != 1 || len(page.Outcomes) != 1 || page.OutcomeTier != "human" {
			t.Fatalf("incomplete session: %+v", page)
		}
		var o overview
		if operator.do(200, "GET", "/overview", nil, &o); o.Coverage.Governed != 1 || o.Usage.Total.CostUSD != 0.5 || len(o.Usage.Daily) != 30 {
			t.Fatalf("unexpected overview: %+v", o)
		}
		operator.do(200, "GET", "/routing", nil, nil)
	})
}

func TestDashboard(t *testing.T) {
	p := newPlatform(t, storetest.Open(t))
	visitor := &person{platform: p}
	for path, want := range map[string]string{"/": "the dashboard", "/approvals/apr_1": "the dashboard", "/assets/app-1.js": "code"} {
		res := visitor.send("GET", path, nil)
		if body, _ := io.ReadAll(res.Body); res.StatusCode != 200 || string(body) != want {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
		if !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'self'") {
			t.Errorf("%s has no content security policy", path)
		}
	}
	if res := visitor.send("GET", "/api/v1/nonsense", nil); res.StatusCode != 404 || !strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		t.Errorf("an unknown endpoint gives %d", res.StatusCode)
	}
}
