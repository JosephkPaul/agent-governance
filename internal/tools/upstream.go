package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JosephkPaul/agent-governance/internal/guard"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/netguard"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// pool keeps one connection per agent and server. Older MCP servers keep state
// in the connection, so agents must never share one.
type pool struct {
	m     *Manager
	mu    sync.Mutex
	conns map[connKey]*conn
	done  chan struct{}
}

type connKey struct{ principal, server string }

type conn struct {
	once    sync.Once
	session *mcp.ClientSession
	err     error
	used    time.Time
}

// idle is how long an unused connection stays open.
const idle = 10 * time.Minute

func newPool(m *Manager) *pool {
	p := &pool{m: m, conns: make(map[connKey]*conn), done: make(chan struct{})}
	go func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-p.done:
				return
			case now := <-tick.C:
				p.closeWhere(func(_ connKey, c *conn) bool { return now.Sub(c.used) > idle })
			}
		}
	}()
	return p
}

func (p *pool) close() {
	close(p.done)
	p.closeWhere(func(connKey, *conn) bool { return true })
}

func (p *pool) drop(serverID string) {
	p.closeWhere(func(k connKey, _ *conn) bool { return k.server == serverID })
}

func (p *pool) closeWhere(match func(connKey, *conn) bool) {
	p.mu.Lock()
	var closing []*conn
	for k, c := range p.conns {
		if match(k, c) {
			closing = append(closing, c)
			delete(p.conns, k)
		}
	}
	p.mu.Unlock()
	for _, c := range closing {
		go func() {
			// Do waits while the connection is still being made.
			c.once.Do(func() { c.err = errors.New("the connection was closed") })
			if c.session != nil {
				_ = c.session.Close()
			}
		}()
	}
}

// get returns the connection of a principal to a server and opens it first if
// necessary.
func (p *pool) get(principal string, s *Server) (*mcp.ClientSession, error) {
	key := connKey{principal, s.ID}
	p.mu.Lock()
	c := p.conns[key]
	if c == nil {
		c = new(conn)
		p.conns[key] = c
	}
	c.used = time.Now()
	p.mu.Unlock()
	c.once.Do(func() { c.session, c.err = p.m.connect(s) })
	if c.err != nil {
		p.forget(key, c)
	}
	return c.session, c.err
}

func (p *pool) forget(key connKey, c *conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conns[key] == c {
		delete(p.conns, key)
	}
}

// bearer adds the server's own credential. The token of the calling agent is
// never passed on.
type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

func (m *Manager) connect(s *Server) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "agentgov", Version: "1"}, &mcp.ClientOptions{
		Logger: m.log, Capabilities: &mcp.ClientCapabilities{},
	})
	var transport mcp.Transport
	if s.Transport == Stdio {
		w := m.stdio[s.Name]
		if len(w.Command) == 0 {
			return nil, errors.New("the configuration file no longer has a command for this server")
		}
		cmd := exec.Command(w.Command[0], w.Command[1:]...) //nolint:gosec,noctx // set in the configuration file, and runs as long as the platform
		// The command gets the variables it needs to start, not the secrets of
		// the gateway.
		for _, name := range []string{"PATH", "HOME", "USERPROFILE", "SYSTEMROOT", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP", "TMPDIR", "LANG"} {
			if v, ok := os.LookupEnv(name); ok {
				cmd.Env = append(cmd.Env, name+"="+v)
			}
		}
		for name, v := range w.Env {
			cmd.Env = append(cmd.Env, name+"="+os.Expand(v, os.Getenv))
		}
		transport = &mcp.CommandTransport{Command: cmd}
	} else {
		token, err := m.keys.Decrypt("mcp:"+s.ID, s.Credential)
		if err != nil {
			return nil, err
		}
		http := netguard.Client(s.Internal, 0)
		if token != "" {
			http.Transport = bearer{token, http.Transport}
		}
		transport = &mcp.StreamableClientTransport{Endpoint: s.URL, HTTPClient: http, DisableStandaloneSSE: true}
	}
	// The connection outlives the request that opens it, so only the
	// handshake is bound by a timeout.
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(connectTimeout, cancel)
	defer timer.Stop()
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("connect to %s: %w", s.Name, err)
	}
	return session, nil
}

// Call calls a tool on behalf of a principal. Meta carries trace information.
func (m *Manager) Call(ctx context.Context, principal string, s *Server, tool string, args jsontext.Value, meta map[string]any) (*mcp.CallToolResult, error) {
	for attempt := 0; ; attempt++ {
		session, err := m.pool.get(principal, s)
		if err != nil {
			return nil, err
		}
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Meta: meta, Name: tool, Arguments: args})
		if err == nil {
			return result, nil
		}
		gone := errors.Is(err, mcp.ErrSessionMissing) // the server refused the call without running it
		if gone || errors.Is(err, mcp.ErrConnectionClosed) {
			m.pool.closeWhere(func(k connKey, c *conn) bool { return k == connKey{principal, s.ID} && c.session == session })
		}
		if !gone || attempt > 0 {
			return nil, err
		}
	}
}

// offered is the result of asking one server for its tools.
type offered struct {
	server Server
	tools  []Definition
	err    error
}

// maxTools bounds what one server can put into the database.
const maxTools = 1000

// Refresh asks every enabled server for its tools and stores what changed. It
// reports whether anything did.
func (m *Manager) Refresh(ctx context.Context) (bool, error) {
	servers, err := m.List(ctx)
	if err != nil {
		return false, err
	}
	results := make([]offered, len(servers))
	var wg sync.WaitGroup
	for i, s := range servers {
		results[i].server = s
		if s.Enabled {
			wg.Go(func() { results[i].tools, results[i].err = m.ask(ctx, &s) })
		}
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	changed := false
	for _, r := range results {
		if !r.server.Enabled {
			continue
		}
		err := m.db.Change(ctx, func(tx *store.Tx) error {
			c, err := m.apply(ctx, tx, r)
			changed = changed || c
			return err
		})
		if err != nil {
			return changed, err
		}
	}
	return changed, nil
}

func (m *Manager) ask(ctx context.Context, s *Server) ([]Definition, error) {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	session, err := m.pool.get("", s)
	if err != nil {
		return nil, err
	}
	var out []Definition
	for t, err := range session.Tools(ctx, nil) {
		if err != nil {
			m.pool.closeWhere(func(k connKey, c *conn) bool { return c.session == session })
			return nil, err
		}
		if len(out) == maxTools {
			return nil, fmt.Errorf("the server offers more than %d tools", maxTools)
		}
		d, err := definitionOf(t)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

func definitionOf(t *mcp.Tool) (Definition, error) {
	d := Definition{Name: t.Name, Title: t.Title, Description: t.Description}
	var err error
	if d.InputSchema, err = canonical(cmp.Or[any](t.InputSchema, map[string]any{"type": "object"})); err != nil {
		return d, err
	}
	if t.OutputSchema != nil {
		if d.OutputSchema, err = canonical(t.OutputSchema); err != nil {
			return d, err
		}
	}
	if a := t.Annotations; a != nil {
		d.Annotations = &Annotations{Title: a.Title, ReadOnly: a.ReadOnlyHint, Destructive: a.DestructiveHint, Idempotent: a.IdempotentHint, OpenWorld: a.OpenWorldHint}
	}
	return d, nil
}

func canonical(v any) (jsontext.Value, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := jsontext.Value(raw)
	return out, out.Canonicalize()
}

// hash identifies a definition, including every text that a model reads.
func (d *Definition) hash() (string, error) {
	raw, err := canonical(d)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// warnings lists what a reviewer should look at.
func (d *Definition) warnings() []string {
	out := []string{}
	for _, text := range []string{d.Title, d.Description, string(d.InputSchema), string(d.OutputSchema)} {
		for _, sign := range guard.Signs(text) {
			if !slices.Contains(out, sign) {
				out = append(out, sign)
			}
		}
	}
	return out
}

func (m *Manager) apply(ctx context.Context, tx *store.Tx, r offered) (bool, error) {
	s, now := r.server, store.Now()
	healthy, detail := r.err == nil, ""
	if r.err != nil {
		detail = r.err.Error()
	}
	if _, err := tx.Exec(ctx, `UPDATE mcp_servers SET healthy = ?, status_detail = ?, checked_at = ? WHERE id = ?`, healthy, detail, now, s.ID); err != nil {
		return false, err
	}
	changed := healthy != s.Healthy
	if !healthy {
		if changed {
			return true, store.Bump(ctx, tx)
		}
		return false, nil // the last known tools stay
	}
	rows, err := store.Select[Tool](ctx, tx, `SELECT `+store.Columns[Tool]()+` FROM mcp_tools WHERE server_id = ?`, s.ID)
	if err != nil {
		return false, err
	}
	known := make(map[string]Tool)
	for _, t := range rows {
		known[t.Name] = t
	}
	first := len(rows) == 0
	seen := make(map[string]bool)
	for _, d := range r.tools {
		if seen[d.Name] || d.Name == "" || len(d.Name) > 128 {
			continue
		}
		seen[d.Name] = true
		hash, err := d.hash()
		if err != nil {
			return false, err
		}
		t, exists := known[d.Name]
		if !exists {
			t = Tool{ID: ids.New("tol"), ServerID: s.ID, Name: d.Name, Status: New, Definition: store.JSON[Definition]{V: d}, Hash: hash, FirstSeen: now}
			t.Effect, t.OpenWorld = d.claims()
			t.Warnings.V = d.warnings()
			if _, _, err := d.Compile(); err != nil {
				t.Warnings.V = append(t.Warnings.V, "invalid_schema")
			}
			t.Present, t.LastSeen, changed = true, now, true
			if first && s.ManagedBy == managedByConfig && m.stdio[s.Name].TrustTools && len(t.Warnings.V) == 0 {
				t.Status, t.DecidedBy, t.DecidedAt = Approved, "config", now
				if err := m.decided(ctx, tx, "config", t); err != nil {
					return false, err
				}
				continue
			}
			if err := store.Insert(ctx, tx, "mcp_tools", t); err != nil {
				return false, err
			}
			continue
		}
		before := t.Status + t.Hash + t.ProposedHash
		switch {
		case hash == t.Hash:
			t.Proposed.V, t.ProposedHash = nil, ""
			if t.Status == Changed {
				t.Status = Approved // the server went back to the reviewed definition
			}
		case t.Status == New:
			t.Definition.V, t.Hash, t.Warnings.V = d, hash, d.warnings()
			t.Effect, t.OpenWorld = d.claims()
		default:
			t.Proposed.V, t.ProposedHash, t.Warnings.V = &d, hash, d.warnings()
			if t.Status == Approved {
				t.Status = Changed
			}
		}
		if t.Present && before == t.Status+t.Hash+t.ProposedHash {
			continue
		}
		t.Present, t.LastSeen, changed = true, now, true
		if err := store.Upsert(ctx, tx, "mcp_tools", "id", t); err != nil {
			return false, err
		}
	}
	for _, t := range rows {
		if t.Present && !seen[t.Name] {
			changed = true
			if _, err := tx.Exec(ctx, `UPDATE mcp_tools SET present = FALSE WHERE id = ?`, t.ID); err != nil {
				return false, err
			}
		}
	}
	if changed {
		return true, store.Bump(ctx, tx)
	}
	return false, nil
}
