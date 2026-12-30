package gateway

import (
	"cmp"
	"context"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/approval"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/budget"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/guard"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/optimize"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tokens"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

// call is one request of an agent on its way through the gateway.
type call struct {
	*Gateway
	w        http.ResponseWriter
	api      llm.API
	caller   *access.Caller
	agent    *registry.Agent
	rules    *control.Snapshot
	started  time.Time
	trace    trace.Context
	answered bool // the response has begun, so an error can no longer be sent

	want      wanted
	session   *session.Session
	vault     guard.Vault
	signs     []string // of prompt injections in new tool results
	observed  []trace.Span
	granted   map[string]bool
	tight     map[string]bool // deployments whose context window is smaller than stated
	saving    optimize.Saving
	target    *control.Deployment
	hold      *budget.Hold
	sent      tokens.Counts // what the model received
	messages  int
	media     bool
	trimmed   int64 // tokens that the view of the history leaves out
	decision  *session.Decision
	switched  bool
	abandoned string // model that got stuck
	digest    string // of the request, for the audit log
}

// wanted is what the client asks for in the model field.
type wanted struct {
	name   string
	mode   string
	task   string
	models map[string]bool // nil when the gateway may choose
}

// resolve reads a model name. "auto" leaves the choice to the gateway, and
// "auto:cost", "auto:quality", or "auto:<task>" say more about it.
func (c *call) resolve(name string) (wanted, error) {
	w := wanted{name: name, mode: router.Balanced}
	name = c.alias(name)
	if head, option, _ := strings.Cut(name, ":"); name == "" || head == "auto" {
		switch {
		case option == "" || option == router.Balanced:
		case option == router.PreferCost || option == router.PreferSkill:
			w.mode = option
		case slices.Contains(router.Tasks, option):
			w.task = option
		default:
			return w, access.Refuse(http.StatusBadRequest, codeInvalid, "%q is not a routing option. Use auto, auto:cost, auto:quality, or auto:<task> with one of %s.",
				option, strings.Join(router.Tasks, ", "))
		}
		return w, nil
	}
	w.models = make(map[string]bool)
	for _, d := range c.rules.Deployments {
		if d.UpstreamName == name || d.ModelID == name {
			w.models[d.ModelID] = true
		}
	}
	if len(w.models) == 0 {
		if card := c.rules.Cards.Match(name); card != nil {
			w.models[card.ID] = true
		}
	}
	if len(w.models) == 0 {
		return w, access.Refuse(http.StatusNotFound, codeNoModel, "The model %q is not known here. Ask for \"auto\" to let the gateway choose.", name)
	}
	return w, nil
}

// alias translates a name with the configured patterns. The longest pattern
// that fits wins.
func (c *call) alias(name string) string {
	best := ""
	for pattern := range c.Config.Routing.Aliases {
		if ok, _ := path.Match(pattern, name); ok && (len(pattern) > len(best) || len(pattern) == len(best) && pattern < best) {
			best = pattern
		}
	}
	if best == "" {
		return name
	}
	return c.Config.Routing.Aliases[best]
}

// opening is what a request says about the task that it belongs to.
type opening struct {
	explicit     string // session ID that the client set for the gateway
	hint         string // other IDs, which may cover several conversations
	previous     string // ID of the answer that this request continues
	system, user string
	last         string // digest of the last answer in the request
	continues    bool   // the request contains answers of a model
	tools        []string
	json         bool
	size         int64
}

const maxExternalID = 200

// begin finds the session of a request or starts a new one.
func (c *call) begin(ctx context.Context, r *http.Request, o opening) error {
	external := cmp.Or(r.Header.Get("X-Agentgov-Session"), o.explicit)
	named := external != ""
	switch {
	case !named:
		// System prompts often contain the time, so only the first user
		// message identifies the conversation.
		external = "auto:" + session.Digest(o.hint, o.user)
	case len(external) > maxExternalID:
		external = session.Digest(external)
	}
	var err error
	switch {
	case o.previous != "":
		c.session, err = session.OfAnswer(ctx, c.DB, c.agent.ID, o.previous)
	case named || o.continues:
		c.session, err = session.Find(ctx, c.DB, c.agent.ID, external, o.last)
	}
	if err != nil {
		return err
	}
	if c.session == nil {
		c.session = session.New(c.agent.ID, external)
		class := router.Classify(router.Opening{
			Declared: cmp.Or(c.want.task, r.Header.Get("X-Agentgov-Task"), c.agent.Spec.V.DefaultTask),
			System:   o.system, User: o.user, Tools: o.tools, JSON: o.json, Tokens: o.size,
		})
		c.session.Task, c.session.Complexity = class.Task, class.Complexity
	}
	c.trace.TraceID = cmp.Or(c.trace.TraceID, trace.IDOfSession(c.session.ID))
	for _, class := range c.agent.Spec.V.DataClasses {
		if class == "confidential" || class == "restricted" {
			c.session.Sensitive = true
		}
	}
	if limit := c.Config.Limits.StepsPerSession; limit > 0 && c.session.Steps >= int64(limit) {
		return c.deny(ctx, access.Refuse(http.StatusForbidden, codeStepLimit,
			"The session has reached the limit of %d model calls. Start a new session if the task goes on.", limit), "session:"+c.session.ID, nil)
	}
	return nil
}

// sessionHint returns IDs from well-known clients. Several conversations, such
// as those of sub-agents, can share one, so it never identifies a session alone.
func sessionHint(r *http.Request) string {
	for _, name := range []string{"X-Session-Id", "X-Claude-Code-Session-Id", "Session_id", "Session-Id"} {
		if v := r.Header.Get(name); v != "" {
			return v
		}
	}
	return ""
}

// inspect looks at what tools have returned since the last request. It marks
// the session and derives spans for the tools that run inside the agent.
func (c *call) inspect(results []llm.ToolResult, failures map[string]string) {
	since := c.session.LastAt.Time
	for _, res := range results {
		managed := c.managedTool(res.Tool)
		outside := guard.ReadsOutside(res.Tool)
		if managed != nil {
			outside = managed.OpenWorld
			c.session.Sensitive = c.session.Sensitive || managed.Sensitive
		}
		signs := guard.Signs(res.Text)
		c.session.Untrusted = c.session.Untrusted || outside || len(signs) > 0
		for _, s := range signs {
			if !slices.Contains(c.signs, s) {
				c.signs = append(c.signs, s)
			}
		}
		if managed != nil {
			continue // the tool gateway has recorded the call itself
		}
		span := trace.Span{
			TraceID: c.trace.TraceID, SpanID: trace.NewSpanID(), ParentID: c.trace.ParentID, SessionID: c.session.ID, AgentID: c.agent.ID, Source: trace.Gateway, Kind: trace.Tool,
			Name: cmp.Or(res.Tool, "tool"), Tool: res.Tool, Status: trace.OK, StartedAt: store.At(since), DurationMS: max(c.started.Sub(since).Milliseconds(), 0),
		}
		// Only the time between two requests is known, which is the longest
		// that the tool can have taken.
		span.Attributes.V = map[string]any{"observed_between_requests": true, "characters": len(res.Text)}
		if line, failed := failures[res.Tool]; failed {
			span.Status, span.Message = trace.Error, line
		}
		c.observed = append(c.observed, span)
	}
}

// managedTool returns the tool of the tool gateway behind a name. Clients put
// their own prefix in front of the names of MCP tools, and each does it in
// another way.
func (c *call) managedTool(name string) *control.Tool {
	for i := range len(name) {
		if i > 0 && !strings.ContainsRune("_-.:/", rune(name[i-1])) {
			continue
		}
		if t := c.rules.Tools[name[i:]]; t != nil {
			return t
		}
	}
	return nil
}

// deny records a refusal and returns it.
func (c *call) deny(ctx context.Context, r *access.Refusal, resource string, rules []string) error {
	e := audit.Event{Kind: "model.refuse", Actor: "agent:" + c.agent.ID, AgentID: c.agent.ID, Resource: resource, Decision: audit.Deny,
		Detail: map[string]any{"code": r.Code, "reason": r.Message, "rules": rules, "requested": c.want.name, "key": c.caller.KeyID}}
	task := ""
	if c.session != nil {
		e.SessionID, task = c.session.ID, c.session.Task
	}
	if r.Code == codeApproval {
		e.Decision = audit.NeedsApproval
	}
	err := c.DB.Tx(ctx, func(tx *store.Tx) error {
		if err := session.Count(ctx, tx, c.agent.ID, "", task, session.Delta{Denied: 1}); err != nil {
			return err
		}
		return audit.Write(ctx, tx, e)
	})
	if err != nil {
		c.Log.Error("cannot record a refusal", "error", err)
	}
	return r
}

// approvals returns the models that a person has allowed this agent to use.
func (c *call) approvals(ctx context.Context) map[string]bool {
	if c.granted == nil {
		var err error
		if c.granted, err = approval.Granted(ctx, c.DB, c.agent.ID); err != nil {
			c.Log.Error("cannot read approvals", "error", err)
			c.granted = make(map[string]bool)
		}
	}
	return c.granted
}

// headers tells the client what the gateway decided.
func (c *call) headers() {
	h := c.w.Header()
	h.Set("X-Agentgov-Session", c.session.ID)
	h.Set("X-Agentgov-Task", c.session.Task)
	h.Set("X-Agentgov-Model", c.target.ModelID)
	if c.decision != nil {
		h.Set("X-Agentgov-Decision", c.decision.Reason)
	}
}
