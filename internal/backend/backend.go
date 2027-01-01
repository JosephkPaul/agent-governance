// Package backend manages the servers that run models: which ones exist, which
// models each one offers, and whether it is healthy.
package backend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/netguard"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Kinds of server. OpenAI stands for every server with the OpenAI-compatible
// API: vLLM, SGLang, llama.cpp, LM Studio, and hosted providers.
const (
	Ollama = "ollama"
	OpenAI = "openai"
)

const (
	managedByConfig = "config"
	managedByAPI    = "api"
)

// Errors that callers turn into client errors.
var (
	ErrInvalid = errors.New("invalid model server")
	ErrManaged = errors.New("this server is defined in the configuration file")
)

// Backend is a server that runs models.
type Backend struct {
	ID             string                              `db:"id" json:"id"`
	Name           string                              `db:"name" json:"name"`
	Kind           string                              `db:"kind" json:"kind"`
	BaseURL        string                              `db:"base_url" json:"base_url"`
	Credential     string                              `db:"credential" json:"-"`
	ManagedBy      string                              `db:"managed_by" json:"managed_by"`
	SelfHosted     bool                                `db:"self_hosted" json:"self_hosted"`
	Enabled        bool                                `db:"enabled" json:"enabled"`
	MaxConcurrency int64                               `db:"max_concurrency" json:"max_concurrency"`
	APIs           store.JSON[[]llm.API]               `db:"apis" json:"apis"`
	Overrides      store.JSON[map[string]config.Model] `db:"overrides" json:"-"`
	Healthy        bool                                `db:"healthy" json:"healthy"`
	StatusDetail   string                              `db:"status_detail" json:"status_detail"`
	CheckedAt      store.Time                          `db:"checked_at" json:"checked_at,omitzero"`
	CreatedAt      store.Time                          `db:"created_at" json:"created_at"`
}

// Supports reports whether the server offers an API.
func (b *Backend) Supports(api llm.API) bool {
	return len(b.APIs.V) == 0 || slices.Contains(b.APIs.V, api)
}

// Where a deployment's price comes from.
const (
	PriceConfigured = "configured"
	PriceReference  = "reference" // the median market price of the model
	PriceNone       = "none"
)

// Deployment is a model on a server.
type Deployment struct {
	ID            string                    `db:"id" json:"id"`
	BackendID     string                    `db:"backend_id" json:"backend_id"`
	UpstreamName  string                    `db:"upstream_name" json:"upstream_name"`
	ModelID       string                    `db:"model_id" json:"model_id"`
	ContextWindow int64                     `db:"context_window" json:"context_window"`
	NoTools       bool                      `db:"no_tools" json:"no_tools"`   // the model can call tools, but not on this server
	NoImages      bool                      `db:"no_images" json:"no_images"` // the same for images
	Price         store.JSON[catalog.Price] `db:"price" json:"price"`
	PriceSource   string                    `db:"price_source" json:"price_source"`
	Present       bool                      `db:"present" json:"present"`
	Loaded        bool                      `db:"loaded" json:"loaded"`
	CreatedAt     store.Time                `db:"created_at" json:"created_at"`
	UpdatedAt     store.Time                `db:"updated_at" json:"updated_at"`
}

// Manager keeps the list of servers and deployments up to date.
type Manager struct {
	db              *store.DB
	keys            *secrets.Keyring
	inside, outside *http.Client
	log             *slog.Logger

	mu      sync.Mutex
	windows map[string]int64 // of Ollama servers, by backend ID
}

// NewManager returns a manager.
func NewManager(db *store.DB, keys *secrets.Keyring, log *slog.Logger) *Manager {
	return &Manager{db: db, keys: keys, log: log, inside: netguard.Client(true, 0), outside: netguard.Client(false, 0), windows: make(map[string]int64)}
}

// List returns every server.
func (m *Manager) List(ctx context.Context) ([]Backend, error) { return list(ctx, m.db) }

func list(ctx context.Context, q store.Queryer) ([]Backend, error) {
	return store.Select[Backend](ctx, q, `SELECT `+store.Columns[Backend]()+` FROM backends ORDER BY name`)
}

// Deployments returns every model on every server.
func (m *Manager) Deployments(ctx context.Context) ([]Deployment, error) {
	return store.Select[Deployment](ctx, m.db, `SELECT `+store.Columns[Deployment]()+` FROM deployments ORDER BY backend_id, upstream_name`)
}

// APIKey decrypts the credential of a server.
func (m *Manager) APIKey(b *Backend) (string, error) {
	return m.keys.Decrypt("backend:"+b.ID, b.Credential)
}

// Input describes a server to add or change.
type Input struct {
	Name           string    `json:"name"`
	Kind           string    `json:"kind"`
	BaseURL        string    `json:"base_url"`
	APIKey         *string   `json:"api_key"` // nil keeps the stored key
	SelfHosted     *bool     `json:"self_hosted"`
	Enabled        bool      `json:"enabled"`
	MaxConcurrency int64     `json:"max_concurrency"`
	APIs           []llm.API `json:"apis"`
}

// Save adds a server, or changes the one with the given ID.
func (m *Manager) Save(ctx context.Context, actor, id string, in Input) (Backend, error) {
	var b Backend
	err := m.db.Change(ctx, func(tx *store.Tx) error {
		if id == "" {
			b = Backend{ID: ids.New("bck"), ManagedBy: managedByAPI, CreatedAt: store.Now()}
		} else {
			var err error
			if b, err = store.Get[Backend](ctx, tx, `SELECT `+store.Columns[Backend]()+` FROM backends WHERE id = ?`, id); err != nil {
				return err
			}
			if b.ManagedBy == managedByConfig {
				return ErrManaged
			}
		}
		if err := m.apply(&b, in); err != nil {
			return err
		}
		var taken int
		if err := store.Scalar(ctx, tx, &taken, `SELECT COUNT(*) FROM backends WHERE name = ? AND id <> ?`, b.Name, b.ID); err != nil {
			return err
		}
		if taken > 0 {
			return fmt.Errorf("%w: the name %q is already in use", ErrInvalid, b.Name)
		}
		return m.store(ctx, tx, actor, b)
	})
	return b, err
}

func (m *Manager) apply(b *Backend, in Input) error {
	in.BaseURL = strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
	in.BaseURL = strings.TrimSuffix(in.BaseURL, "/v1")
	u, err := url.Parse(in.BaseURL)
	switch {
	case !config.ValidName(in.Name):
		return fmt.Errorf("%w: use lower-case letters, digits, and dashes in the name", ErrInvalid)
	case in.Kind != Ollama && in.Kind != OpenAI:
		return fmt.Errorf("%w: kind must be %q or %q", ErrInvalid, Ollama, OpenAI)
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "":
		return fmt.Errorf("%w: enter an http(s) URL without credentials and parameters", ErrInvalid)
	case in.MaxConcurrency < 0:
		return fmt.Errorf("%w: max_concurrency must not be negative", ErrInvalid)
	}
	for _, api := range in.APIs {
		if !slices.Contains(llm.APIs, api) {
			return fmt.Errorf("%w: there is no request format %q, only %v", ErrInvalid, api, llm.APIs)
		}
	}
	if in.BaseURL != b.BaseURL && in.APIKey == nil {
		b.Credential = "" // a stored key must not go to a new address unseen
	}
	b.Name, b.Kind, b.BaseURL, b.Enabled, b.MaxConcurrency, b.APIs.V = in.Name, in.Kind, in.BaseURL, in.Enabled, in.MaxConcurrency, in.APIs
	if in.SelfHosted != nil {
		b.SelfHosted = *in.SelfHosted
	} else {
		b.SelfHosted = privateHost(u.Hostname())
	}
	if in.APIKey != nil {
		b.Credential = m.keys.Encrypt("backend:"+b.ID, *in.APIKey)
	}
	return nil
}

// privateHost guesses whether a host belongs to the organisation: local names
// and private addresses do.
func privateHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	return !strings.Contains(host, ".") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal")
}

// inside reports whether the server may be on a private address. A public name
// that suddenly resolves to one is refused.
func (b *Backend) inside() bool {
	u, err := url.Parse(b.BaseURL)
	return err == nil && (b.SelfHosted || privateHost(u.Hostname()))
}

func (m *Manager) store(ctx context.Context, tx *store.Tx, actor string, b Backend) error {
	if err := store.Upsert(ctx, tx, "backends", "id", b); err != nil {
		return err
	}
	if err := store.Bump(ctx, tx); err != nil {
		return err
	}
	return audit.Write(ctx, tx, audit.Event{Kind: "backend.save", Actor: actor, Resource: "backend:" + b.Name, Detail: map[string]any{
		"kind": b.Kind, "url": b.BaseURL, "self_hosted": b.SelfHosted, "enabled": b.Enabled,
	}})
}

// Delete removes a server and its deployments.
func (m *Manager) Delete(ctx context.Context, actor, id string) error {
	return m.db.Change(ctx, func(tx *store.Tx) error {
		b, err := store.Get[Backend](ctx, tx, `SELECT `+store.Columns[Backend]()+` FROM backends WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if b.ManagedBy == managedByConfig {
			return ErrManaged
		}
		return m.remove(ctx, tx, actor, b)
	})
}

func (m *Manager) remove(ctx context.Context, tx *store.Tx, actor string, b Backend) error {
	if _, err := tx.Exec(ctx, `DELETE FROM backends WHERE id = ?`, b.ID); err != nil {
		return err
	}
	if err := store.Bump(ctx, tx); err != nil {
		return err
	}
	return audit.Write(ctx, tx, audit.Event{Kind: "backend.delete", Actor: actor, Resource: "backend:" + b.Name})
}

// SyncConfig makes the servers from the configuration file match the file.
func (m *Manager) SyncConfig(ctx context.Context, wanted []config.Backend) error {
	return m.db.Change(ctx, func(tx *store.Tx) error {
		existing, err := list(ctx, tx)
		if err != nil {
			return err
		}
		byName := make(map[string]Backend)
		for _, b := range existing {
			byName[b.Name] = b
		}
		for _, w := range wanted {
			b, known := byName[w.Name]
			delete(byName, w.Name)
			if known && b.ManagedBy != managedByConfig {
				return fmt.Errorf("%w: %q is in the configuration file and was also added in the dashboard; remove one of them", ErrInvalid, w.Name)
			}
			before := b
			if !known {
				b = Backend{ID: ids.New("bck"), ManagedBy: managedByConfig, CreatedAt: store.Now()}
			}
			key := os.Getenv(w.APIKeyEnv)
			if w.APIKeyEnv != "" && key == "" {
				return fmt.Errorf("%w: backend %q: the variable %s is not set", ErrInvalid, w.Name, w.APIKeyEnv)
			}
			old, _ := m.APIKey(&b)
			in := Input{Name: w.Name, Kind: w.Kind, BaseURL: w.URL, SelfHosted: w.SelfHosted, Enabled: true, MaxConcurrency: w.MaxConcurrency}
			for _, api := range w.APIs {
				in.APIs = append(in.APIs, llm.API(api))
			}
			if key != old || b.BaseURL != "" && b.Credential != "" && in.BaseURL != b.BaseURL {
				in.APIKey = &key
			}
			if err := m.apply(&b, in); err != nil {
				return err
			}
			b.Overrides.V = make(map[string]config.Model, len(w.Models))
			for _, model := range w.Models {
				b.Overrides.V[model.Name] = model
			}
			if known && equal(before, b) {
				continue
			}
			if err := m.store(ctx, tx, "config", b); err != nil {
				return err
			}
		}
		for _, b := range byName {
			if b.ManagedBy == managedByConfig {
				if err := m.remove(ctx, tx, "config", b); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func equal(a, b Backend) bool {
	ao, _ := a.Overrides.Value()
	bo, _ := b.Overrides.Value()
	return a.Kind == b.Kind && a.BaseURL == b.BaseURL && a.Credential == b.Credential && a.SelfHosted == b.SelfHosted &&
		a.Enabled == b.Enabled && a.MaxConcurrency == b.MaxConcurrency && slices.Equal(a.APIs.V, b.APIs.V) && ao == bo
}
