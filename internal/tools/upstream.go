package tools

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JosephkPaul/agent-governance/internal/config"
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
	wire    *wire // nil for a command
	err     error
	used    time.Time
}

// idle is how long an unused connection stays open.
const idle = 10 * time.Minute

// ErrUnreachable means that there is no connection to the server, so that a
// call was not made.
var ErrUnreachable = errors.New("the tool server cannot be reached")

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

// use sends a request on the connection of a principal to a server. A server
// that does not know the connection any more has refused the request without
// running it, so a new connection gets another try. Nothing else is repeated,
// because the call may have taken effect.
func (p *pool) use(principal string, s *Server, request func(*mcp.ClientSession) error) error {
	for attempt := 0; ; attempt++ {
		c, err := p.get(connKey{principal, s.ID}, s)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrUnreachable, err)
		}
		if err = request(c.session); err == nil {
			return nil
		}
		forgotten := errors.Is(err, errForgotten)
		if forgotten || errors.Is(err, mcp.ErrConnectionClosed) || c.wire != nil && c.wire.failed.Load() > 1 {
			p.closeWhere(func(_ connKey, o *conn) bool { return o == c })
		}
		if forgotten && attempt == 0 {
			continue
		}
		var network *net.OpError
		if forgotten || errors.As(err, &network) && network.Op == "dial" {
			return fmt.Errorf("%w: %w", ErrUnreachable, netguard.Cause(err))
		}
		return netguard.Cause(err)
	}
}

// get returns a connection and opens it first if necessary.
func (p *pool) get(key connKey, s *Server) (*conn, error) {
	p.mu.Lock()
	c := p.conns[key]
	if c == nil {
		c = new(conn)
		p.conns[key] = c
	}
	c.used = time.Now()
	p.mu.Unlock()
	c.once.Do(func() {
		if c.err = p.m.connect(s, c); c.err == nil {
			go func() {
				_ = c.session.Wait() // for the end of the connection, on either side
				p.forget(key, c)
			}()
		}
	})
	if c.err != nil {
		p.forget(key, c)
	}
	return c, c.err
}

func (p *pool) forget(key connKey, c *conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conns[key] == c {
		delete(p.conns, key)
	}
}

// wire carries the messages of a connection over HTTP.
type wire struct {
	token     string // the server's own credential; the one of the agent is never passed on
	inAddress bool   // the server expects it there
	next      http.RoundTripper
	failed    atomic.Int32 // requests in a row that the server did not answer properly
}

func (w *wire) RoundTrip(r *http.Request) (*http.Response, error) {
	if w.token != "" {
		r = r.Clone(r.Context())
		if w.inAddress {
			r.URL.Path, r.URL.RawPath = strings.ReplaceAll(r.URL.Path, config.TokenPlace, w.token), ""
			r.URL.RawQuery = strings.ReplaceAll(r.URL.RawQuery, config.TokenPlace, url.QueryEscape(w.token))
		} else {
			r.Header.Set("Authorization", "Bearer "+w.token)
		}
	}
	resp, err := w.next.RoundTrip(r)
	switch {
	case r.Context().Err() != nil: // the caller does not wait for the answer
	case err != nil || resp.StatusCode >= http.StatusBadRequest:
		w.failed.Add(1)
	default:
		w.failed.Store(0)
	}
	if err != nil {
		return nil, err
	}
	if r.Method == http.MethodPost && r.Header.Get("Mcp-Session-Id") != "" && forgets(resp) {
		_ = resp.Body.Close()
		return nil, errForgotten
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		resp.Body = &bounded{resp.Body, maxAnswer}
	}
	return resp, nil
}

// bounded ends an answer that would fill the memory. The MCP library reads an
// answer in one piece however long it is, and only limits events of a stream.
type bounded struct {
	io.ReadCloser
	left int64
}

const maxAnswer = mcp.DefaultMaxEventSize

func (b *bounded) Read(p []byte) (int, error) {
	if b.left <= 0 {
		return 0, fmt.Errorf("the answer is longer than %d MB", maxAnswer>>20)
	}
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), b.left)])
	b.left -= int64(n)
	return n, err
}

var (
	errForgotten = errors.New("the tool server does not know the connection any more")
	forgottenRE  = regexp.MustCompile(`(?i)session|not initialized`)
)

// forgets reports whether a server does not know the connection any more, for
// example after a restart. The MCP library recognises some of these answers,
// but not those of all versions of the official libraries, and then an agent
// would never get a new connection. The protocol asks for 404. Servers that
// follow older examples answer 400.
func forgets(resp *http.Response) bool {
	if resp.StatusCode != http.StatusBadRequest {
		return resp.StatusCode == http.StatusNotFound
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return forgottenRE.Match(body)
}

func (m *Manager) connect(s *Server, c *conn) error {
	client := mcp.NewClient(&mcp.Implementation{Name: "agentgov", Version: "1"}, &mcp.ClientOptions{
		Logger: m.log, Capabilities: &mcp.ClientCapabilities{},
	})
	var transport mcp.Transport
	if s.Transport == Stdio {
		w := m.stdio[s.Name]
		if len(w.Command) == 0 {
			return errors.New("the configuration file no longer has a command for this server")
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
			return err
		}
		http := netguard.Client(s.Internal, 0)
		c.wire = &wire{token: token, inAddress: strings.Contains(s.URL, config.TokenPlace), next: http.Transport}
		http.Transport = c.wire
		transport = &mcp.StreamableClientTransport{Endpoint: s.URL, HTTPClient: http, DisableStandaloneSSE: true}
	}
	// The connection outlives the request that opens it, so only the
	// handshake is bound by a timeout.
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(connectTimeout, cancel)
	defer timer.Stop()
	var err error
	if c.session, err = client.Connect(ctx, transport, nil); err != nil {
		cancel()
		return fmt.Errorf("connect to %s: %w", s.Name, netguard.Cause(err))
	}
	return nil
}

// Call calls a tool on behalf of a principal. Meta carries trace information.
// Whatever the server says about the call is a result, also when it is an
// error. An error means that the server did not answer.
func (m *Manager) Call(ctx context.Context, principal string, s *Server, tool string, args jsontext.Value, meta map[string]any) (*mcp.CallToolResult, error) {
	var result *mcp.CallToolResult
	err := m.pool.use(principal, s, func(session *mcp.ClientSession) (err error) {
		result, err = session.CallTool(ctx, &mcp.CallToolParams{Meta: meta, Name: tool, Arguments: args})
		return err
	})
	var answer *jsonrpc.Error
	if errors.As(err, &answer) && answer.Code != codeClosing && answer.Code != codeRejected && !errors.Is(err, ErrUnreachable) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: answer.Message}}}, nil
	}
	return result, err
}

// The MCP library uses these codes for failures of the connection. All others
// come from the server.
const (
	codeClosing  = -32004
	codeRejected = -32005
)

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
	var out []Definition
	err := m.pool.use("", s, func(session *mcp.ClientSession) error {
		out = nil
		for t, err := range session.Tools(ctx, nil) {
			if err != nil {
				return err
			}
			if len(out) == maxTools {
				return fmt.Errorf("the server offers more than %d tools", maxTools)
			}
			d, err := definitionOf(t)
			if err != nil {
				return err
			}
			out = append(out, d)
		}
		return nil
	})
	return out, err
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
