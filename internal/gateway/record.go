package gateway

import (
	"context"
	"slices"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/continuity"
	"github.com/JosephkPaul/agent-governance/internal/guard"
	"github.com/JosephkPaul/agent-governance/internal/learn"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tokens"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

// result is how a call ended.
type result struct {
	answer  *llm.Answer // nil for APIs whose content is passed through
	id      string      // of such an answer
	calls   []llm.FunctionCall
	used    llm.Tokens
	metered bool // the server reported the usage
	first   time.Time
	failed  string
	cached  bool       // the answer came from the gateway's memory
	spared  llm.Tokens // what the kept answer had used
}

// settle records a call: the real cost, the state of the session, the trace,
// and the audit event, all in one transaction.
func (c *call) settle(ctx context.Context, res result, req *llm.Request) {
	ctx, cancel := afterwards(ctx)
	defer cancel()
	s, d, elapsed := c.session, c.target, time.Since(c.started)
	if !res.metered {
		res.used.In = c.Estimator.Estimate(d.ModelID, c.sent, c.messages)
		if res.answer != nil {
			res.used.Out = c.Estimator.Estimate(d.ModelID, countMessages([]llm.Message{res.answer.Message}), 0)
		}
	}
	delta := c.delta(res)
	c.updateState(res, req)
	spans := append(slices.Clip(c.observed), c.span(res, delta, elapsed))
	event := audit.Event{
		Kind: "model.call", Actor: "agent:" + c.agent.ID, AgentID: c.agent.ID, SessionID: s.ID, Resource: "model:" + d.ModelID, Decision: audit.Allow,
		Detail: map[string]any{
			"backend": d.Backend.Name, "requested": c.want.name, "api": string(c.api), "task": s.Task, "request": c.digest, "key": c.caller.KeyID, "error": res.failed,
			"tokens_in": res.used.In, "tokens_out": res.used.Out, "cost_usd": delta.CostUSD,
		},
	}
	if c.caller.OnBehalfOf != "" {
		event.Detail["on_behalf_of"] = c.caller.OnBehalfOf
	}
	err := c.DB.Tx(ctx, func(tx *store.Tx) error {
		if c.hold != nil {
			if err := c.hold.Settle(ctx, tx, delta.CostUSD, res.used.In+res.used.Out); err != nil {
				return err
			}
		}
		if c.abandoned != "" {
			if err := learn.Abandoned(ctx, tx, s, c.abandoned, "The model kept running into the same failure, so another one took over."); err != nil {
				return err
			}
		}
		if err := session.Record(ctx, tx, s, delta, spans...); err != nil {
			return err
		}
		if c.decision != nil {
			if err := session.SaveDecision(ctx, tx, *c.decision); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, event)
	})
	if err != nil {
		c.Log.Error("cannot record a model call", "session", s.ID, "error", err)
		c.Rules.Unrecorded()
	}
	if res.metered && res.failed == "" && !res.cached {
		if d.Loaded { // the first call to another one mostly waits for the model to load
			c.Pool.Measured(d.ID, elapsed)
		}
		// The count of a prompt that the server may have cut teaches nothing.
		window, _ := c.room(d, 0)
		whole := !d.CutsPrompts() || c.size(d) <= window
		if whole && !c.media && c.sent != (tokens.Counts{}) {
			c.Estimator.Learn(d.ModelID, c.sent, c.messages, res.used.In)
		}
	}
	c.count(res, delta, elapsed)
	if c.Export != nil {
		c.Export(spans)
	}
}

// delta computes what the call adds to the counters.
func (c *call) delta(res result) session.Delta {
	d := session.Delta{Steps: 1, ToolCalls: int64(len(c.observed)), Tokens: res.used}
	price := c.target.Price.V
	d.CostUSD = router.Cost(price, router.Load{In: res.used.In, Cached: res.used.Cached, Out: res.used.Out})
	if c.switched {
		d.Switches = 1
	}
	if res.failed != "" {
		d.Errors = 1
		return d
	}
	fresh, old := c.Estimator.Estimate(c.target.ModelID, c.saving.New, 0), c.Estimator.Estimate(c.target.ModelID, c.saving.Old, 0)+c.trimmed
	d.TokensSaved = fresh + old + res.spared.In + res.spared.Out
	d.SavedUSD = router.Cost(price, router.Load{In: fresh + old, Cached: old}) +
		router.Cost(price, router.Load{In: res.spared.In, Cached: res.spared.Cached, Out: res.spared.Out})
	return d
}

// updateState remembers what the next request of the session needs.
func (c *call) updateState(res result, req *llm.Request) {
	st := &c.session.State.V
	if res.failed != "" {
		return
	}
	if res.answer != nil {
		res.id = session.AnswerDigest(&res.answer.Message)
		for _, call := range res.answer.Message.ToolCalls {
			res.calls = append(res.calls, call.Function)
		}
	}
	st.Last, st.Calls = res.id, nil
	for _, call := range res.calls {
		if t := c.managedTool(call.Name); t != nil {
			call.Name = t.Public
		}
		st.Calls = append(st.Calls, session.CallDigest(call.Name, call.Arguments))
	}
	if req == nil {
		return
	}
	if st.Canary > 0 {
		if !continuity.Sound(*res.answer, req.Tools) {
			// The new model cannot work with this conversation. The next
			// request goes back to the model that could.
			st.Canary, st.Rejected = 0, c.session.DeploymentID
		} else if st.Canary--; st.Canary == 0 {
			st.Previous = ""
		}
	}
	if c.Config.Guard.StoreTaskState {
		answer := res.answer.Message
		answer.Content = llm.TextContent(c.guard.Text(new(guard.Vault), answer.Content.Text()))
		c.session.Capsule = c.Keys.Encrypt("session:"+c.session.ID, continuity.Capsule(append(slices.Clone(req.Messages), answer)))
	}
}

const maxCaptured = 20_000

func (c *call) span(res result, d session.Delta, elapsed time.Duration) trace.Span {
	s := trace.Span{
		TraceID: c.trace.TraceID, SpanID: trace.NewSpanID(), ParentID: c.trace.ParentID, SessionID: c.session.ID, AgentID: c.agent.ID, Source: trace.Gateway, Kind: trace.Model,
		Name: string(c.api) + " " + c.target.ModelID, ModelID: c.target.ModelID, Status: trace.OK, StartedAt: store.At(c.started), DurationMS: elapsed.Milliseconds(),
		TokensIn: res.used.In, TokensCached: res.used.Cached, TokensOut: res.used.Out, CostUSD: d.CostUSD,
	}
	if res.failed != "" {
		s.Status, s.Message = trace.Error, res.failed
	}
	if !res.first.IsZero() {
		s.FirstMS = res.first.Sub(c.started).Milliseconds()
	}
	a := map[string]any{"backend": c.target.Backend.Name, "requested": c.want.name}
	add := func(name string, value any, present bool) {
		if present {
			a[name] = value
		}
	}
	add("estimated_usage", true, !res.metered)
	add("from_memory", true, res.cached)
	add("tokens_saved", d.TokensSaved, d.TokensSaved > 0)
	add("redacted", c.vault.Kinds(), !c.vault.Empty())
	add("injection_signs", c.signs, len(c.signs) > 0)
	add("history", c.session.State.V.View.Mode, c.session.State.V.View.Mode != "" && c.session.State.V.View.Mode != continuity.Full)
	if c.decision != nil {
		a["decision"], a["decision_reason"] = c.decision.ID, c.decision.Reason
	}
	if res.answer != nil {
		add("finish", res.answer.Finish, res.answer.Finish != "")
		var calls []string
		for _, t := range res.answer.Message.ToolCalls {
			calls = append(calls, t.Function.Name)
		}
		add("tool_calls", calls, len(calls) > 0)
		if c.Config.Guard.CaptureContent {
			text := c.guard.Text(new(guard.Vault), res.answer.Message.Content.Text())
			a["output"] = text[:min(len(text), maxCaptured)]
		}
	}
	s.Attributes.V = a
	return s
}

func (c *call) count(res result, d session.Delta, elapsed time.Duration) {
	m, model, status := c.Metrics, c.target.ModelID, trace.OK
	if res.failed != "" {
		status = trace.Error
	}
	m.ModelCalls.WithLabelValues(c.agent.Slug, model, status).Inc()
	m.ModelSeconds.WithLabelValues(model).Observe(elapsed.Seconds())
	if !res.first.IsZero() {
		m.FirstToken.WithLabelValues(model).Observe(res.first.Sub(c.started).Seconds())
	}
	for kind, n := range map[string]int64{"input": res.used.In - res.used.Cached, "cached": res.used.Cached, "output": res.used.Out, "saved": d.TokensSaved} {
		m.Tokens.WithLabelValues(model, kind).Add(float64(max(n, 0)))
	}
	m.CostUSD.WithLabelValues(c.agent.Slug, model).Add(max(d.CostUSD, 0))
	if c.switched {
		m.Switches.WithLabelValues(c.decision.Reason).Inc()
	}
}
