package app

import (
	"bufio"
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/api"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/freeport"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

func testConfig(t *testing.T) config.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Database, cfg.KeyFile = "sqlite:"+filepath.Join(dir, "test.db"), filepath.Join(dir, "master.key")
	cfg.Catalog.Interval = 0
	cfg.Gateway.Listen, cfg.Admin.Listen = freeport.Address(t), freeport.Address(t)
	cfg.Gateway.PublicURL, cfg.Admin.PublicURL = "http://"+cfg.Gateway.Listen, "http://"+cfg.Admin.Listen
	return cfg
}

var quiet = slog.New(slog.DiscardHandler)

// start runs a platform and returns a function that stops it like a signal
// does.
func start(t *testing.T, cfg config.Config) (*App, func()) {
	t.Helper()
	a, err := Open(t.Context(), cfg, "test", nil, quiet)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	for range 100 {
		if res, err := http.Get(cfg.Admin.PublicURL + "/readyz"); err == nil {
			_ = res.Body.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return a, func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the platform did not stop")
		}
		a.Close()
	}
}

type client struct {
	*testing.T
	http http.Client
}

func (c *client) post(url, credential string, in any) *http.Response {
	c.Helper()
	body, err := json.Marshal(in)
	if err != nil {
		c.Fatal(err)
	}
	r, err := http.NewRequestWithContext(c.Context(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		c.Fatal(err)
	}
	if credential != "" {
		r.Header.Set("Authorization", "Bearer "+credential)
	}
	res, err := c.http.Do(r)
	if err != nil {
		c.Fatal(err)
	}
	c.Cleanup(func() { _ = res.Body.Close() })
	return res
}

func (c *client) json(url string, in, out any) {
	c.Helper()
	res := c.post(url, "", in)
	raw, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode >= 300 {
		c.Fatalf("%s: status %d, %v: %s", url, res.StatusCode, err, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			c.Fatal(err)
		}
	}
}

type fields = map[string]any

func TestPlatformFromFirstStartToEmergencyStop(t *testing.T) {
	models := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprint(w, `{"data":[{"id":"qwen3.6-27b","max_model_len":32000}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"id":"1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"42"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10}}`)
			return
		}
		// An answer without an end.
		w.Header().Set("Content-Type", "text/event-stream")
		for r.Context().Err() == nil {
			_, _ = fmt.Fprint(w, "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"more \"}}]}\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	}))
	defer models.Close()

	cfg := testConfig(t)
	a, stop := start(t, cfg)
	jar, _ := cookiejar.New(nil)
	c := &client{T: t, http: http.Client{Jar: jar}}
	admin, gateway := cfg.Admin.PublicURL+"/api/v1", cfg.Gateway.PublicURL+"/v1"
	_, code, _ := strings.Cut(a.SetupURL(), "#")
	c.json(admin+"/setup", fields{"token": code, "email": "admin@example.org", "name": "Admin", "password": "a long enough password"}, nil)
	c.json(admin+"/backends", fields{"name": "gpu", "kind": "openai", "base_url": models.URL + "/v1", "self_hosted": true, "enabled": true}, nil)
	c.json(admin+"/models/decide", fields{"id": "alibaba/qwen3.6-27b", "state": "approved", "note": ""}, nil)
	var agent struct {
		ID string `json:"id"`
	}
	c.json(admin+"/agents", fields{"name": "Helper", "purpose": "Answers questions.", "sponsor": "a@example.org", "owner": "b@example.org", "team": "it", "environment": "production", "risk_tier": "low"}, &agent)
	c.json(admin+"/agents/"+agent.ID+"/approve", fields{"note": ""}, nil)
	var issued struct {
		Secret string `json:"secret"`
	}
	c.json(admin+"/agents/"+agent.ID+"/keys", fields{"label": "test"}, &issued)

	ask := fields{"model": "auto", "messages": []fields{{"role": "user", "content": "What is the answer?"}}}
	res := c.post(gateway+"/chat/completions", issued.Secret, ask)
	if body, _ := io.ReadAll(res.Body); res.StatusCode != 200 || !strings.Contains(string(body), "42") || res.Header.Get("X-Agentgov-Model") != "alibaba/qwen3.6-27b" {
		t.Fatalf("status %d, model %s: %s", res.StatusCode, res.Header.Get("X-Agentgov-Model"), body)
	}

	// Stopping the agent ends an answer that is being sent.
	ask["stream"] = true
	stream := bufio.NewReader(c.post(gateway+"/chat/completions", issued.Secret, ask).Body)
	if _, err := stream.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	c.json(admin+"/agents/"+agent.ID+"/contain", fields{"state": "suspended", "reason": "strange answers"}, nil)
	rest, _ := io.ReadAll(stream)
	if took := time.Since(began); took > 2*time.Second || !strings.Contains(string(rest), "strange answers") {
		t.Fatalf("the answer ended after %s with %q", took, rest[max(0, len(rest)-200):])
	}
	stop()

	// Nothing is lost when the platform starts again.
	_, stop = start(t, cfg)
	defer stop()
	if res := c.post(gateway+"/chat/completions", issued.Secret, ask); res.StatusCode != http.StatusForbidden {
		t.Fatalf("the suspended agent got status %d after a restart", res.StatusCode)
	}
	res, err := c.http.Get(admin + "/overview")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if body, _ := io.ReadAll(res.Body); !strings.Contains(string(body), `"calls":2`) {
		t.Fatalf("the overview does not show both calls: %s", body)
	}
}

// TestLocalhost checks that programs reach the platform however they translate
// the name, and that another program on one of the addresses is noticed.
func TestLocalhost(t *testing.T) {
	cfg := testConfig(t)
	_, port, _ := net.SplitHostPort(cfg.Gateway.Listen)
	cfg.Gateway.Listen = "localhost:" + port
	other, err := net.Listen("tcp6", "[::1]:"+port)
	if err != nil {
		t.Skip("this machine has no IPv6")
	}
	a, err := Open(t.Context(), cfg, "test", nil, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "AGENTGOV_GATEWAY_LISTEN") {
		t.Errorf("the platform shared its address with another program: %v", err)
	}
	a.Close()
	_ = other.Close()

	_, stop := start(t, cfg)
	defer stop()
	for _, host := range []string{"127.0.0.1", "[::1]"} {
		res, err := http.Get("http://" + host + ":" + port + "/healthz")
		if err != nil {
			t.Error(err)
			continue
		}
		_ = res.Body.Close()
	}
}

func TestStartRefusesAnotherKey(t *testing.T) {
	cfg := testConfig(t)
	a, err := Open(t.Context(), cfg, "test", nil, quiet)
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	cfg.KeyFile += ".other"
	if _, err := Open(t.Context(), cfg, "test", nil, quiet); !errors.Is(err, store.ErrKey) {
		t.Fatalf("got %v, want %v", err, store.ErrKey)
	}
}

func TestSharedJobRunsInOneProcess(t *testing.T) {
	catalogue := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"models":{"lab/new-model":{"id":"lab/new-model","name":"New Model","open_weights":true,"license":"MIT","modalities":{"input":["text"],"output":["text"]}}}}`)
	}))
	defer catalogue.Close()
	cfg := testConfig(t)
	cfg.Catalog.URL = catalogue.URL
	var processes []*App
	for range 2 {
		a, err := Open(t.Context(), cfg, "test", nil, quiet)
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		processes = append(processes, a)
	}
	runs := 0
	shared := job{"count", time.Hour, true, func(context.Context) error { runs++; return nil }}
	for _, a := range processes {
		for range 2 {
			if err := a.once(t.Context(), shared); err != nil {
				t.Fatal(err)
			}
		}
	}
	if runs != 1 {
		t.Fatalf("the job ran %d times, want 1", runs)
	}
	for _, j := range processes[0].jobs() {
		if err := processes[0].once(t.Context(), j); err != nil {
			t.Errorf("%s: %v", j.name, err)
		}
	}
	if err := processes[1].Rules.Refresh(t.Context()); err != nil || processes[1].Rules.Now().Models["lab/new-model"] == nil {
		t.Errorf("the new model did not reach the other process: %v", err)
	}
}

func TestOnlyListedOriginsMayReadAnswers(t *testing.T) {
	h := cors(http.NotFoundHandler(), []string{"https://app.example"})
	for origin, want := range map[string]string{"https://app.example": "https://app.example", "https://evil.example": ""} {
		r := httptest.NewRequest(http.MethodOptions, "/v1/chat/completions", nil)
		r.Header.Set("Origin", origin)
		r.Header.Set("Access-Control-Request-Method", "POST")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("origin %s: allowed %q, want %q", origin, got, want)
		}
	}
}

func TestSetupURL(t *testing.T) {
	a, err := Open(t.Context(), testConfig(t), "test", nil, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if url := a.SetupURL(); !strings.HasSuffix(url, "/setup#"+api.SetupToken(a.Keys)) {
		t.Errorf("unexpected URL %s", url)
	}
}
