// Package mcpgw is the endpoint through which agents reach tools. It offers
// the tools of all reviewed MCP servers as one server and checks every call:
// whether the agent may use the tool, whether the arguments fit, what the
// policy says, and whether a person has to agree. Tool servers never see the
// credential of an agent, and agents never see the credential of a tool server.
package mcpgw

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/guard"
	"github.com/JosephkPaul/agent-governance/internal/metrics"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tools"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

// Services are the parts of the platform that the gateway works with.
type Services struct {
	Config  config.Config
	DB      *store.DB
	Keys    *secrets.Keyring
	Rules   *control.Watcher
	Gate    *access.Gate
	Audit   *audit.Log
	Tools   *tools.Manager
	Metrics *metrics.Metrics
	Log     *slog.Logger
	// Export receives every span, for forwarding to another collector. It must
	// not block. Nil switches it off.
	Export func([]trace.Span)
}

// Gateway serves the tools.
type Gateway struct {
	Services
	guard   *guard.Guard
	origins *http.CrossOriginProtection
	// patience is how long a call waits for a person to decide before the
	// agent is told to try again later.
	patience time.Duration
	// heartbeat is the time between signs of life while a call runs. It is
	// shorter than the usual idle limit of proxies.
	heartbeat time.Duration
}

// New returns a gateway.
func New(s Services) (*Gateway, error) {
	g := &Gateway{Services: s, guard: guard.New(s.Keys, s.Config.Guard), origins: http.NewCrossOriginProtection(), patience: 25 * time.Second, heartbeat: 15 * time.Second}
	for _, origin := range s.Config.Gateway.Origins {
		if err := g.origins.AddTrustedOrigin(origin); err != nil {
			return nil, err
		}
	}
	return g, nil
}

// Register adds the endpoints for agents. The second one offers two tools that
// find and call all others, for agents that may use so many that their
// descriptions would fill the context window.
func (g *Gateway) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /mcp", g.serve((*call).listed, (*call).callTool))
	mux.HandleFunc("POST /mcp/search", g.serve((*call).listedForSearch, (*call).callThroughSearch))
	mux.HandleFunc("GET /.well-known/oauth-protected-resource", g.resource)
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/{path...}", g.resource)
}

type (
	lister func(*call) []listedTool
	caller func(*call, context.Context) (*result, *rpcError)
)

func (g *Gateway) serve(list lister, run caller) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := g.origins.Check(r); err != nil {
			g.refuse(w, access.Refuse(http.StatusForbidden, "origin_not_allowed", "Requests from this web page are not allowed."))
			return
		}
		ctx, who, done, err := g.Gate.Admit(r.Context(), access.Credential(r))
		if err != nil {
			g.refuse(w, err)
			return
		}
		defer done()
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, g.Config.Gateway.MaxBodyMB<<20))
		if err != nil {
			g.refuse(w, access.Refuse(http.StatusRequestEntityTooLarge, "request_too_large", "The request could not be read or is larger than %d MB.", g.Config.Gateway.MaxBodyMB))
			return
		}
		req, problem := read(r.Header, body)
		if problem == nil && len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted) // a notification
			return
		}
		answer := newAnswer(w, r, req, g.heartbeat)
		c := &call{Gateway: g, req: req, caller: who, agent: who.Agent, rules: who.Rules, header: r.Header, started: time.Now()}
		var value any
		if problem == nil {
			value, problem = c.handle(ctx, list, run)
		}
		answer.send(value, problem)
	}
}

// handle runs a method of the protocol.
func (c *call) handle(ctx context.Context, list lister, run caller) (value any, problem *rpcError) {
	defer func() {
		if p := recover(); p != nil {
			c.Log.Error("a tool request failed", "panic", p, "stack", string(debug.Stack()))
			value, problem = nil, fail(http.StatusInternalServerError, codeFailed, "The gateway could not process the request.")
		}
	}()
	complete := ""
	if c.req.modern {
		complete = "complete"
	}
	switch method := c.req.Method; {
	case method == "tools/list":
		out := map[string]any{"tools": list(c)}
		if c.req.modern {
			// Every agent has its own list, so no proxy may keep it.
			out["resultType"], out["ttlMs"], out["cacheScope"] = complete, 60_000, "private"
		}
		return out, nil
	case method == "tools/call":
		res, problem := run(c, ctx)
		if problem != nil {
			return nil, problem
		}
		if res.Type == "" {
			res.Type = complete
		}
		return res, nil
	case method == "server/discover" && c.req.modern:
		return map[string]any{
			"resultType": complete, "supportedVersions": append([]string{current}, earlier...), "capabilities": capabilities, "instructions": instructions,
			"_meta": map[string]any{"io.modelcontextprotocol/serverInfo": identity}, "ttlMs": 3_600_000, "cacheScope": "private",
		}, nil
	case method == "initialize" && !c.req.modern:
		version := earlier[0]
		for _, v := range earlier {
			if v == c.req.Version {
				version = v
			}
		}
		return map[string]any{"protocolVersion": version, "capabilities": capabilities, "serverInfo": identity, "instructions": instructions}, nil
	case method == "ping" && !c.req.modern:
		return map[string]any{}, nil
	default:
		return nil, fail(http.StatusNotFound, codeMethod, "The method %q does not exist here.", method)
	}
}

var (
	capabilities = map[string]any{"tools": map[string]any{}}
	identity     = map[string]any{"name": "agent-governance", "title": "Agent Governance tool gateway", "version": "1"}
)

const instructions = "All tools of your organisation that this agent may use. Calls are checked and recorded. When a call needs the approval of a person, " +
	"wait for it and then call the same tool again with exactly the same arguments."

// refuse answers a request that was turned away before it was read.
func (g *Gateway) refuse(w http.ResponseWriter, err error) {
	var r *access.Refusal
	if !errors.As(err, &r) {
		g.Log.Error("a tool request failed", "error", err)
		r = access.Refuse(http.StatusInternalServerError, "internal_error", "The gateway could not process the request.")
	}
	g.Metrics.Refusals.WithLabelValues(r.Code).Inc()
	if r.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(r.RetryAfter.Seconds()))))
	}
	if r.Status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+g.Config.Gateway.PublicURL+`/.well-known/oauth-protected-resource/mcp"`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(r.Status)
	_ = json.MarshalWrite(w, reply{JSONRPC: "2.0", ID: jsontext.Value("null"), Error: &rpcError{Code: r.Status, Message: r.Message, Data: map[string]any{"code": r.Code}}})
}

// resource describes the endpoint to clients that look for the place where
// they can get an access token (RFC 9728).
func (g *Gateway) resource(w http.ResponseWriter, r *http.Request) {
	path := r.PathValue("path")
	if path == "" {
		path = "mcp"
	}
	if path != "mcp" && path != "mcp/search" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, map[string]any{
		"resource": g.Config.Gateway.PublicURL + "/" + path, "authorization_servers": []string{g.Config.Gateway.PublicURL},
		"bearer_methods_supported": []string{"header"}, "resource_name": identity["title"],
	})
}

type reply struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      jsontext.Value `json:"id"`
	Result  any            `json:"result,omitzero"`
	Error   *rpcError      `json:"error,omitzero"`
}

// answer writes the response to one request. When a call takes long, the
// response becomes an event stream whose comments keep the connection open.
type answer struct {
	req   *request
	w     http.ResponseWriter
	pause time.Duration
	mu    sync.Mutex
	timer *time.Timer
	live  bool // the event stream has begun
	over  bool
}

func newAnswer(w http.ResponseWriter, r *http.Request, req *request, pause time.Duration) *answer {
	a := &answer{w: w, req: req, pause: pause}
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		a.mu.Lock()
		a.timer = time.AfterFunc(pause, a.beat)
		a.mu.Unlock()
	}
	return a
}

func (a *answer) beat() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.over {
		return
	}
	if !a.live {
		a.live = true
		a.w.Header().Set("Content-Type", "text/event-stream")
		a.w.Header().Set("Cache-Control", "no-cache")
		a.w.Header().Set("X-Accel-Buffering", "no")
		a.w.WriteHeader(http.StatusOK)
	}
	_, _ = io.WriteString(a.w, ": working\n\n")
	_ = http.NewResponseController(a.w).Flush()
	a.timer.Reset(a.pause)
}

func (a *answer) send(result any, problem *rpcError) {
	out := reply{JSONRPC: "2.0", ID: a.req.ID, Result: result, Error: problem}
	if len(out.ID) == 0 {
		out.ID = jsontext.Value("null")
	}
	if problem != nil {
		out.Result = nil
	}
	body, err := json.Marshal(out, json.Deterministic(true))
	if err != nil {
		problem = fail(http.StatusInternalServerError, codeFailed, "The result cannot be represented as JSON.")
		body, _ = json.Marshal(reply{JSONRPC: "2.0", ID: out.ID, Error: problem})
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.over = true
	if a.timer != nil {
		a.timer.Stop()
	}
	if a.live {
		_, _ = io.WriteString(a.w, "event: message\ndata: "+string(body)+"\n\n")
		return
	}
	status := http.StatusOK
	// Earlier revisions answer every request that could be read with 200.
	if problem != nil && (a.req.modern || problem.Code == codeParse || problem.Code == codeRequest) {
		status = problem.status
	}
	a.w.Header().Set("Content-Type", "application/json")
	a.w.WriteHeader(status)
	_, _ = a.w.Write(body)
}
