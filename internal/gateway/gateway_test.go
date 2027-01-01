package gateway

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/approval"
	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/budget"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/continuity"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/control/controltest"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/learn"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/metrics"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
	"github.com/JosephkPaul/agent-governance/internal/tokens"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

// models is a model server whose behaviour a test can change.
type models struct {
	*httptest.Server
	mu       sync.Mutex
	requests []llm.Request
	raw      []string
	headers  []http.Header
	answer   func(r llm.Request) (status int, body string) // of a complete answer
}

func (m *models) last() *llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &m.requests[len(m.requests)-1]
}

func (m *models) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

func (m *models) respond(fn func(r llm.Request) (int, string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.answer = fn
}

func say(text string) func(llm.Request) (int, string) {
	return func(r llm.Request) (int, string) {
		return 200, fmt.Sprintf(`{"id":"x","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":40}}}`, r.Model, text)
	}
}

// newModels starts a server with the named models. A name can be followed by the
// size of the context window, as in "lab/small@4000".
func newModels(t *testing.T, names ...string) *models {
	m := &models{answer: say("done")}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		var data []string
		for _, n := range names {
			name, window, _ := strings.Cut(n, "@")
			data = append(data, fmt.Sprintf(`{"id":%q,"max_model_len":%s}`, name, cmp.Or(window, "32000")))
		}
		_, _ = fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(data, ","))
	})
	mux.HandleFunc("POST /v1/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req, err := llm.ParseRequest(body)
		if err != nil && strings.HasSuffix(r.URL.Path, "completions") {
			t.Errorf("the gateway sent an invalid request: %v", err)
		}
		m.mu.Lock()
		m.requests, m.raw, m.headers = append(m.requests, req), append(m.raw, string(body)), append(m.headers, r.Header)
		answer := m.answer
		m.mu.Unlock()
		status, out := answer(req)
		if strings.HasPrefix(out, "data: ") || strings.HasPrefix(out, "event: ") {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, part := range strings.SplitAfter(out, "\n\n") {
				_, _ = io.WriteString(w, part)
				w.(http.Flusher).Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, out)
	})
	m.Server = httptest.NewServer(mux)
	t.Cleanup(m.Close)
	return m
}

// platform is a complete gateway for tests.
type platform struct {
	*controltest.Kit
	arms  *router.Arms
	url   string
	key   string
	agent registry.Agent
}

func newPlatform(t *testing.T, db *store.DB, change func(*config.Config), servers ...*models) *platform {
	t.Helper()
	cfg := config.Default()
	if change != nil {
		change(&cfg)
	}
	k := controltest.New(t, db)
	for _, c := range cards {
		k.Check(k.Catalog.PutCustom(t.Context(), "test", c))
	}
	yes := true
	for i, s := range servers {
		key := fmt.Sprintf("key-%d", i)
		_, err := k.Backends.Save(t.Context(), "test", "", backend.Input{Name: fmt.Sprintf("server-%d", i), Kind: backend.OpenAI, BaseURL: s.URL, APIKey: &key, SelfHosted: &yes, Enabled: true})
		k.Check(err)
	}
	_, err := k.Backends.Refresh(t.Context())
	k.Check(err)
	for _, c := range cards {
		k.Check(k.Catalog.Decide(t.Context(), "test", c.ID, catalog.Approved, ""))
	}
	p := &platform{Kit: k, arms: router.NewArms(db)}
	p.agent, p.key = k.Agent("tester")
	g := New(Services{
		Config: cfg, DB: db, Keys: k.Keys, Rules: k.Rules, Gate: access.New(k.Rules, k.Keys, k.Tokens, cfg.Limits, k.Audit, k.Logger), Audit: k.Audit, Pool: backend.NewPool(),
		Arms: p.arms, Estimator: tokens.NewEstimator(), Tokens: k.Tokens, People: k.People, Metrics: metrics.New(), Log: k.Logger,
	})
	mux := http.NewServeMux()
	g.Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	p.url = server.URL
	return p
}

var cards = []catalog.Card{
	{ID: "lab/small", Name: "Small", Kind: catalog.Chat, License: "Apache-2.0", Released: "2026-06-01", Context: 32000, Tools: true, Inputs: []string{"text"},
		Price: catalog.Price{In: 0.1, Cached: 0.02, Out: 0.4}, Benchmarks: []catalog.Benchmark{{Name: "SWE-Bench Pro", Score: 30}}},
	{ID: "lab/large", Name: "Large", Kind: catalog.Chat, License: "MIT", Released: "2026-10-01", Context: 32000, Tools: true, Inputs: []string{"text", "image"},
		Price: catalog.Price{In: 1, Cached: 0.2, Out: 4}, Benchmarks: []catalog.Benchmark{{Name: "SWE-Bench Pro", Score: 70}}},
	{ID: "lab/middle", Name: "Middle", Kind: catalog.Chat, License: "MIT", Released: "2026-08-01", Context: 32000, Tools: true, Inputs: []string{"text"},
		Price: catalog.Price{In: 0.3, Cached: 0.06, Out: 1.2}, Benchmarks: []catalog.Benchmark{{Name: "SWE-Bench Pro", Score: 50}}},
	{ID: "lab/closed", Name: "Closed", Kind: catalog.Chat, License: "some-lab-community", Released: "2026-10-01", Context: 32000, Tools: true, Price: catalog.Price{In: 1, Cached: 1, Out: 1}},
	{ID: "lab/embed", Name: "Embed", Kind: catalog.Embedding, License: "MIT", Context: 8000},
}

// post sends a request and returns the response with its body.
func (p *platform) post(path, body string, headers ...string) (*http.Response, string) {
	p.Helper()
	r, err := http.NewRequestWithContext(p.Context(), http.MethodPost, p.url+path, strings.NewReader(body))
	p.Check(err)
	r.Header.Set("Authorization", "Bearer "+p.key)
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(r)
	p.Check(err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	p.Check(err)
	return resp, string(out)
}

func (p *platform) chat(status int, body string, headers ...string) (*http.Response, string) {
	p.Helper()
	resp, out := p.post("/v1/chat/completions", body, headers...)
	if resp.StatusCode != status {
		p.Fatalf("got %d, want %d: %s", resp.StatusCode, status, out)
	}
	return resp, out
}

func (p *platform) session(resp *http.Response) session.Session {
	p.Helper()
	s, err := session.Get(p.Context(), p.DB, resp.Header.Get("X-Agentgov-Session"))
	p.Check(err)
	return s
}

func TestChat(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		m := newModels(t, "lab/small", "lab/large", "lab/closed")
		p := newPlatform(t, db, nil, m)
		resp, body := p.chat(200, `{"model":"auto","messages":[{"role":"user","content":"What is a tide?"}],"seed":7}`)
		if !strings.Contains(body, `"content":"done"`) || resp.Header.Get("X-Agentgov-Model") == "" {
			t.Errorf("got %s", body)
		}
		if m.last().Extra == nil || !strings.Contains(string(m.last().Extra), `"seed":7`) {
			t.Error("unknown fields must be passed on")
		}
		s := p.session(resp)
		if s.Steps != 1 || s.TokensIn != 100 || s.TokensCached != 40 || s.CostUSD <= 0 || s.Task != router.Question {
			t.Errorf("got %+v", s)
		}
		if n := len(p.Events("model.call")); n != 1 {
			t.Errorf("got %d audit events", n)
		}
		decisions, err := session.Decisions(t.Context(), db, s.ID, 10)
		if err != nil || len(decisions) != 1 || decisions[0].ModelID != s.ModelID {
			t.Errorf("got %+v, %v", decisions, err)
		}

		// The second request continues the session, without any ID.
		resp, _ = p.chat(200, `{"model":"auto","messages":[{"role":"user","content":"What is a tide?"},{"role":"assistant","content":"done"},{"role":"user","content":"Why?"}]}`)
		if again := p.session(resp); again.ID != s.ID || again.Steps != 2 {
			t.Errorf("got session %s with %d steps, want %s with 2", again.ID, again.Steps, s.ID)
		}

		_, body = p.chat(403, `{"model":"lab/closed","messages":[{"role":"user","content":"Hi"}]}`)
		if !strings.Contains(body, codeDenied) || !strings.Contains(body, "licence") {
			t.Errorf("got %s", body)
		}
		if n := len(p.Events("model.refuse")); n != 1 {
			t.Errorf("got %d refusals in the audit log", n)
		}
		p.chat(404, `{"model":"no-such-model","messages":[{"role":"user","content":"Hi"}]}`)
		p.chat(400, `{"model":"auto:nonsense","messages":[{"role":"user","content":"Hi"}]}`)
		p.chat(400, `not json`)
	})
}

// Agents cut texts in the middle of an emoji, and clients send names in other
// encodings. Neither may stop the work, or the pages that show it.
func TestOddCharacters(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		m := newModels(t, "lab/small")
		p := newPlatform(t, db, nil, m)
		ask := `{"model":"auto","messages":[{"role":"user","content":[{"type":"text","text":"half \ud83d and zero \u0000"}]},
			{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read\u0000file","arguments":"{\"path\":\"\ud83d\"}"}}]},
			{"role":"tool","tool_call_id":"c1","content":"cut \ud83d"}]}`
		resp, _ := p.chat(200, ask, "X-Agentgov-Session", "caf\xe9 7")
		if text := m.last().Messages[2].Content; text.Text() != "cut \uFFFD" {
			t.Errorf("the model got %q", text.Text())
		}
		first := p.session(resp)
		resp, _ = p.chat(200, ask, "X-Agentgov-Session", "caf\xe9 7")
		if again := p.session(resp); again.ID != first.ID || again.ExternalID != "caf\uFFFD 7" {
			t.Errorf("got %+v, want the session %s", again, first.ID)
		}
		spans, err := trace.OfSession(t.Context(), db, first.ID)
		if _, broken := json.Marshal(spans); err != nil || broken != nil || len(spans) < 3 {
			t.Errorf("got %d spans, %v, %v", len(spans), err, broken)
		}
	})
}

func TestStreamAndRedaction(t *testing.T) {
	m := newModels(t, "lab/small")
	p := newPlatform(t, storetest.Open(t), nil, m)
	secret := "ghp_" + strings.Repeat("aB3dE5gH", 5)
	m.respond(func(r llm.Request) (int, string) {
		seen := r.Messages[0].Content.Text()
		if strings.Contains(seen, secret) {
			t.Error("the model has seen the secret")
		}
		_, holder, _ := strings.Cut(seen, "REDACTED_")
		holder, _, _ = strings.Cut("REDACTED_"+holder, " ")
		half := len(holder) / 2
		return 200, fmt.Sprintf("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"use %s\"},\"finish_reason\":null}]}\n\n", holder[:half]) +
			fmt.Sprintf("data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%s!\"},\"finish_reason\":null}]}\n\n", holder[half:]) +
			"data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: {\"id\":\"x\",\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n"
	})
	resp, body := p.chat(200, `{"model":"auto","stream":true,"messages":[{"role":"user","content":"Put `+secret+` into the file"}]}`)
	var a llm.Assembler
	events := llm.NewEventReader(strings.NewReader(body))
	done := false
	for {
		e, err := events.Next()
		if err != nil {
			break
		}
		if e.Done() {
			done = true
			break
		}
		usageOnly, err := a.Add(e.Data)
		p.Check(err)
		if usageOnly {
			t.Error("the client did not ask for usage")
		}
	}
	answer := a.Answer()
	if got := answer.Message.Content.Text(); got != "use "+secret+"!" || !done {
		t.Errorf("got %q, done %v", got, done)
	}
	if m.last().StreamOptions == nil || !m.last().StreamOptions.IncludeUsage {
		t.Error("the gateway needs the usage")
	}
	s := p.session(resp)
	if !s.Sensitive || s.TokensIn != 9 || s.TokensOut != 3 {
		t.Errorf("got %+v", s)
	}
}

func TestInterruptedStream(t *testing.T) {
	m := newModels(t, "lab/small")
	p := newPlatform(t, storetest.Open(t), nil, m)
	m.respond(func(llm.Request) (int, string) {
		return 200, "data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half\"},\"finish_reason\":null}]}\n\n"
	})
	resp, body := p.chat(200, `{"model":"auto","stream":true,"messages":[{"role":"user","content":"Hi"}]}`)
	if !strings.Contains(body, codeInterrupted) || strings.Contains(body, "[DONE]") {
		t.Errorf("a client must be able to tell a broken answer from a complete one, got %s", body)
	}
	if s := p.session(resp); s.Errors != 1 || s.TokensOut == 0 {
		t.Errorf("got %+v", s)
	}
}

func TestFailover(t *testing.T) {
	broken, healthy := newModels(t, "lab/small"), newModels(t, "lab/small")
	broken.respond(func(llm.Request) (int, string) { return 503, `{"error":"loading"}` })
	p := newPlatform(t, storetest.Open(t), nil, broken, healthy)
	for range 3 {
		p.chat(200, `{"model":"lab/small","messages":[{"role":"user","content":"Hi"}]}`)
	}
	if healthy.count() != 3 {
		t.Errorf("the healthy server answered %d requests", healthy.count())
	}
	healthy.respond(func(llm.Request) (int, string) { return 500, "" })
	resp, body := p.chat(503, `{"model":"lab/small","messages":[{"role":"user","content":"Hi"}]}`)
	if !strings.Contains(body, codeUnavailable) || resp.Header.Get("Retry-After") == "" {
		t.Errorf("got %s", body)
	}
	for _, m := range []*models{broken, healthy} {
		m.CloseClientConnections()
		m.Close()
	}
	if _, body = p.chat(503, `{"model":"lab/small","messages":[{"role":"user","content":"Hi"}]}`); !strings.Contains(body, "connection to the model server failed") || strings.Contains(body, "127.0.0.1") {
		t.Errorf("agents need not know the address of a server, got %s", body)
	}
}

func TestFailoverIsNamedOnTheFirstRequest(t *testing.T) {
	servers := []*models{newModels(t, "lab/small", "lab/large"), newModels(t, "lab/small", "lab/large")}
	p := newPlatform(t, storetest.Open(t), nil, servers...)
	for _, r := range []struct{ path, body, answer string }{
		{"/v1/chat/completions", `{"model":"auto","messages":[{"role":"user","content":"Hi"}]}`, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"Hello"}}]}`},
		{"/v1/messages", `{"model":"lab/small","max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`, `{"id":"msg_1","type":"message","usage":{"input_tokens":5,"output_tokens":1}}`},
	} {
		var calls atomic.Int32
		for _, s := range servers {
			s.respond(func(llm.Request) (int, string) {
				if calls.Add(1) == 1 {
					return 500, `{"error":{"message":"XML syntax error"}}`
				}
				return 200, r.answer
			})
		}
		resp, body := p.post(r.path, r.body)
		if got := resp.Header.Get("X-Agentgov-Decision"); resp.StatusCode != 200 || got != router.ReasonFailover {
			t.Errorf("%s: got %d %s with the reason %q", r.path, resp.StatusCode, body, got)
		}
	}
}

// A server that refuses the gateway's key, or that no longer has the model, is
// as good as one that is down. The key of a server is for that server only.
func TestFailoverWhenAServerRefusesTheGateway(t *testing.T) {
	for _, r := range []struct{ path, body, answer string }{
		{"/v1/chat/completions", `{"model":"lab/small","messages":[{"role":"user","content":"Hi"}]}`, `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"Hello"}}]}`},
		{"/v1/messages", `{"model":"lab/small","max_tokens":10,"messages":[{"role":"user","content":"Hi"}]}`, `{"id":"msg_1","type":"message","usage":{"input_tokens":5,"output_tokens":1}}`},
	} {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
			servers := []*models{newModels(t, "lab/small"), newModels(t, "lab/small")}
			p := newPlatform(t, storetest.Open(t), nil, servers...)
			var calls atomic.Int32
			for _, s := range servers {
				s.respond(func(llm.Request) (int, string) {
					if calls.Add(1) == 1 {
						return status, `{"error":{"message":"no"}}`
					}
					return 200, r.answer
				})
			}
			resp, body := p.post(r.path, r.body)
			if resp.StatusCode != 200 || resp.Header.Get("X-Agentgov-Decision") != router.ReasonFailover {
				t.Errorf("%s after %d: got %d %s", r.path, status, resp.StatusCode, body)
			}
			for i, s := range servers {
				key := fmt.Sprintf("key-%d", i)
				if len(s.headers) != 1 || s.headers[0].Get("Authorization") != "Bearer "+key || r.path == "/v1/messages" && s.headers[0].Get("X-Api-Key") != key {
					t.Errorf("%s: server %d got %v", r.path, i, s.headers)
				}
			}
		}
	}
}

func TestForgottenConversation(t *testing.T) {
	m := newModels(t, "lab/small")
	p := newPlatform(t, storetest.Open(t), nil, m)
	m.respond(func(llm.Request) (int, string) { return 200, `{"id":"resp_1","status":"completed","output":[]}` })
	p.post("/v1/responses", `{"model":"auto","input":"Hi"}`)
	m.respond(func(llm.Request) (int, string) { return 404, `{"error":{"message":"Response resp_1 not found"}}` })
	if resp, body := p.post("/v1/responses", `{"model":"auto","previous_response_id":"resp_1","input":"More"}`); resp.StatusCode != 404 || !strings.Contains(body, "resp_1") {
		t.Errorf("the agent must know that the server has forgotten the conversation, got %d %s", resp.StatusCode, body)
	}
}

// When the gateway cannot record what agents do, they may not do anything.
func TestFailingDatabaseStopsAgents(t *testing.T) {
	m := newModels(t, "lab/small")
	p := newPlatform(t, storetest.Open(t), nil, m)
	ctx, stop := context.WithCancel(t.Context())
	var watch sync.WaitGroup
	watch.Go(func() { p.Rules.Run(ctx) })
	defer watch.Wait()
	defer stop()
	const hello = `{"model":"auto","messages":[{"role":"user","content":"Hello"}]}`

	_, err := p.DB.Exec(ctx, `PRAGMA query_only = 1`)
	p.Check(err)
	p.chat(200, hello) // one failure is not yet a reason

	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	m.respond(func(llm.Request) (int, string) {
		close(started)
		<-release
		return 200, "{}"
	})
	ended := make(chan int, 1)
	go func() {
		resp, _ := p.post("/v1/chat/completions", `{"model":"auto","messages":[{"role":"user","content":"Hi"}]}`)
		ended <- resp.StatusCode
	}()
	<-started
	select {
	case status := <-ended:
		if status != http.StatusServiceUnavailable {
			t.Errorf("the running request ended with %d", status)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the running request goes on")
	}
	resp, body := p.chat(503, hello)
	if !strings.Contains(body, access.Lost) || resp.Header.Get("Retry-After") == "" || m.count() != 2 {
		t.Errorf("got %s", body)
	}
}

// conversation returns a request with n steps of an agent that fixes a bug.
func conversation(n int, output func(step int) string) string {
	messages := []string{
		`{"role":"system","content":"You are a coding agent."}`,
		`{"role":"user","content":"Fix the failing test in internal/parser/date.go. You must not change the public API."}`,
	}
	for i := range n {
		messages = append(messages,
			fmt.Sprintf(`{"role":"assistant","content":"Step %d","tool_calls":[{"id":"call_%d","type":"function","function":{"name":"bash","arguments":"{\"command\":\"go test ./internal/parser -run Case%d\"}"}}]}`, i, i, i),
			fmt.Sprintf(`{"role":"tool","tool_call_id":"call_%d","content":%q}`, i, output(i)))
	}
	return `{"model":"auto","tools":[{"type":"function","function":{"name":"bash","parameters":{"type":"object"}}}],"messages":[` + strings.Join(messages, ",") + `]}`
}

// varied returns an output in which every line is different, so that nothing
// can be left out as a repetition.
func varied(step int) string {
	var b strings.Builder
	for line := range 50 {
		fmt.Fprintf(&b, "%d.%d read value %d from the environment\n", step, line, step*7919+line*104729)
	}
	return b.String()
}

const bashCall = `{"id":"x","choices":[{"index":0,"message":{"role":"assistant","content":"Next","tool_calls":[{"id":"c","type":"function","function":{"name":"bash","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1000,"completion_tokens":20}}`

func TestStuckSessionMovesToStrongerModelAndBack(t *testing.T) {
	m := newModels(t, "lab/small", "lab/large")
	m.respond(func(llm.Request) (int, string) { return 200, bashCall })
	p := newPlatform(t, storetest.Open(t), func(c *config.Config) { c.Limits.RepeatedCalls = 0; c.Routing.CostWeight = 1 }, m)
	named := []string{"X-AgentGov-Session", "bug-42"}
	resp, _ := p.chat(200, conversation(0, nil), named...)
	if got := resp.Header.Get("X-Agentgov-Model"); got != "lab/small" {
		t.Fatalf("got %s, want the cheap model first", got)
	}
	fail := func(int) string {
		return "--- FAIL: TestDate (0.00s)\n    date_test.go:41: got 2026-02-30, want an error\nFAIL"
	}
	resp, _ = p.chat(200, conversation(4, fail), named...)
	if got, why := resp.Header.Get("X-Agentgov-Model"), resp.Header.Get("X-Agentgov-Decision"); got != "lab/large" || why != router.ReasonEscalation {
		t.Fatalf("got %s because of %q", got, why)
	}
	sent := m.last()
	var told strings.Builder
	for _, msg := range sent.Messages {
		told.WriteString(msg.Content.Text() + "\n")
	}
	text := told.String()
	for _, want := range []string{"You must not change the public API", "internal/parser/date.go", "date_test.go:41"} {
		if !strings.Contains(text, want) {
			t.Errorf("the stronger model was not told %q", want)
		}
	}
	s := p.session(resp)
	if s.Switches != 1 || s.State.V.Canary != canaryAnswers-1 {
		t.Errorf("got %d switches and canary %d", s.Switches, s.State.V.Canary)
	}
	outcomes, err := store.Select[learn.Outcome](t.Context(), p.DB, `SELECT `+store.Columns[learn.Outcome]()+` FROM outcomes`)
	if err != nil || len(outcomes) != 1 || outcomes[0].ModelID != "lab/small" || outcomes[0].Value != 0 {
		t.Errorf("the model that got stuck must be remembered, got %+v, %v", outcomes, err)
	}
	if s.State.V.Stuck != "lab/small" {
		t.Errorf("the session names %q as the model that got stuck", s.State.V.Stuck)
	}

	// The new model calls a tool that does not exist, so the next request
	// goes back.
	m.respond(func(llm.Request) (int, string) {
		return 200, strings.ReplaceAll(bashCall, `"name":"bash"`, `"name":"imaginary"`)
	})
	p.chat(200, conversation(5, fail), named...)
	m.respond(func(llm.Request) (int, string) { return 200, bashCall })
	resp, _ = p.chat(200, conversation(6, fail), named...)
	if got, why := resp.Header.Get("X-Agentgov-Model"), resp.Header.Get("X-Agentgov-Decision"); got != "lab/small" || why != router.ReasonRollback {
		t.Errorf("got %s because of %q", got, why)
	}
}

// When the server of the stronger model fails for a moment, another model
// answers. The work must neither go back to the model that was stuck nor stay
// with the second best.
func TestStrongerModelGetsTheWorkBack(t *testing.T) {
	m := newModels(t, "lab/small", "lab/middle", "lab/large")
	p := newPlatform(t, storetest.Open(t), func(c *config.Config) { c.Limits.RepeatedCalls, c.Routing.CostWeight = 0, 1 }, m)
	for steps, want := range []struct {
		down          bool
		model, reason string
	}{
		{false, "lab/small", router.ReasonBest},
		{false, "lab/small", ""},
		{false, "lab/small", ""},
		{true, "lab/small", ""}, // it has failed three times, and nobody can help yet
		{false, "lab/large", router.ReasonEscalation},
		{true, "lab/middle", router.ReasonFailover},
		{true, "lab/middle", ""},
		{false, "lab/large", router.ReasonReturn},
		{false, "lab/large", ""},
	} {
		m.respond(func(r llm.Request) (int, string) {
			if want.down && r.Model == "lab/large" {
				return 503, `{}`
			}
			return 200, bashCall
		})
		resp, _ := p.chat(200, conversation(steps, func(int) string {
			return "--- FAIL: TestDate (0.00s)\n    date_test.go:41: got 2026-02-30, want an error\nFAIL"
		}), "X-AgentGov-Session", "bug-43")
		if model, reason := resp.Header.Get("X-Agentgov-Model"), resp.Header.Get("X-Agentgov-Decision"); model != want.model || reason != want.reason {
			t.Errorf("after %d steps: got %s because of %q, want %s because of %q", steps, model, reason, want.model, want.reason)
		}
		if want.reason == router.ReasonFailover && len(m.last().Messages) > 10 {
			t.Error("the model that stands in sees the attempts that were hidden from the stronger one")
		}
	}
	outcomes, err := store.Select[learn.Outcome](t.Context(), p.DB, `SELECT `+store.Columns[learn.Outcome]()+` FROM outcomes`)
	if err != nil || len(outcomes) != 1 || outcomes[0].ModelID != "lab/small" {
		t.Errorf("only one model was stuck, got %+v, %v", outcomes, err)
	}
}

// A model that took over can get stuck too, for example because the best one was
// not available at that moment.
func TestSecondModelCanGetStuck(t *testing.T) {
	m := newModels(t, "lab/small", "lab/middle", "lab/large")
	m.respond(func(llm.Request) (int, string) { return 200, bashCall })
	p := newPlatform(t, storetest.Open(t), func(c *config.Config) { c.Limits.RepeatedCalls, c.Routing.CostWeight = 0, 1 }, m)
	p.Check(p.Catalog.Decide(t.Context(), "test", "lab/large", catalog.Blocked, "not yet"))
	p.Refresh()
	for _, want := range []struct {
		steps         int
		model, reason string
	}{
		{0, "lab/small", router.ReasonBest}, {4, "lab/middle", router.ReasonEscalation},
		{5, "lab/middle", ""}, {6, "lab/middle", ""}, {7, "lab/large", router.ReasonEscalation},
		{8, "lab/large", ""}, {11, "lab/large", ""},
	} {
		resp, _ := p.chat(200, conversation(want.steps, func(int) string {
			return "--- FAIL: TestDate (0.00s)\n    date_test.go:41: got 2026-02-30, want an error\nFAIL"
		}), "X-AgentGov-Session", "bug-44")
		if model, reason := resp.Header.Get("X-Agentgov-Model"), resp.Header.Get("X-Agentgov-Decision"); model != want.model || reason != want.reason {
			t.Errorf("after %d steps: got %s because of %q, want %s because of %q", want.steps, model, reason, want.model, want.reason)
		}
		if want.steps == 4 {
			p.Check(p.Catalog.Decide(t.Context(), "test", "lab/large", catalog.Approved, ""))
			p.Refresh()
		}
	}
	outcomes, err := store.Select[learn.Outcome](t.Context(), p.DB, `SELECT `+store.Columns[learn.Outcome]()+` FROM outcomes`)
	if err != nil || len(outcomes) != 1 || outcomes[0].ModelID != "lab/small" {
		t.Errorf("only the first model counts as stuck, got %+v, %v", outcomes, err)
	}
}

func TestLongSessionKeepsItsContext(t *testing.T) {
	m := newModels(t, "lab/small")
	m.respond(func(llm.Request) (int, string) { return 200, bashCall })
	p := newPlatform(t, storetest.Open(t), func(c *config.Config) { c.Limits.RepeatedCalls = 0 }, m)
	resp, _ := p.chat(200, conversation(60, varied), "X-AgentGov-Session", "long")
	s := p.session(resp)
	if s.State.V.View.Mode == "" {
		t.Fatal("the conversation does not fit and must be shortened")
	}
	first := m.last().Messages
	if text := first[1].Content.Text(); !strings.Contains(text, "You must not change the public API") {
		t.Errorf("the request of the user is gone: %.300s", text)
	}
	resp, _ = p.chat(200, conversation(61, varied), "X-AgentGov-Session", "long")
	second := m.last().Messages
	for i := range len(first) - 1 {
		if a, b := first[i].Content.Text(), second[i].Content.Text(); a != b {
			t.Fatalf("message %d changed, which voids the prompt cache", i)
		}
	}
	if s := p.session(resp); s.TokensSaved == 0 || s.SavedUSD <= 0 {
		t.Errorf("got %d saved tokens", s.TokensSaved)
	}
}

// An agent that comes back after a long break may have outgrown the window.
func TestReturningSessionIsShortened(t *testing.T) {
	m := newModels(t, "lab/small", "lab/large")
	m.respond(func(llm.Request) (int, string) { return 200, bashCall })
	p := newPlatform(t, storetest.Open(t), func(c *config.Config) {
		c.Limits.RepeatedCalls, c.Routing.CostWeight, c.Routing.CacheLifetime = 0, 1, time.Nanosecond
	}, m)
	named := []string{"X-AgentGov-Session", "back"}
	p.chat(200, conversation(0, nil), named...)
	resp, _ := p.chat(200, conversation(60, varied), named...)
	if got, s := resp.Header.Get("X-Agentgov-Model"), p.session(resp); got != "lab/small" || s.State.V.View.Mode == "" {
		t.Errorf("%s got the conversation in the mode %q, want a shorter one", got, s.State.V.View.Mode)
	}
}

// A model that gets stuck goes on when no better one can take the conversation.
func TestStuckSessionStaysWhenNoModelCanTakeIt(t *testing.T) {
	m := newModels(t, "lab/small", "lab/large@1000")
	m.respond(func(llm.Request) (int, string) { return 200, bashCall })
	p := newPlatform(t, storetest.Open(t), func(c *config.Config) { c.Limits.RepeatedCalls, c.Routing.CostWeight = 0, 1 }, m)
	named := []string{"X-AgentGov-Session", "stuck"}
	p.chat(200, conversation(0, nil), named...)
	resp, _ := p.chat(200, conversation(4, func(step int) string {
		return varied(step) + "--- FAIL: TestDate (0.00s)\n    date_test.go:41: got 2026-02-30, want an error\nFAIL"
	}), named...)
	if got := resp.Header.Get("X-Agentgov-Model"); got != "lab/small" {
		t.Errorf("got %s", got)
	}
}

// A person who pastes long texts must get an answer also from a model with a
// small window. The model with the most room gets them, shortened.
func TestPastedTextsAreShortenedBeforeAnError(t *testing.T) {
	m := newModels(t, "lab/small@2000", "lab/middle@4000")
	p := newPlatform(t, storetest.Open(t), nil, m)
	chat := func(status, logs int, question string) (*http.Response, string) {
		turns := []string{`{"role":"user","content":"Find out why orders fail. Never restart the database."}`}
		for i := range logs {
			turns = append(turns, `{"role":"assistant","content":"Send me the next log."}`,
				fmt.Sprintf(`{"role":"user","content":"Day %d: %s"}`, i, strings.Repeat(fmt.Sprintf("shop/day%d.py load_%d failed ", i, i), 60)))
		}
		turns = append(turns, `{"role":"assistant","content":"I have read it."}`, fmt.Sprintf(`{"role":"user","content":%q}`, question))
		return p.chat(status, `{"model":"auto","max_tokens":300,"messages":[`+strings.Join(turns, ",")+`]}`, "X-AgentGov-Session", "shop")
	}
	for _, logs := range []int{10, 11, 14} {
		resp, _ := chat(200, logs, "What is wrong?")
		s, sent := p.session(resp), m.last().Messages
		if got := resp.Header.Get("X-Agentgov-Model"); got != "lab/middle" || s.State.V.View.Mode != continuity.Trimmed || s.Switches != 0 {
			t.Errorf("with %d logs, %s got the conversation in the mode %q after %d switches", logs, got, s.State.V.View.Mode, s.Switches)
		}
		if start, end := sent[0].Content.Text(), sent[len(sent)-1].Content.Text(); !strings.Contains(start, "Never restart the database.") || end != "What is wrong?" {
			t.Errorf("with %d logs, the model saw %.200q … %q", logs, start, end)
		}
	}
	if _, body := chat(400, 1, strings.Repeat("What about this? ", 2000)); !strings.Contains(body, codeContext) {
		t.Errorf("got %s", body)
	}
}

// Ollama cuts the beginning off a prompt that is too long and does not say so.
// The platform must notice it before, and with a margin, because it only
// estimates the size.
func TestPromptsAreNotCutByTheServer(t *testing.T) {
	m := newModels(t, "lab/small@4000")
	p := newPlatform(t, storetest.Open(t), nil, m)
	p.Check(p.DB.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(t.Context(), `UPDATE backends SET kind = ?`, backend.Ollama)
		return errors.Join(err, store.Bump(t.Context(), tx))
	}))
	p.Refresh()
	// This model needs a quarter more tokens than the platform expects.
	size := func(r llm.Request) int64 {
		return tokens.NewEstimator().Estimate("", countTools(r.Tools).Add(countMessages(r.Messages)), len(r.Messages)) * 5 / 4
	}
	m.respond(func(r llm.Request) (int, string) {
		return 200, strings.Replace(bashCall, `"prompt_tokens":1000`, fmt.Sprintf(`"prompt_tokens":%d`, min(size(r), 4000)), 1)
	})
	named := []string{"X-AgentGov-Session", "tight"}
	p.chat(200, conversation(0, nil), named...)
	for steps := 4; steps < 30; steps++ {
		p.chat(200, conversation(steps, varied), named...)
		if got := size(*m.last()); got > 4000 {
			t.Fatalf("after %d steps the server got %d tokens", steps, got)
		}
	}

	// The platform cannot shorten this format, so the client has to hear of it.
	ask := func(words int) (*http.Response, string) {
		return p.post("/v1/messages", fmt.Sprintf(`{"model":"auto","max_tokens":100,"messages":[{"role":"user","content":%q}]}`, strings.Repeat("tide ", words)), "X-AgentGov-Session", "notes")
	}
	m.respond(func(llm.Request) (int, string) {
		return 200, `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`
	})
	if resp, body := ask(100); resp.StatusCode != 200 {
		t.Errorf("got %d, %s", resp.StatusCode, body)
	}
	if resp, body := ask(4000); resp.StatusCode != 400 || !strings.Contains(body, "prompt is too long") {
		t.Errorf("got %d, %s", resp.StatusCode, body)
	}
}

// A server can lack what the model is able to do in general, as Ollama does
// when the part for images was not installed.
func TestServerThatLacksAnAbility(t *testing.T) {
	m := newModels(t, "lab/large")
	p := newPlatform(t, storetest.Open(t), nil, m)
	data := strings.Repeat("iVBORw0KGgo/", 50_000)
	picture := `{"model":"auto","messages":[{"role":"user","content":[{"type":"text","text":"What is this?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + data + `"}}]}]}`
	tool := `{"model":"auto","messages":[{"role":"user","content":"Which day is it?"}],"tools":[{"type":"function","function":{"name":"date"}}]}`
	others := map[string]string{
		"/v1/messages":  `{"model":"auto","max_tokens":100,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + data + `"}}]}]}`,
		"/v1/responses": `{"model":"auto","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,` + data + `"}]}]}`,
	}
	p.chat(200, picture)
	p.chat(200, tool)
	for path, body := range others {
		if resp, answer := p.post(path, body); resp.StatusCode != 200 {
			t.Errorf("%s: a picture is not a long text, got %d %s", path, resp.StatusCode, answer)
		}
	}
	asked := m.count()
	p.Check(p.DB.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(t.Context(), `UPDATE deployments SET no_images = TRUE, no_tools = TRUE`)
		return errors.Join(err, store.Bump(t.Context(), tx))
	}))
	p.Refresh()
	if _, body := p.chat(400, picture); !strings.Contains(body, "cannot read images") {
		t.Errorf("got %s", body)
	}
	if _, body := p.chat(400, tool); !strings.Contains(body, "cannot call tools") {
		t.Errorf("got %s", body)
	}
	for path, body := range others {
		if resp, answer := p.post(path, body); resp.StatusCode != 400 || !strings.Contains(answer, "cannot read images") {
			t.Errorf("%s: got %d %s", path, resp.StatusCode, answer)
		}
	}
	if m.count() != asked {
		t.Error("a server was asked for what it cannot do")
	}
}

// Replicas can have a smaller window than they say. The agent must hear of it.
func TestTooLongForEveryServer(t *testing.T) {
	var servers []*models
	for range maxAttempts {
		m := newModels(t, "lab/small")
		m.respond(func(llm.Request) (int, string) {
			return 400, `{"error":{"message":"This model's maximum context length is 16000 tokens."}}`
		})
		servers = append(servers, m)
	}
	p := newPlatform(t, storetest.Open(t), nil, servers...)
	long := strings.Repeat("The tide rises twice a day, and nobody can stop it. ", 2100)
	_, body := p.chat(400, `{"model":"auto","max_tokens":100,"messages":[{"role":"user","content":"`+long+`"}]}`)
	if !strings.Contains(body, codeContext) {
		t.Errorf("got %s", body)
	}
}

func TestLimits(t *testing.T) {
	m := newModels(t, "lab/small")
	m.respond(func(llm.Request) (int, string) { return 200, bashCall })
	p := newPlatform(t, storetest.Open(t), func(c *config.Config) { c.Limits.StepsPerSession = 1; c.Limits.RequestsPerMinute = 40 }, m)
	same := conversation(6, func(int) string { return "nothing" })
	for i := range 6 {
		same = strings.Replace(same, fmt.Sprintf("Case%d\\", i), "Case\\", 1)
	}
	_, body := p.chat(403, same)
	if !strings.Contains(body, codeLoop) {
		t.Errorf("got %s", body)
	}
	p.chat(200, `{"model":"auto","messages":[{"role":"user","content":"Hi"}]}`, "X-AgentGov-Session", "a")
	_, body = p.chat(403, `{"model":"auto","messages":[{"role":"user","content":"Hi"}]}`, "X-AgentGov-Session", "a")
	if !strings.Contains(body, codeStepLimit) {
		t.Errorf("got %s", body)
	}
	limited := false
	for range 12 {
		resp, _ := p.post("/v1/chat/completions", `{"model":"auto","messages":[{"role":"user","content":"Hi"}]}`)
		limited = limited || resp.StatusCode == http.StatusTooManyRequests && resp.Header.Get("Retry-After") != ""
	}
	if !limited {
		t.Error("the request rate was not limited")
	}
}

func TestBudget(t *testing.T) {
	m := newModels(t, "lab/small")
	p := newPlatform(t, storetest.Open(t), nil, m)
	_, err := budget.Save(t.Context(), p.DB, "test", budget.Budget{Scope: budget.Agent, ScopeID: p.agent.ID, Period: budget.Day, LimitTokens: 400})
	p.Check(err)
	p.Refresh()
	ask := `{"model":"auto","max_tokens":300,"messages":[{"role":"user","content":"Hi"}]}`
	p.chat(200, ask)
	if got := m.last().OutputLimit(); got != 300 {
		t.Errorf("got an output limit of %d", got)
	}
	p.chat(200, ask) // 110 of 400 tokens are used, so 300 more are just too many
	if got := m.last().OutputLimit(); got >= 300 || got < 256 {
		t.Errorf("got an output limit of %d, want the rest of the budget", got)
	}
	resp, body := p.chat(429, ask)
	if !strings.Contains(body, codeBudget) || resp.Header.Get("X-Should-Retry") != "false" {
		t.Errorf("got %s", body)
	}
}

func TestStoppedAgent(t *testing.T) {
	m := newModels(t, "lab/small")
	p := newPlatform(t, storetest.Open(t), nil, m)
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	m.respond(func(llm.Request) (int, string) {
		close(entered)
		<-release
		return say("too late")(llm.Request{})
	})
	status := make(chan int, 1)
	go func() {
		resp, _ := p.post("/v1/chat/completions", `{"model":"auto","messages":[{"role":"user","content":"Hi"}]}`)
		status <- resp.StatusCode
	}()
	<-entered
	_, err := p.Registry.Contain(t.Context(), "test", p.agent.ID, registry.Suspended, "Behaves strangely")
	p.Check(err)
	p.Refresh()
	if got := <-status; got != http.StatusForbidden {
		t.Errorf("the running request must end at once, got %d", got)
	}
	_, body := p.chat(403, `{"model":"auto","messages":[{"role":"user","content":"Hi"}]}`)
	if !strings.Contains(body, access.AgentBlocked) {
		t.Errorf("got %s", body)
	}
}

func TestApprovalForModel(t *testing.T) {
	m := newModels(t, "lab/small", "lab/large")
	p := newPlatform(t, storetest.Open(t), nil, m)
	source := policy.Default + `
@id("large-needs-approval")
@reason("Large models need permission.")
forbid (principal, action == Gov::Action::"use_model", resource == Gov::Model::"lab/large") unless { context.approved };`
	_, err := policy.Activate(t.Context(), p.DB, "test", source, "", nil)
	p.Check(err)
	p.Refresh()
	ask := `{"model":"lab/large","messages":[{"role":"user","content":"Hi"}]}`
	_, body := p.chat(403, ask)
	if !strings.Contains(body, codeApproval) {
		t.Fatalf("got %s", body)
	}
	open, err := approval.List(t.Context(), p.DB, approval.Pending, 10)
	if err != nil || len(open) != 1 {
		t.Fatalf("got %+v, %v", open, err)
	}
	_, err = approval.Decide(t.Context(), p.DB, "user:a", open[0].ID, true, "")
	p.Check(err)
	p.chat(200, ask)
	p.chat(200, ask)
}

func TestTokenEndpoint(t *testing.T) {
	m := newModels(t, "lab/small")
	p := newPlatform(t, storetest.Open(t), nil, m)
	resp, err := http.PostForm(p.url+"/oauth/token", url.Values{"grant_type": {"client_credentials"}, "client_secret": {p.key}, "on_behalf_of": {"ann"}})
	p.Check(err)
	defer resp.Body.Close()
	var token struct {
		Access string `json:"access_token"`
	}
	p.Check(json.UnmarshalRead(resp.Body, &token))
	p.chat(200, `{"model":"auto","messages":[{"role":"user","content":"Hi"}]}`, "Authorization", "Bearer "+token.Access)
	if e := p.Events("model.call"); len(e) != 1 || !strings.Contains(e[0].Record, `"on_behalf_of":"ann"`) {
		t.Errorf("got %+v", e)
	}
	p.chat(401, `{}`, "Authorization", "Bearer "+token.Access+"x")
	p.chat(401, `{}`, "Authorization", "Bearer "+p.key[:len(p.key)-1]+"x")
	resp, err = http.PostForm(p.url+"/oauth/token", url.Values{"grant_type": {"client_credentials"}, "client_secret": {token.Access}})
	p.Check(err)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a token must not give another token, got %d", resp.StatusCode)
	}
}

func TestPassThrough(t *testing.T) {
	m := newModels(t, "lab/small", "lab/large", "lab/embed")
	p := newPlatform(t, storetest.Open(t), nil, m)
	stream := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":50,\"cache_read_input_tokens\":30,\"output_tokens\":1}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":12}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	m.respond(func(llm.Request) (int, string) { return 200, stream })
	resp, body := p.post("/v1/messages", `{"model":"auto","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"Hi"}],"thinking":{"type":"enabled"}}`, "Anthropic-Version", "2023-06-01")
	if resp.StatusCode != 200 || body != stream {
		t.Errorf("the stream must stay as it is, got %d %q", resp.StatusCode, body)
	}
	if s := p.session(resp); s.TokensIn != 80 || s.TokensCached != 30 || s.TokensOut != 12 {
		t.Errorf("got %+v", s)
	}
	if !strings.Contains(m.raw[0], `"thinking":{"type":"enabled"}`) {
		t.Errorf("got %s", m.raw[0])
	}

	m.respond(func(llm.Request) (int, string) {
		return 200, `{"id":"resp_1","status":"completed","output":[{"type":"function_call","name":"look","arguments":"{ \"id\": 1 }"}],"usage":{"input_tokens":20,"output_tokens":5}}`
	})
	resp, _ = p.post("/v1/responses", `{"model":"auto","input":"Hi"}`)
	first := p.session(resp)
	if calls := first.State.V.Calls; len(calls) != 1 || calls[0] != session.CallDigest("look", `{"id":1}`) {
		t.Errorf("the tool gateway cannot tell which session a call belongs to, got %v", calls)
	}
	resp, _ = p.post("/v1/responses", `{"model":"auto","previous_response_id":"resp_1","input":"More"}`)
	if second := p.session(resp); second.ID != first.ID || second.Steps != 2 {
		t.Errorf("the second request refers to the first answer, got session %s with %d steps", second.ID, second.Steps)
	}

	m.respond(func(llm.Request) (int, string) { return 200, `{"data":[],"usage":{"prompt_tokens":4}}` })
	if resp, body := p.post("/v1/embeddings", `{"model":"lab/embed","input":"x"}`); resp.StatusCode != 200 {
		t.Errorf("got %d %s", resp.StatusCode, body)
	}
	if resp, _ := p.post("/v1/embeddings", `{"model":"auto","input":"x"}`); resp.StatusCode != 400 {
		t.Errorf("got %d", resp.StatusCode)
	}
	resp, body = p.post("/v1/messages", `{"model":"lab/closed","max_tokens":1,"messages":[]}`)
	if resp.StatusCode != 404 && resp.StatusCode != 403 || !strings.HasPrefix(body, `{"error"`) && !strings.HasPrefix(body, `{"type":"error"`) {
		t.Errorf("got %d %s", resp.StatusCode, body)
	}
	if _, body := p.post("/v1/messages/count_tokens", `{"model":"auto","messages":[{"role":"user","content":"Hello there"}]}`); !strings.Contains(body, "input_tokens") {
		t.Errorf("got %s", body)
	}
}

func TestManagedToolHasAnyPrefix(t *testing.T) {
	c := &call{rules: &control.Snapshot{Tools: map[string]*control.Tool{"shop__get_order": {}}}}
	for name, want := range map[string]bool{
		"shop__get_order": true, "mcp__company__shop__get_order": true, "company_shop__get_order": true, "company-shop__get_order": true,
		"workshop__get_order": false, "shop__get_orders": false, "get_order": false, "": false,
	} {
		if got := c.managedTool(name) != nil; got != want {
			t.Errorf("%q: got %v, want %v", name, got, want)
		}
	}
}

func TestOutcomeAndState(t *testing.T) {
	m := newModels(t, "lab/small")
	p := newPlatform(t, storetest.Open(t), func(c *config.Config) { c.Guard.StoreTaskState = true }, m)
	resp, _ := p.chat(200, `{"model":"auto","messages":[{"role":"user","content":"Write a poem about the sea. It must not rhyme."}]}`, "X-AgentGov-Session", "poem")
	s := p.session(resp)
	if strings.Contains(s.Capsule, "poem") {
		t.Error("the task state must be stored encrypted")
	}
	if resp, body := p.post("/v1/outcomes", `{"session":"poem","passed":true,"source":"ci"}`); resp.StatusCode != 200 {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
	if s := p.session(resp); s.Outcome != 1 || s.OutcomeTier != learn.Verified {
		t.Errorf("got %+v", s)
	}
	read := func(key, team string) (int, string) {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, p.url+"/v1/sessions/"+s.ID+"/state", nil)
		p.Check(err)
		r.Header.Set("X-Api-Key", key)
		resp, err := http.DefaultClient.Do(r)
		p.Check(err)
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	_, colleague := p.Agent("colleague")
	if status, body := read(colleague, "qa"); status != 200 || !strings.Contains(body, "It must not rhyme") {
		t.Errorf("got %d %s", status, body)
	}
	_, stranger := p.Agent("stranger", func(s *registry.Spec) { s.Team = "other" })
	if status, _ := read(stranger, "other"); status != 404 {
		t.Errorf("got %d", status)
	}
}

// Agents report how their tasks went, and later tasks go to the model that
// does them best.
func TestReportedResultsChangeTheChoice(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		m := newModels(t, "lab/small", "lab/large")
		p := newPlatform(t, db, func(c *config.Config) { c.Routing.Explore, c.Routing.CostWeight = 0, 0.6 }, m)
		var choices strings.Builder
		for i := range 30 {
			resp, _ := p.chat(200, fmt.Sprintf(`{"model":"auto:code_review","messages":[{"role":"user","content":"Review pull request %d."}]}`, i))
			model := strings.TrimPrefix(resp.Header.Get("X-Agentgov-Model"), "lab/")
			choices.WriteByte(model[0])
			if resp, body := p.post("/v1/outcomes", fmt.Sprintf(`{"session":%q,"passed":%t,"source":"ci"}`, resp.Header.Get("X-Agentgov-Session"), model == "large")); resp.StatusCode != 200 {
				t.Fatalf("got %d %s", resp.StatusCode, body)
			}
			p.Check(p.arms.Load(t.Context()))
		}
		if s := choices.String(); s[0] != 's' || s[20:] != strings.Repeat("l", 10) {
			t.Errorf("the choices were %s, want the cheap model first and the able one in the end", s)
		}
	})
}

func TestTracesFromCollector(t *testing.T) {
	m := newModels(t, "lab/small")
	p := newPlatform(t, storetest.Open(t), nil, m)
	u, err := p.People.Create(t.Context(), "test", "op@example.org", "Op", "a long enough password", identity.Operator)
	p.Check(err)
	_, token, err := p.People.IssueToken(t.Context(), u, "collector", time.Hour)
	p.Check(err)
	span := func(service, spanID string) string {
		return `{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"` + service + `"}}]},"scopeSpans":[{"spans":[{"traceId":"5b8efff798038103d269b633813fc6` + spanID[:2] + `","spanId":"` + spanID + `","name":"chat x","kind":3,"startTimeUnixNano":"1767052800000000000","endTimeUnixNano":"1767052801000000000",
			"attributes":[{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},{"key":"gen_ai.request.model","value":{"stringValue":"lab/small"}},{"key":"gen_ai.usage.input_tokens","value":{"intValue":"1000000"}}]}]}]}`
	}
	resp, body := p.post("/v1/traces", `{"resourceSpans":[`+span("tester", "0a7067aa0ba902b7")+`,`+span("rogue-bot", "0b7067aa0ba902b8")+`]}`, "Authorization", "Bearer "+token)
	if resp.StatusCode != 200 {
		t.Fatalf("got %d %s", resp.StatusCode, body)
	}
	sessions, err := session.List(t.Context(), p.DB, session.Filter{})
	if err != nil || len(sessions) != 2 {
		t.Fatalf("got %+v, %v", sessions, err)
	}
	for _, s := range sessions {
		if s.AgentID != p.agent.ID && !strings.HasPrefix(s.AgentID, "dsc_") {
			t.Errorf("got agent %q", s.AgentID)
		}
		if s.CostUSD != 0.1 {
			t.Errorf("got a cost of %v, want the price of a million tokens", s.CostUSD)
		}
	}
	if resp, _ := p.post("/v1/traces", `{}`, "Authorization", "Bearer agu_wrong_wrong"); resp.StatusCode != 401 {
		t.Errorf("got %d", resp.StatusCode)
	}
}

func TestIdenticalRequestsAreAnsweredFromMemory(t *testing.T) {
	m := newModels(t, "lab/small")
	p := newPlatform(t, storetest.Open(t), func(c *config.Config) { c.Tokens.CacheResponses = true }, m)
	ask := `{"model":"lab/small","temperature":0,"messages":[{"role":"user","content":"Hi"}]}`
	p.chat(200, ask)
	resp, body := p.chat(200, ask)
	if m.count() != 1 || resp.Header.Get("X-Agentgov-Cache") != "hit" || !strings.Contains(body, "done") {
		t.Errorf("the server was asked %d times", m.count())
	}
	if s := p.session(resp); s.CostUSD != 0 || s.TokensSaved != 110 {
		t.Errorf("got %+v", s)
	}
}

func TestClientDisconnects(t *testing.T) {
	m := newModels(t, "lab/small")
	p := newPlatform(t, storetest.Open(t), nil, m)
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	m.respond(func(llm.Request) (int, string) { close(entered); <-release; return 200, "{}" })
	ctx, cancel := context.WithCancel(t.Context())
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url+"/v1/chat/completions", strings.NewReader(`{"model":"auto","messages":[{"role":"user","content":"Hi"}]}`))
	p.Check(err)
	r.Header.Set("Authorization", "Bearer "+p.key)
	go func() { <-entered; cancel() }()
	if resp, err := http.DefaultClient.Do(r); err == nil {
		resp.Body.Close()
		t.Error("the request should have been cancelled")
	}
}
