package backend

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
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
				if d.Present || d.ContextWindow != 32768 || d.PriceSource != PriceReference {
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

func TestSaveValidates(t *testing.T) {
	m := newManager(t, storetest.Open(t))
	for _, in := range []Input{
		{Name: "Bad Name", Kind: Ollama, BaseURL: "http://x"},
		{Name: "x", Kind: "other", BaseURL: "http://x"},
		{Name: "x", Kind: Ollama, BaseURL: "ftp://x"},
		{Name: "x", Kind: Ollama, BaseURL: "http://user:pass@x"},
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
