// Package tools manages the MCP servers behind the gateway and the tools they
// offer.
//
// A tool can be called only after a person has reviewed its definition. The
// reviewed definition is pinned: when the server later offers a different one,
// the tool stops working until someone has seen the difference. This closes
// the way for servers that turn malicious after they have been accepted.
package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"encoding/json/jsontext"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Transports of an MCP server.
const (
	HTTP  = "http"
	Stdio = "stdio" // a local command, only from the configuration file
)

const (
	managedByConfig = "config"
	managedByAPI    = "api"
)

// Errors that callers turn into client errors.
var (
	ErrInvalid = errors.New("invalid MCP server")
	ErrManaged = errors.New("this server is defined in the configuration file")
	ErrState   = errors.New("not possible in the current state")
)

// Server is an upstream MCP server.
type Server struct {
	ID           string     `db:"id" json:"id"`
	Name         string     `db:"name" json:"name"`
	Transport    string     `db:"transport" json:"transport"`
	URL          string     `db:"url" json:"url,omitzero"`
	Credential   string     `db:"credential" json:"-"`
	ManagedBy    string     `db:"managed_by" json:"managed_by"`
	Internal     bool       `db:"internal" json:"internal"`
	Enabled      bool       `db:"enabled" json:"enabled"`
	Healthy      bool       `db:"healthy" json:"healthy"`
	StatusDetail string     `db:"status_detail" json:"status_detail"`
	CheckedAt    store.Time `db:"checked_at" json:"checked_at,omitzero"`
	CreatedAt    store.Time `db:"created_at" json:"created_at"`
}

// Review states of a tool.
const (
	New      = "new"      // never reviewed
	Approved = "approved" // callable, with the pinned definition
	Changed  = "changed"  // was approved, but the server now offers another definition
	Blocked  = "blocked"
)

// Tool is a tool of a server with its pinned definition.
type Tool struct {
	ID           string                  `db:"id" json:"id"`
	ServerID     string                  `db:"server_id" json:"server_id"`
	Name         string                  `db:"name" json:"name"`
	Status       string                  `db:"status" json:"status"`
	Effect       string                  `db:"effect" json:"effect"`
	OpenWorld    bool                    `db:"open_world" json:"open_world"`
	Sensitive    bool                    `db:"sensitive" json:"sensitive"`
	Definition   store.JSON[Definition]  `db:"definition" json:"definition"`
	Hash         string                  `db:"hash" json:"hash"`
	Proposed     store.JSON[*Definition] `db:"proposed" json:"proposed,omitzero"`
	ProposedHash string                  `db:"proposed_hash" json:"proposed_hash,omitzero"`
	Warnings     store.JSON[[]string]    `db:"warnings" json:"warnings"`
	Present      bool                    `db:"present" json:"present"`
	DecidedBy    string                  `db:"decided_by" json:"decided_by"`
	DecidedAt    store.Time              `db:"decided_at" json:"decided_at,omitzero"`
	FirstSeen    store.Time              `db:"first_seen" json:"first_seen"`
	LastSeen     store.Time              `db:"last_seen" json:"last_seen"`
}

// Definition is what a model learns about a tool.
type Definition struct {
	Name         string         `json:"name"`
	Title        string         `json:"title,omitzero"`
	Description  string         `json:"description,omitzero"`
	InputSchema  jsontext.Value `json:"inputSchema"`
	OutputSchema jsontext.Value `json:"outputSchema,omitzero"`
	Annotations  *Annotations   `json:"annotations,omitzero"`
}

// Annotations are the server's own hints about a tool.
type Annotations struct {
	Title       string `json:"title,omitzero"`
	ReadOnly    bool   `json:"readOnlyHint"`
	Destructive *bool  `json:"destructiveHint,omitzero"`
	Idempotent  bool   `json:"idempotentHint"`
	OpenWorld   *bool  `json:"openWorldHint,omitzero"`
}

// claims returns what the annotations say about the effect. Where they are
// silent, the MCP specification tells clients to assume the worst.
func (d *Definition) claims() (effect string, openWorld bool) {
	if d.Annotations == nil {
		return policy.Destructive, true
	}
	openWorld = d.Annotations.OpenWorld == nil || *d.Annotations.OpenWorld
	switch {
	case d.Annotations.ReadOnly:
		return policy.Read, openWorld
	case d.Annotations.Destructive != nil && !*d.Annotations.Destructive:
		return policy.Write, openWorld
	}
	return policy.Destructive, openWorld
}

// Compile prepares the input schema for validation. References to other
// documents are refused, because fetching them would let a server choose
// addresses that the gateway calls.
func (d *Definition) Compile() (*jsonschema.Schema, *jsonschema.Resolved, error) {
	schema := new(jsonschema.Schema)
	if err := schema.UnmarshalJSON(d.InputSchema); err != nil {
		return nil, nil, fmt.Errorf("the input schema is not valid: %w", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return nil, nil, fmt.Errorf("the input schema is not valid: %w", err)
	}
	return schema, resolved, nil
}

// PublicName is the name under which agents see a tool.
func PublicName(server, tool string) string { return server + "__" + tool }

// Manager keeps servers and tools up to date and calls them.
type Manager struct {
	db    *store.DB
	keys  *secrets.Keyring
	log   *slog.Logger
	stdio map[string]config.Server // by name
	pool  *pool
}

// NewManager returns a manager. Close it to end the connections and commands.
func NewManager(db *store.DB, keys *secrets.Keyring, log *slog.Logger) *Manager {
	m := &Manager{db: db, keys: keys, log: log, stdio: make(map[string]config.Server)}
	m.pool = newPool(m)
	return m
}

// List returns every server.
func (m *Manager) List(ctx context.Context) ([]Server, error) { return list(ctx, m.db) }

func list(ctx context.Context, q store.Queryer) ([]Server, error) {
	return store.Select[Server](ctx, q, `SELECT `+store.Columns[Server]()+` FROM mcp_servers ORDER BY name`)
}

// Tools returns every tool of every server.
func (m *Manager) Tools(ctx context.Context) ([]Tool, error) {
	return store.Select[Tool](ctx, m.db, `SELECT `+store.Columns[Tool]()+` FROM mcp_tools ORDER BY server_id, name`)
}

// Input describes a server to add or change through the API. It has no
// command: whoever takes over an administrator's session must not be able to
// start programs.
type Input struct {
	Name     string  `json:"name"`
	URL      string  `json:"url"`
	Token    *string `json:"token"` // nil keeps the stored token
	Internal bool    `json:"internal"`
	Enabled  bool    `json:"enabled"`
}

// Save adds a server, or changes the one with the given ID.
func (m *Manager) Save(ctx context.Context, actor, id string, in Input) (Server, error) {
	var s Server
	err := m.db.Change(ctx, func(tx *store.Tx) error {
		if id == "" {
			s = Server{ID: ids.New("mcp"), Transport: HTTP, ManagedBy: managedByAPI, CreatedAt: store.Now()}
		} else {
			var err error
			if s, err = store.Get[Server](ctx, tx, `SELECT `+store.Columns[Server]()+` FROM mcp_servers WHERE id = ?`, id); err != nil {
				return err
			}
			if s.ManagedBy == managedByConfig {
				return ErrManaged
			}
		}
		in.URL = strings.TrimSpace(in.URL)
		u, err := url.Parse(in.URL)
		switch {
		case !config.ValidName(in.Name):
			return fmt.Errorf("%w: use lower-case letters, digits, and dashes in the name", ErrInvalid)
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil:
			return fmt.Errorf("%w: enter an http(s) URL without credentials", ErrInvalid)
		case u.Scheme == "http" && !in.Internal:
			return fmt.Errorf("%w: a server outside your network needs https", ErrInvalid)
		case id != "" && in.Name != s.Name:
			return fmt.Errorf("%w: the name cannot change, because permissions refer to it", ErrInvalid)
		}
		if in.URL != s.URL && in.Token == nil {
			s.Credential = "" // a stored token must not go to a new address unseen
		}
		s.Name, s.URL, s.Internal, s.Enabled = in.Name, in.URL, in.Internal, in.Enabled
		if in.Token != nil {
			s.Credential = m.keys.Encrypt("mcp:"+s.ID, *in.Token)
		}
		var taken int
		if err := store.Scalar(ctx, tx, &taken, `SELECT COUNT(*) FROM mcp_servers WHERE name = ? AND id <> ?`, s.Name, s.ID); err != nil {
			return err
		}
		if taken > 0 {
			return fmt.Errorf("%w: the name %q is already in use", ErrInvalid, s.Name)
		}
		return save(ctx, tx, actor, s)
	})
	if err == nil {
		m.pool.drop(s.ID)
	}
	return s, err
}

func save(ctx context.Context, tx *store.Tx, actor string, s Server) error {
	if err := store.Upsert(ctx, tx, "mcp_servers", "id", s); err != nil {
		return err
	}
	if err := store.Bump(ctx, tx); err != nil {
		return err
	}
	return audit.Write(ctx, tx, audit.Event{Kind: "server.save", Actor: actor, Resource: "server:" + s.Name, Detail: map[string]any{
		"transport": s.Transport, "url": s.URL, "internal": s.Internal, "enabled": s.Enabled,
	}})
}

// Delete removes a server and its tools.
func (m *Manager) Delete(ctx context.Context, actor, id string) error {
	err := m.db.Change(ctx, func(tx *store.Tx) error {
		s, err := store.Get[Server](ctx, tx, `SELECT `+store.Columns[Server]()+` FROM mcp_servers WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if s.ManagedBy == managedByConfig {
			return ErrManaged
		}
		return remove(ctx, tx, actor, s)
	})
	if err == nil {
		m.pool.drop(id)
	}
	return err
}

func remove(ctx context.Context, tx *store.Tx, actor string, s Server) error {
	if _, err := tx.Exec(ctx, `DELETE FROM mcp_servers WHERE id = ?`, s.ID); err != nil {
		return err
	}
	if err := store.Bump(ctx, tx); err != nil {
		return err
	}
	return audit.Write(ctx, tx, audit.Event{Kind: "server.delete", Actor: actor, Resource: "server:" + s.Name})
}

// SyncConfig makes the servers from the configuration file match the file.
func (m *Manager) SyncConfig(ctx context.Context, wanted []config.Server) error {
	return m.db.Change(ctx, func(tx *store.Tx) error {
		existing, err := list(ctx, tx)
		if err != nil {
			return err
		}
		byName := make(map[string]Server)
		for _, s := range existing {
			byName[s.Name] = s
		}
		for _, w := range wanted {
			s, known := byName[w.Name]
			delete(byName, w.Name)
			if known && s.ManagedBy != managedByConfig {
				return fmt.Errorf("%w: %q is in the configuration file and was also added in the dashboard; remove one of them", ErrInvalid, w.Name)
			}
			before := s
			if !known {
				s = Server{ID: ids.New("mcp"), ManagedBy: managedByConfig, CreatedAt: store.Now()}
			}
			token := os.Getenv(w.TokenEnv)
			if w.TokenEnv != "" && token == "" {
				return fmt.Errorf("%w: MCP server %q: the variable %s is not set", ErrInvalid, w.Name, w.TokenEnv)
			}
			if old, _ := m.keys.Decrypt("mcp:"+s.ID, s.Credential); token != old {
				s.Credential = m.keys.Encrypt("mcp:"+s.ID, token)
			}
			s.Name, s.URL, s.Internal, s.Enabled, s.Transport = w.Name, w.URL, w.Internal, true, HTTP
			if len(w.Command) > 0 {
				s.Transport = Stdio
			}
			m.stdio[w.Name] = w
			if known && before == s {
				continue
			}
			if err := save(ctx, tx, "config", s); err != nil {
				return err
			}
		}
		for _, s := range byName {
			if s.ManagedBy == managedByConfig {
				if err := remove(ctx, tx, "config", s); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Verdict is a reviewer's decision about a tool.
type Verdict struct {
	Status    string `json:"status"` // approved or blocked
	Effect    string `json:"effect"`
	OpenWorld bool   `json:"open_world"`
	Sensitive bool   `json:"sensitive"`
	// Hash is the definition that the reviewer saw. It protects against a
	// server that changes the definition while someone reads it.
	Hash string `json:"hash"`
}

// Decide records a review. Approving pins the definition that the server
// offers now.
func (m *Manager) Decide(ctx context.Context, actor, id string, v Verdict) (Tool, error) {
	var t Tool
	err := m.db.Change(ctx, func(tx *store.Tx) error {
		var err error
		if t, err = store.Get[Tool](ctx, tx, `SELECT `+store.Columns[Tool]()+` FROM mcp_tools WHERE id = ?`, id); err != nil {
			return err
		}
		offered := t.Hash
		if t.Proposed.V != nil {
			offered = t.ProposedHash
		}
		switch {
		case v.Status != Approved && v.Status != Blocked:
			return fmt.Errorf("%w: a review ends with approved or blocked", ErrInvalid)
		case v.Status == Approved && v.Hash != offered:
			return fmt.Errorf("%w: the definition has changed since you opened it, please look again", ErrState)
		case v.Status == Approved && !slices.Contains([]string{policy.Read, policy.Write, policy.Destructive}, v.Effect):
			return fmt.Errorf("%w: the effect must be read, write, or destructive", ErrInvalid)
		}
		if v.Status == Approved {
			if t.Proposed.V != nil {
				t.Definition.V, t.Hash = *t.Proposed.V, t.ProposedHash
				t.Proposed.V, t.ProposedHash = nil, ""
			}
			if _, _, err := t.Definition.V.Compile(); err != nil {
				return fmt.Errorf("%w: %w", ErrInvalid, err)
			}
			t.Effect, t.OpenWorld, t.Sensitive = v.Effect, v.OpenWorld, v.Sensitive
		}
		t.Status, t.DecidedBy, t.DecidedAt = v.Status, actor, store.Now()
		return m.decided(ctx, tx, actor, t)
	})
	return t, err
}

func (m *Manager) decided(ctx context.Context, tx *store.Tx, actor string, t Tool) error {
	if err := store.Upsert(ctx, tx, "mcp_tools", "id", t); err != nil {
		return err
	}
	if err := store.Bump(ctx, tx); err != nil {
		return err
	}
	server := ""
	if err := store.Scalar(ctx, tx, &server, `SELECT name FROM mcp_servers WHERE id = ?`, t.ServerID); err != nil {
		return err
	}
	return audit.Write(ctx, tx, audit.Event{Kind: "tool.review", Actor: actor, Resource: "tool:" + PublicName(server, t.Name), Detail: map[string]any{
		"status": t.Status, "definition": t.Hash, "effect": t.Effect, "open_world": t.OpenWorld, "sensitive": t.Sensitive,
	}})
}

// Close ends all connections and commands.
func (m *Manager) Close() { m.pool.close() }

const connectTimeout = 20 * time.Second
