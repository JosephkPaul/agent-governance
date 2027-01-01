package backend

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

func newManager(t *testing.T, db *store.DB) *Manager {
	t.Helper()
	keys, err := secrets.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := catalog.New(db).EnsureSeed(t.Context()); err != nil {
		t.Fatal(err)
	}
	return NewManager(db, keys, slog.New(slog.DiscardHandler))
}

// fakeOllama serves the given models and answers /api/ps with the first one.
func fakeOllama(t *testing.T, names *atomic.Pointer[[]string]) *httptest.Server {
	mux := http.NewServeMux()
	list := func(names []string, extra string) string {
		out := make([]string, len(names))
		for i, n := range names {
			out[i] = fmt.Sprintf(`{"name":%q%s}`, n, extra)
		}
		return `{"models":[` + strings.Join(out, ",") + `]}`
	}
	mux.HandleFunc("GET /api/tags", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, list(*names.Load(), "")) })
	mux.HandleFunc("GET /api/ps", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, list((*names.Load())[:1], `,"context_length":32768`))
	})
	mux.HandleFunc("POST /api/show", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) == `{"model":"my-embedder:latest"}` {
			fmt.Fprint(w, `{"capabilities":["embedding"]}`)
			return
		}
		fmt.Fprint(w, `{"capabilities":["completion","tools"]}`)
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// Ollama tells the window only of loaded models, and cuts longer prompts
// without an error.
func TestWindowsOfOllama(t *testing.T) {
	m, ctx := newManager(t, storetest.Open(t)), t.Context()
	var loaded, loads atomic.Value
	loaded.Store("")
	loads.Store("")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/tags", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"models":[{"name":"gpt-oss:20b","size":13},{"name":"qwen3.5:4b","size":3},{"name":"qwen3.5:0.8b","size":1},{"name":"tuned:latest","size":1},{"name":"old:latest","size":2},{"name":"bge-m3:latest","size":1}]}`)
	})
	mux.HandleFunc("GET /api/ps", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, `{"models":[%s]}`, loaded.Load()) })
	mux.HandleFunc("POST /api/show", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(body), "bge-m3"):
			fmt.Fprint(w, `{"capabilities":["embedding"],"model_info":{"bert.context_length":8192}}`)
		case strings.Contains(string(body), "tuned"):
			fmt.Fprint(w, `{"capabilities":["completion"],"parameters":"temperature 1\nnum_ctx                        2048\n","model_info":{"x.context_length":65536}}`)
		case strings.Contains(string(body), "old"):
			fmt.Fprint(w, `{"capabilities":["completion"],"model_info":{"x.context_length":8192,"x.vocab_size":100}}`)
		default:
			fmt.Fprint(w, `{"capabilities":["completion","tools"],"model_info":{"x.context_length":262144}}`)
		}
	})
	mux.HandleFunc("POST /api/generate", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		loads.Store(loads.Load().(string) + string(body))
		loaded.Store(`{"name":"qwen3.5:0.8b","context_length":32768}`)
		fmt.Fprint(w, `{"done":true,"done_reason":"load"}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	if _, err := m.Save(ctx, "user:a", "", Input{Name: "laptop", Kind: Ollama, BaseURL: server.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	check := func(when string, want map[string]int64) {
		t.Helper()
		if _, err := m.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		deployments, err := m.Deployments(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range deployments {
			if w := want[d.UpstreamName]; w != 0 && d.ContextWindow != w {
				t.Errorf("%s: %s has a window of %d, want %d", when, d.UpstreamName, d.ContextWindow, w)
			}
		}
	}
	all := map[string]int64{"gpt-oss:20b": 32768, "qwen3.5:4b": 32768, "qwen3.5:0.8b": 32768, "tuned:latest": 2048, "old:latest": 8192, "bge-m3:latest": 8192}
	check("nothing is loaded", all)
	loaded.Store("")
	check("nothing is loaded any more", all)
	if got := loads.Load(); got != `{"model":"qwen3.5:0.8b"}` {
		t.Errorf("only the smallest model must be loaded, and only once, got %s", got)
	}
	loaded.Store(`{"name":"gpt-oss:20b","context_length":8192},{"name":"tuned:latest","context_length":2048},{"name":"old:latest","context_length":8192}`)
	check("the loaded models say nothing about the default", map[string]int64{"gpt-oss:20b": 8192, "qwen3.5:4b": 32768})
	loaded.Store(`{"name":"qwen3.5:4b","context_length":4096}`)
	check("the default has changed", map[string]int64{"qwen3.5:4b": 4096, "qwen3.5:0.8b": 4096, "gpt-oss:20b": 4096})
}

func TestDiscoverOllama(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		m, ctx := newManager(t, db), t.Context()
		var names atomic.Pointer[[]string]
		names.Store(&[]string{"gemma4:e4b-it-qat", "bge-m3:latest", "my-embedder:latest"})
		server := fakeOllama(t, &names)
		if _, err := m.Save(ctx, "user:a", "", Input{Name: "laptop", Kind: Ollama, BaseURL: server.URL + "/v1/", Enabled: true}); err != nil {
			t.Fatal(err)
		}
		if changed, err := m.Refresh(ctx); err != nil || !changed {
			t.Fatalf("changed=%v err=%v", changed, err)
		}
		if changed, err := m.Refresh(ctx); err != nil || changed {
			t.Fatalf("a second look must change nothing: changed=%v err=%v", changed, err)
		}
		state := func(id string) string {
			var s string
			if err := store.Scalar(ctx, db, &s, `SELECT lifecycle FROM models WHERE id = ?`, id); err != nil {
				t.Fatal(err)
			}
			return s
		}
		for id, want := range map[string]string{
			"google/gemma-4-e4b-it": catalog.Approved, "baai/bge-m3": catalog.Approved, "local/my-embedder:latest": catalog.Available,
		} {
			if got := state(id); got != want {
				t.Errorf("%s: got %s, want %s", id, got, want)
			}
		}
		names.Store(&[]string{"gpt-oss:20b", "bge-m3:latest"})
		if _, err := m.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		if got := state("openai/gpt-oss-20b"); got != catalog.Trial {
			t.Errorf("a model that arrives later must go on trial, got %s", got)
		}
		deployments, err := m.Deployments(ctx)
		if err != nil || len(deployments) != 4 {
			t.Fatalf("got %+v, %v", deployments, err)
		}
		for _, d := range deployments {
			switch d.UpstreamName {
			case "gemma4:e4b-it-qat":
				if d.Present || d.ContextWindow != 32768 || d.PriceSource != PriceReference || d.NoTools || !d.NoImages {
					t.Errorf("got %+v", d)
				}
			case "my-embedder:latest":
				if d.NoTools || d.NoImages { // nobody would ask it for that
					t.Errorf("got %+v", d)
				}
			case "gpt-oss:20b":
				if !d.Present || !d.Loaded || d.ContextWindow != 32768 {
					t.Errorf("got %+v", d)
				}
			}
		}
		server.Close()
		if changed, err := m.Refresh(ctx); err != nil || !changed {
			t.Fatalf("a server that goes down must be noticed: changed=%v err=%v", changed, err)
		}
		if list, err := m.List(ctx); err != nil || list[0].Healthy || list[0].StatusDetail == "" {
			t.Errorf("got %+v, %v", list, err)
		}
	})
}

func TestConfigOwnsItsServers(t *testing.T) {
	m, ctx := newManager(t, storetest.Open(t)), t.Context()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"openai/gpt-oss-120b","max_model_len":65536},{"id":"closed-model"},{"id":"deepseek-v4.1-flash"}]}`)
	}))
	defer server.Close()
	t.Setenv("TEST_KEY", "s3cret")
	no, in := false, 0.5
	wanted := []config.Backend{{Name: "cloud", Kind: OpenAI, URL: server.URL, APIKeyEnv: "TEST_KEY", SelfHosted: &no, Models: []config.Model{{Name: "openai/gpt-oss-120b", PriceIn: &in}}}}
	for range 2 {
		if err := m.SyncConfig(ctx, wanted); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	deployments, err := m.Deployments(ctx)
	if err != nil || len(deployments) != 1 {
		t.Fatalf("only the configured model must be taken from a remote provider, got %+v, %v", deployments, err)
	}
	if d := deployments[0]; d.ContextWindow != 65536 || d.Price.V.In != 0.5 || d.PriceSource != PriceConfigured {
		t.Errorf("got %+v", d)
	}
	list, err := m.List(ctx)
	if err != nil || !list[0].Healthy || list[0].SelfHosted {
		t.Fatalf("got %+v, %v", list, err)
	}
	if err := m.Delete(ctx, "user:a", list[0].ID); !errors.Is(err, ErrManaged) {
		t.Errorf("got %v, want ErrManaged", err)
	}
	if err := m.SyncConfig(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if list, err := m.List(ctx); err != nil || len(list) != 0 {
		t.Errorf("a server that left the file must go, got %+v, %v", list, err)
	}
}

// llama.cpp serves a model without its part for images when nobody names it.
func TestServerWithoutImages(t *testing.T) {
	m, ctx := newManager(t, storetest.Open(t)), t.Context()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"gemma-4-e4b-it","architecture":{"input_modalities":["text"]}},{"id":"gemma-4-e2b-it","architecture":{"input_modalities":["text","image"]}},
			{"id":"qwen3.5-4b"},{"id":"my-model","architecture":{"input_modalities":["text","image"]}}]}`)
	}))
	defer server.Close()
	if _, err := m.Save(ctx, "user:a", "", Input{Name: "cpp", Kind: OpenAI, BaseURL: server.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	deployments, err := m.Deployments(ctx)
	if err != nil || len(deployments) != 4 {
		t.Fatalf("got %+v, %v", deployments, err)
	}
	for _, d := range deployments {
		if d.NoTools || d.NoImages != (d.UpstreamName == "gemma-4-e4b-it") {
			t.Errorf("got %+v", d)
		}
	}
	var card store.JSON[catalog.Card]
	if err := store.Scalar(ctx, m.db, &card, `SELECT card FROM models WHERE id = ?`, "local/my-model"); err != nil || !slices.Contains(card.V.Inputs, "image") || !card.V.Tools {
		t.Errorf("got %+v, %v", card.V, err)
	}
}

func TestSaveValidates(t *testing.T) {
	m := newManager(t, storetest.Open(t))
	for _, in := range []Input{
		{Name: "Bad Name", Kind: Ollama, BaseURL: "http://x"},
		{Name: "x", Kind: "other", BaseURL: "http://x"},
		{Name: "x", Kind: Ollama, BaseURL: "ftp://x"},
		{Name: "x", Kind: Ollama, BaseURL: "http://user:pass@x"},
		{Name: "x", Kind: OpenAI, BaseURL: "https://x/v1?key=abc"},
		{Name: "x", Kind: OpenAI, BaseURL: "http://x", APIs: []llm.API{"speech"}},
	} {
		if _, err := m.Save(t.Context(), "user:a", "", in); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: got %v, want ErrInvalid", in, err)
		}
	}
	for host, want := range map[string]bool{"localhost": true, "10.1.2.3": true, "gpu.internal": true, "api.example.com": false, "8.8.8.8": false} {
		if privateHost(host) != want {
			t.Errorf("privateHost(%s) = %v", host, !want)
		}
	}
}
