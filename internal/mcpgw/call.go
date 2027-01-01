package mcpgw

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/approval"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/guard"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tools"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

// call is one request of an agent.
type call struct {
	*Gateway
	req     *request
	caller  *access.Caller
	agent   *registry.Agent
	rules   *control.Snapshot
	header  http.Header
	started time.Time
	session *session.Session
	trace   trace.Context
	digest  string // of the arguments, for the audit log
	// approval is the one that allows this call, if it needs one.
	approval string
}

// result is what a tool call returns.
type result struct {
	Type       string         `json:"resultType,omitzero"`
	Content    []any          `json:"content,omitzero"`
	Structured any            `json:"structuredContent,omitzero"`
	IsError    bool           `json:"isError,omitzero"`
	Inputs     map[string]any `json:"inputRequests,omitzero"`
	State      string         `json:"requestState,omitzero"`
}

type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// problem returns a failed call. The model reads the text, so it should say
// what to do next.
func problem(format string, args ...any) *result {
	return &result{IsError: true, Content: []any{textContent{"text", fmt.Sprintf(format, args...)}}}
}

// listedTool is a tool as agents see it. The hints come from the review, not
// from the tool server.
type listedTool struct {
	Name         string         `json:"name"`
	Title        string         `json:"title,omitzero"`
	Description  string         `json:"description,omitzero"`
	InputSchema  jsontext.Value `json:"inputSchema"`
	OutputSchema jsontext.Value `json:"outputSchema,omitzero"`
	Annotations  annotations    `json:"annotations"`
}

type annotations struct {
	ReadOnly    bool `json:"readOnlyHint"`
	Destructive bool `json:"destructiveHint"`
	Idempotent  bool `json:"idempotentHint"`
	OpenWorld   bool `json:"openWorldHint"`
}

// visible returns the tools that the agent may know about, by name.
func (c *call) visible() []*control.Tool {
	if c.agent.Containment == registry.Quarantined {
		return nil
	}
	subject := control.Subject(c.agent)
	var out []*control.Tool
	for name, t := range c.rules.Tools {
		if c.agent.Spec.V.MayUseTool(name) && c.rules.Policy.SeeTool(subject, t.Rules).Outcome != audit.Deny {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b *control.Tool) int { return cmp.Compare(a.Public, b.Public) })
	return out
}

func (c *call) listed() []listedTool {
	list := []listedTool{}
	for _, t := range c.visible() {
		list = append(list, present(t))
	}
	return list
}

func present(t *control.Tool) listedTool {
	d := &t.Definition.V
	return listedTool{
		Name: t.Public, Title: d.Title, Description: d.Description, InputSchema: withoutHeaders(d.InputSchema), OutputSchema: d.OutputSchema,
		Annotations: annotations{t.Effect == policy.Read, t.Effect == policy.Destructive, d.Annotations != nil && d.Annotations.Idempotent, t.OpenWorld},
	}
}

// withoutHeaders removes the wish of a tool server to get arguments in HTTP
// headers as well. That is a matter between the server and the gateway.
func withoutHeaders(schema jsontext.Value) jsontext.Value {
	const key = "x-mcp-header"
	if !strings.Contains(string(schema), key) {
		return schema
	}
	var v any
	if json.Unmarshal(schema, &v) != nil {
		return schema
	}
	var clean func(any)
	clean = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if _, isText := v[key].(string); isText {
				delete(v, key)
			}
			for _, inner := range v {
				clean(inner)
			}
		case []any:
			for _, inner := range v {
				clean(inner)
			}
		}
	}
	clean(v)
	out, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		return schema
	}
	return out
}

func (c *call) callTool(ctx context.Context) (*result, *rpcError) {
	return c.use(ctx, c.req.Name, c.req.Arguments)
}

// use checks and makes a call.
func (c *call) use(ctx context.Context, name string, raw jsontext.Value) (*result, *rpcError) {
	if c.rules.Tools[name] == nil {
		return nil, fail(http.StatusBadRequest, codeParams, "There is no tool %q.", name)
	}
	args, exactly := make(map[string]any), jsontext.Value("{}")
	if len(raw) > 0 && raw.Kind() != 'n' {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, fail(http.StatusBadRequest, codeParams, "The arguments must be a JSON object.")
		}
		exactly = slices.Clone(raw)
		if err := exactly.Canonicalize(); err != nil {
			return nil, fail(http.StatusBadRequest, codeParams, "The arguments cannot be read: %v", err)
		}
	}
	c.digest = c.Keys.Digest(exactly)
	if err := c.findSession(ctx, name, string(exactly)); err != nil {
		return nil, c.broken("cannot read the session", err)
	}

	tool, decision := c.check(c.rules, name, args, false)
	if decision.Outcome == audit.NeedsApproval {
		answer, err := c.ask(ctx, tool, exactly, decision)
		if err != nil {
			return nil, c.broken("cannot ask for approval", err)
		}
		if answer != nil {
			return answer, nil
		}
		// Somebody took time to decide. What they agreed to must still be
		// allowed and must still be the same tool.
		now := c.Rules.Now()
		if t, again := c.check(now, name, args, true); again.Outcome != audit.Allow || t.Hash != tool.Hash {
			decision = again
			decision.Outcome, decision.Reason = audit.Deny, cmp.Or(again.Reason, "The tool has changed since the approval was requested.")
		} else {
			tool, decision = t, again
		}
	}
	if decision.Outcome != audit.Allow {
		c.deny(ctx, name, decision)
		return problem("The gateway did not make this call. %s", decision.Reason), nil
	}

	// The call is on record before it is made. If it cannot be recorded, it is
	// not made.
	event := c.event("tool.call", name, audit.Allow, map[string]any{"effect": tool.Effect, "rules": decision.Rules, "definition": tool.Hash})
	if err := c.Audit.Append(ctx, event); err != nil {
		return nil, c.broken("cannot record a tool call", err)
	}
	return c.forward(ctx, tool, exactly), nil
}

// broken logs an error whose cause does not concern the agent. That the agent
// has gone away is none.
func (c *call) broken(what string, err error) *rpcError {
	if !errors.Is(err, context.Canceled) {
		c.Log.Error(what, "agent", c.agent.Slug, "error", err)
	}
	return fail(http.StatusInternalServerError, codeFailed, "The gateway could not process the call, so it was not made.")
}

// check applies permissions, the schema of the tool, and the policy. An
// approved call is one that a person has agreed to.
func (c *call) check(rules *control.Snapshot, name string, args map[string]any, approved bool) (*control.Tool, policy.Decision) {
	t, agent := rules.Tools[name], rules.Agents[c.agent.ID]
	no := func(rule, format string, a ...any) policy.Decision {
		return policy.Decision{Outcome: audit.Deny, Rules: []string{rule}, Reason: fmt.Sprintf(format, a...)}
	}
	switch {
	case t == nil || agent == nil:
		return t, no("tool-review", "The tool %s is no longer available.", name)
	case rules.Blocked(agent.ID) != "":
		return t, no("containment", "The agent has been stopped: %s.", rules.Blocked(agent.ID))
	case agent.Containment == registry.Quarantined:
		return t, no("quarantine", "The agent is in quarantine and may not use tools: %s.", agent.ContainmentReason)
	case !agent.Spec.V.MayUseTool(name):
		return t, no("agent-permissions", "The agent has no permission for the tool %s. Its owner can request it.", name)
	}
	if err := t.Input.Validate(args); err != nil {
		return t, no("input-schema", "The arguments do not fit the tool: %v", err)
	}
	exposure := policy.Session{Untrusted: c.session.Untrusted, Sensitive: c.session.Sensitive}
	return t, rules.Policy.CallTool(control.Subject(agent), t.Rules, exposure, args, approved)
}

// findSession connects the call with the task that it belongs to.
func (c *call) findSession(ctx context.Context, name, args string) error {
	external := c.header.Get("X-Agentgov-Session")
	var err error
	if external != "" {
		c.session, err = session.Find(ctx, c.DB, c.agent.ID, external, "")
	} else {
		c.session, err = session.OfCall(ctx, c.DB, c.agent.ID, session.CallDigest(name, args))
	}
	if err != nil {
		return err
	}
	if c.session == nil {
		c.session = session.New(c.agent.ID, cmp.Or(external, "tools"))
		c.session.Task = cmp.Or(c.agent.Spec.V.DefaultTask, "unknown")
	}
	for _, class := range c.agent.Spec.V.DataClasses {
		c.session.Sensitive = c.session.Sensitive || class == "confidential" || class == "restricted"
	}
	c.trace = trace.ParseContext(cmp.Or(c.header.Get("Traceparent"), c.req.Meta.Traceparent))
	c.trace.TraceID = cmp.Or(c.trace.TraceID, trace.IDOfSession(c.session.ID))
	return nil
}

// ask obtains the approval of a person. It returns nil when the call may be
// made, and otherwise the answer for the agent.
func (c *call) ask(ctx context.Context, t *control.Tool, args jsontext.Value, d policy.Decision) (*result, error) {
	want := approval.Request{
		Kind: approval.ToolCall, AgentID: c.agent.ID, SessionID: c.session.ID, Subject: t.Public, Digest: c.digest, Reason: d.Reason,
		Detail: store.JSON[map[string]any]{V: map[string]any{
			"arguments": jsontext.Value(c.guard.JSON(new(guard.Vault), string(args))), "effect": t.Effect, "rules": d.Rules, "on_behalf_of": c.caller.OnBehalfOf,
		}},
	}
	var got approval.Request
	for deadline := time.Now().Add(c.patience); ; {
		var err error
		if got, err = approval.Obtain(ctx, c.DB, want); err != nil {
			return nil, err
		}
		if got.Status != approval.Pending || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-time.After(time.Second):
		}
	}
	page := c.Config.Admin.PublicURL + "/approvals/" + got.ID
	switch {
	case got.Status == approval.Approved:
		c.approval = got.ID
		return nil, nil
	case got.Status == approval.Rejected:
		return problem("%s has rejected this call.%s Do not try it again.", strings.TrimPrefix(got.DecidedBy, "user:"), note(got.Note)), nil
	case c.req.modern && len(c.req.Meta.Capabilities.Elicitation.URL) > 0:
		return &result{Type: "input_required", State: got.ID, Inputs: map[string]any{"approval": map[string]any{
			"method": "elicitation/create", "params": map[string]any{"mode": "url", "url": page, "message": "This call needs approval. " + d.Reason},
		}}}, nil
	}
	return problem("This call needs the approval of a person and has not been made. %s The request is %s, at %s. "+
		"When it is approved, call the same tool again with exactly the same arguments.", d.Reason, got.ID, page), nil
}

func note(s string) string {
	if s == "" {
		return ""
	}
	return " Their note: " + s
}

func (c *call) event(kind, tool, decision string, detail map[string]any) audit.Event {
	detail["arguments"], detail["key"] = c.digest, c.caller.KeyID
	if c.caller.OnBehalfOf != "" {
		detail["on_behalf_of"] = c.caller.OnBehalfOf
	}
	if c.approval != "" {
		detail["approval"] = c.approval
	}
	return audit.Event{Kind: kind, Actor: "agent:" + c.agent.ID, AgentID: c.agent.ID, SessionID: c.session.ID, Resource: "tool:" + tool, Decision: decision, Detail: detail}
}

// deny records a refusal.
func (c *call) deny(ctx context.Context, name string, d policy.Decision) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	span := c.span(name, trace.Refused, d.Reason, nil)
	err := c.DB.Tx(ctx, func(tx *store.Tx) error {
		if err := session.Observe(ctx, tx, c.session, false, false, span); err != nil {
			return err
		}
		if err := session.Count(ctx, tx, c.agent.ID, c.session.ModelID, c.session.Task, session.Delta{Denied: 1}); err != nil {
			return err
		}
		return audit.Write(ctx, tx, c.event("tool.refuse", name, audit.Deny, map[string]any{"rules": d.Rules, "reason": d.Reason}))
	})
	if err != nil {
		c.Log.Error("cannot record a refusal", "error", err)
	}
	c.count(name, trace.Refused, span)
}

// maxDuration ends calls to tool servers that never answer.
const maxDuration = 10 * time.Minute

// forward calls the tool server and prepares its answer for the agent.
func (c *call) forward(ctx context.Context, t *control.Tool, args jsontext.Value) *result {
	timed, cancel := context.WithTimeout(ctx, maxDuration)
	defer cancel()
	spanID := trace.NewSpanID()
	received, err := c.Tools.Call(timed, c.agent.ID, t.Server, t.Name, args, map[string]any{"traceparent": c.trace.Header(spanID)})
	unmade := errors.Is(err, tools.ErrUnreachable)
	var out *result
	var signs []string
	failure, doubt := "", ""
	if err != nil {
		failure = err.Error()
		c.Log.Warn("a tool call failed", "tool", t.Public, "error", err)
	}
	if t.Effect != policy.Read {
		doubt = " It may have taken effect, so check that before you try again."
	}
	switch {
	case err == nil:
		out, signs = clean(received)
		if out.IsError {
			failure = "the tool reported an error"
		}
	case ctx.Err() != nil:
		failure = "the call was ended: " + context.Cause(ctx).Error()
		out = problem("The gateway ended the call.%s %v", doubt, context.Cause(ctx))
	case unmade && c.approval != "":
		out = problem("The tool server cannot be reached, so the call was not made. Try again later. The approval stays valid.")
	case unmade:
		out = problem("The tool server cannot be reached, so the call was not made. Try again later.")
	case errors.Is(err, context.DeadlineExceeded):
		failure = "the tool server did not answer in time"
		out = problem("The tool did not answer within %s.%s", maxDuration, doubt)
	default:
		out = problem("The tool server did not complete the call.%s", doubt)
	}
	attributes := map[string]any{"effect": t.Effect}
	if len(signs) > 0 {
		attributes["injection_signs"] = signs
	}
	status := trace.OK
	if failure != "" {
		status = trace.Error
	}
	span := c.span(t.Public, status, failure, attributes)
	span.SpanID = spanID

	after, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	err = c.DB.Tx(after, func(tx *store.Tx) error {
		if err := session.Observe(after, tx, c.session, t.OpenWorld || len(signs) > 0, t.Sensitive, span); err != nil {
			return err
		}
		if unmade && c.approval != "" {
			if err := approval.GiveBack(after, tx, c.approval); err != nil {
				return err
			}
		}
		return audit.Write(after, tx, c.event("tool.result", t.Public, status, map[string]any{"duration_ms": span.DurationMS, "error": failure, "injection_signs": signs}))
	})
	if err != nil {
		// Without the record nobody would know what this session has seen.
		c.Log.Error("cannot record the result of a tool call", "error", err)
		c.Rules.Unrecorded()
		out = problem("The gateway cannot record what this tool returned, so it withholds the answer.%s", doubt)
	}
	c.count(t.Public, status, span)
	return out
}

func (c *call) span(tool, status, message string, attributes map[string]any) trace.Span {
	s := trace.Span{
		TraceID: c.trace.TraceID, SpanID: trace.NewSpanID(), ParentID: c.trace.ParentID, SessionID: c.session.ID, AgentID: c.agent.ID, Source: trace.Gateway, Kind: trace.Tool,
		Name: "call " + tool, Tool: tool, Status: status, Message: message, StartedAt: store.At(c.started), DurationMS: time.Since(c.started).Milliseconds(),
	}
	s.Attributes.V = attributes
	return s
}

func (c *call) count(tool, status string, span trace.Span) {
	c.Metrics.ToolCalls.WithLabelValues(c.agent.Slug, tool, status).Inc()
	if c.Export != nil {
		c.Export([]trace.Span{span})
	}
}

// clean removes hidden characters from what a tool returned and looks for
// signs of a prompt injection.
func clean(r *mcp.CallToolResult) (*result, []string) {
	out := &result{IsError: r.IsError, Structured: r.StructuredContent, Content: []any{}}
	var signs []string
	look := func(text string) string {
		for _, s := range guard.Signs(text) {
			if !slices.Contains(signs, s) {
				signs = append(signs, s)
			}
		}
		text, _ = guard.Reveal(text)
		return text
	}
	for _, part := range r.Content {
		switch part := part.(type) {
		case *mcp.TextContent:
			part.Text = look(part.Text)
		case *mcp.EmbeddedResource:
			if part.Resource != nil {
				part.Resource.Text = look(part.Resource.Text)
			}
		}
		out.Content = append(out.Content, part)
	}
	if r.StructuredContent != nil {
		if text, err := json.Marshal(r.StructuredContent); err == nil {
			look(string(text))
		}
	}
	return out, signs
}
