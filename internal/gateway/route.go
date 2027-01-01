package gateway

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/approval"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/continuity"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tokens"
)

const (
	defaultWindow = 8192
	defaultOutput = 8192
	canaryAnswers = 3    // answers that are checked after a change of model
	clearlyBetter = 0.03 // success rate that justifies an escalation
	highPressure  = 0.5
	keptScores    = 20 // candidates stored with a decision
)

// need is what a request demands of a model.
type need struct {
	kind          string
	tools, images bool
}

func needOf(req *llm.Request) need {
	n := need{kind: catalog.Chat, tools: len(req.Tools) > 0}
	// An image in the latest turn is what the request is about. Older ones may
	// be left out when the session moves to a model that cannot see.
	for i := len(req.Messages) - 1; i >= 0 && req.Messages[i].Role != llm.Assistant; i-- {
		n.images = n.images || len(req.Messages[i].Content.Media()) > 0
	}
	return n
}

// refusal is the best explanation why no model is left.
type refusal struct {
	*access.Refusal
	model string
	rules []string
	rank  int // refusals that somebody can act on rank higher
}

// options returns the deployments that may answer the request, by ID.
func (c *call) options(ctx context.Context, n need, excluded map[string]bool) (map[string]*control.Deployment, error) {
	all, ready := make(map[string]*control.Deployment), make(map[string]*control.Deployment)
	var why *refusal
	for id, d := range c.rules.Deployments {
		if excluded[id] || c.want.models != nil && !c.want.models[d.ModelID] || d.Model.Card.V.Kind != n.kind || !d.Backend.Supports(c.api) {
			continue
		}
		if r := c.unusable(ctx, d, n); r != nil {
			if why == nil || r.rank > why.rank || r.rank == why.rank && r.model < why.model {
				why = r
			}
			continue
		}
		all[id] = d
		if d.Backend.Healthy && c.Pool.Ready(d.BackendID) {
			ready[id] = d
		}
	}
	switch {
	case len(ready) > 0:
		return ready, nil
	case len(all) > 0:
		return all, nil // all servers look bad, but asking costs little
	case why != nil:
		return nil, c.deny(ctx, why.Refusal, "model:"+why.model, why.rules)
	case c.want.models != nil:
		return nil, access.Refuse(http.StatusNotFound, codeNoModel, "No model server offers %q for this kind of request at the moment.", c.want.name)
	}
	return nil, access.Refuse(http.StatusServiceUnavailable, codeUnavailable, "No model server is connected that can answer this kind of request.")
}

// where completes the sentence that a model lacks an ability. It may be only
// the copy on this server that does.
func where(here bool) string {
	if here {
		return " on the server that runs it"
	}
	return ""
}

// unusable returns why a deployment may not answer, or nil.
func (c *call) unusable(ctx context.Context, d *control.Deployment, n need) *refusal {
	refuse := func(rank, status int, code, format string, args ...any) *refusal {
		return &refusal{Refusal: access.Refuse(status, code, format, args...), model: d.ModelID, rank: rank}
	}
	switch d.Model.Lifecycle {
	case catalog.Approved, catalog.Trial:
	case catalog.Deprecated:
		if c.session.ModelID != d.ModelID {
			return refuse(1, http.StatusForbidden, codeDenied, "The model %s is being phased out and takes no new sessions.", d.ModelID)
		}
	case catalog.Blocked:
		return refuse(1, http.StatusForbidden, codeDenied, "The model %s is blocked by an administrator.", d.ModelID)
	default:
		return refuse(1, http.StatusForbidden, codeDenied, "The model %s has not been approved for use.", d.ModelID)
	}
	switch {
	case !c.agent.Spec.V.MayUseModel(d.ModelID):
		return refuse(2, http.StatusForbidden, codeDenied, "The registration of this agent does not include the model %s.", d.ModelID)
	case n.tools && !d.CallsTools():
		return refuse(0, http.StatusBadRequest, codeInvalid, "The model %s cannot call tools%s.", d.ModelID, where(d.NoTools))
	case n.images && !d.ReadsImages():
		return refuse(0, http.StatusBadRequest, codeInvalid, "The model %s cannot read images%s.", d.ModelID, where(d.NoImages))
	}
	ask := func(approved bool) policy.Decision {
		return c.rules.Policy.UseModel(control.Subject(c.agent), d.Policy(), policy.Session{Untrusted: c.session.Untrusted, Sensitive: c.session.Sensitive}, approved)
	}
	decision := ask(false)
	if decision.Outcome == audit.NeedsApproval && c.approvals(ctx)[d.ModelID] {
		decision = ask(true)
	}
	switch decision.Outcome {
	case audit.Allow:
		return nil
	case audit.NeedsApproval:
		if c.want.models == nil {
			return refuse(2, http.StatusForbidden, codeDenied, "%s", decision.Reason)
		}
		r := refuse(4, http.StatusForbidden, codeApproval, "%s", decision.Reason)
		r.rules = decision.Rules
		open, err := approval.Obtain(ctx, c.DB, approval.Request{Kind: approval.ModelUse, AgentID: c.agent.ID, SessionID: c.session.ID, Subject: d.ModelID, Reason: decision.Reason})
		switch {
		case err != nil:
			c.Log.Error("cannot store an approval request", "error", err)
		case open.Status == approval.Rejected:
			r.Message = "A person has refused this agent the model " + d.ModelID + ". " + open.Note
		default:
			r.Message += " Approval request " + open.ID + " has been sent. Try again after it was approved."
		}
		return r
	}
	r := refuse(3, http.StatusForbidden, codeDenied, "%s", decision.Reason)
	r.rules = decision.Rules
	return r
}

// plan says who answers a request and what that model gets to see.
type plan struct {
	target *control.Deployment
	view   continuity.View
	since  int // messages that the target has not seen as its own
	report *continuity.Report
	reason string // empty when everything stays as it was
	choice router.Choice
}

// sizer estimates the size of a conversation for a model.
type sizer struct {
	estimator *tokens.Estimator
	tools     tokens.Counts
}

func (s sizer) of(modelID string) func([]llm.Message) int64 {
	return func(messages []llm.Message) int64 {
		return s.estimator.Estimate(modelID, s.tools.Add(countMessages(messages)), len(messages))
	}
}

func countMessages(messages []llm.Message) tokens.Counts {
	var c tokens.Counts
	for i := range messages {
		m := &messages[i]
		c = c.Add(tokens.Count(m.Content.Text())).Add(tokens.Pictures(len(m.Content.Media())))
		for _, t := range m.ToolCalls {
			c = c.Add(tokens.Count(t.Function.Name, t.Function.Arguments))
		}
		for _, thought := range []*string{m.Reasoning, m.ReasoningContent} {
			if thought != nil {
				c = c.Add(tokens.Count(*thought))
			}
		}
	}
	return c
}

func countTools(list []llm.Tool) tokens.Counts {
	var c tokens.Counts
	for _, t := range list {
		c = c.Add(tokens.Count(t.Function.Name, t.Function.Description, string(t.Function.Parameters)))
	}
	return c
}

// room says how many tokens of a context window are for the prompt, and how
// many for the answer.
type room struct{ window, prompt, answer int64 }

// room divides the context window of a deployment for an answer that the client
// has limited, or not.
func (c *call) room(d *control.Deployment, limit int64) room {
	r := room{window: cmp.Or(d.ContextWindow, defaultWindow), answer: limit}
	if c.tight[d.ID] {
		r.window = r.window * 6 / 10
	}
	if limit <= 0 || limit > r.window/2 {
		r.answer = min(cmp.Or(d.Model.Card.V.MaxOutput, defaultOutput), r.window/4)
	}
	r.prompt = r.window - r.answer
	if d.CutsPrompts() {
		// Text with many numbers can need a quarter more tokens than estimated.
		r.prompt = min(r.prompt, r.window*8/10)
	}
	return r
}

// plan decides which deployment answers. A running session stays with its model
// unless there is a reason to move, because a move costs the prompt cache and
// always carries some risk.
func (c *call) plan(ctx context.Context, req *llm.Request, excluded map[string]bool) (*plan, error) {
	options, err := c.options(ctx, needOf(req), excluded)
	if err != nil {
		return nil, err
	}
	c.alone = len(options) == 1
	s, st := c.session, &c.session.State.V
	viewed, valid := st.View.Apply(req.Messages)
	if !valid {
		st.View, viewed = continuity.View{}, req.Messages // the client has rewritten its history
	}
	sizes := sizer{c.Estimator, countTools(req.Tools)}
	current := options[s.DeploymentID]
	size := sizes.of(s.ModelID)(viewed)
	answer := c.room(cmp.Or(current, first(options)), req.OutputLimit()).answer
	query := c.query(expected(size, answer, len(req.Tools) > 0))
	move := c.reasonToMove(req, options, current, size, len(excluded) > 0, &query)
	var stay *plan
	if current != nil {
		var roomy bool
		stay, roomy = c.stay(req, current, size, sizes)
		if move.reason == "" {
			if roomy {
				return stay, nil
			}
			move.reason = router.ReasonOverflow
			for _, d := range options {
				if d.ContextWindow > current.ContextWindow {
					move.to = append(move.to, d)
				}
			}
		}
	}

	// moveTo plans to go on with the best of these models that can take the
	// conversation. The plan is nil when none of them can.
	moveTo := func(candidates []*control.Deployment, squeeze bool) *plan {
		slices.SortFunc(candidates, func(a, b *control.Deployment) int { return cmp.Compare(a.ID, b.ID) })
		for len(candidates) > 0 {
			choice, d := c.choose(candidates, query)
			if stay != nil && d == current {
				return stay // the current model is still the best choice
			}
			p := &plan{target: d, reason: move.reason, choice: choice, since: len(req.Messages)}
			if move.reason == newSession {
				switch p.reason = choice.Reason; {
				case len(excluded) > 0:
					p.reason = router.ReasonFailover // the first choice did not answer
				case c.want.models != nil:
					p.reason = router.ReasonRequested
				}
			}
			room := c.room(d, req.OutputLimit()).prompt
			measure, same := sizes.of(d.ModelID), d.ModelID == s.ModelID
			if same {
				p.since = st.Since
			}
			switch {
			case (same || st.Stuck != "") && !move.fresh && measure(viewed) <= room:
				// The same model on another server, or one that stands in for the
				// model that took over. What was hidden from that one stays hidden.
				p.view = st.View
				return p
			case s.DeploymentID == "" && measure(req.Messages) <= room:
				return p
			}
			target := continuity.Target{Room: room, Size: measure, Squeeze: squeeze}
			if view, report, err := continuity.Prepare(req.Messages, target, c.Config.Tokens.KeepRecent, move.fresh); err == nil {
				p.view, p.report = view, &report
				return p
			}
			candidates = slices.DeleteFunc(candidates, func(o *control.Deployment) bool { return o == d })
		}
		return nil
	}
	if p := moveTo(move.to, false); p != nil {
		return p, nil
	}
	if stay != nil {
		return stay, nil // no other model can take over
	}
	// The agent would get an error now. Shortening what the user has written
	// is better than that, if the model is told.
	largest := roomiest(options)
	if p := moveTo(slices.Clone(largest), true); p != nil {
		return p, nil
	}
	return nil, access.Refuse(http.StatusBadRequest, codeContext,
		"The conversation has about %d tokens and cannot be shortened without losing its context. The largest context window among the allowed models is %d tokens, and the answer needs a part of it.",
		size, cmp.Or(largest[0].ContextWindow, defaultWindow))
}

// roomiest returns the deployments with the largest context window.
func roomiest(options map[string]*control.Deployment) []*control.Deployment {
	window := func(d *control.Deployment) int64 { return cmp.Or(d.ContextWindow, defaultWindow) }
	all := slices.Collect(maps.Values(options))
	largest := slices.MaxFunc(all, func(a, b *control.Deployment) int { return cmp.Compare(window(a), window(b)) })
	return slices.DeleteFunc(all, func(d *control.Deployment) bool { return window(d) < window(largest) })
}

// stay plans to go on with the current model. A conversation that has become
// too long for it is shortened. The plan is nil when that is not possible, and
// roomy is false when a larger context window would be better.
func (c *call) stay(req *llm.Request, current *control.Deployment, size int64, sizes sizer) (p *plan, roomy bool) {
	st := &c.session.State.V
	room := c.room(current, req.OutputLimit())
	p = &plan{target: current, view: st.View, since: st.Since}
	if size <= min(room.prompt, room.window*int64(c.Config.Tokens.CompactAt)/100) {
		return p, true
	}
	target := continuity.Target{Room: room.prompt, Size: sizes.of(current.ModelID)}
	if view, report, err := continuity.Prepare(req.Messages, target, c.Config.Tokens.KeepRecent, false); err == nil {
		p.view, p.report, p.reason = view, &report, router.ReasonOverflow
		return p, true
	}
	if size > room.prompt {
		return nil, false
	}
	return p, false
}

func first(options map[string]*control.Deployment) *control.Deployment {
	for _, d := range options {
		return d
	}
	return nil
}

// newSession stands for the choice of the first model. The router names the
// reason for that choice.
const newSession = "new"

// move is a possible change of the model.
type move struct {
	reason string // empty: stay
	to     []*control.Deployment
	fresh  bool // hand over the state of the task without the latest attempts
}

// reasonToMove looks for a reason to choose a model for this request. The
// reason can change what the router is asked for. When a server has failed
// already, the current model answers, and the next request tries again.
func (c *call) reasonToMove(req *llm.Request, options map[string]*control.Deployment, current *control.Deployment, size int64, failed bool, q *router.Query) move {
	s, st := c.session, &c.session.State.V
	others := without(slices.Collect(maps.Values(options)), func(d *control.Deployment) bool { return d.ID == st.Rejected })
	if st.Stuck != "" { // the task is hard, however easy it looked at first
		q.Mode, q.Complexity = router.PreferSkill, router.High
		others = without(others, func(d *control.Deployment) bool { return d.ModelID == st.Stuck })
	}
	switch {
	case s.DeploymentID == "":
		return move{to: others, reason: newSession}
	case current == nil && c.want.models != nil && !c.want.models[s.ModelID]:
		return move{to: others, reason: router.ReasonRequested}
	case current == nil:
		return move{to: others, reason: router.ReasonFailover}
	case st.Rejected == current.ID:
		if previous := options[st.Previous]; slices.Contains(others, previous) {
			others = []*control.Deployment{previous}
		}
		if len(others) == 1 && others[0] == current {
			return move{}
		}
		return move{to: others, reason: router.ReasonRollback}
	case c.want.models != nil:
		return move{} // the client insists on this model
	case failed:
		return move{}
	case st.Stuck != "" && s.ModelID != st.Rescuer:
		// Another model had to stand in for the one that took over.
		others = slices.DeleteFunc(others, func(d *control.Deployment) bool { return d.ModelID != st.Rescuer })
		if len(others) == 0 {
			return move{}
		}
		return move{to: others, reason: router.ReasonReturn}
	case st.Stuck != "":
		// The model that took over keeps the work, unless it gets stuck too.
		if _, stuck := continuity.Stuck(req.Messages[min(st.Since, len(req.Messages)):]); stuck {
			if better := c.better(others, current, *q); len(better) > 0 {
				return move{to: better, reason: router.ReasonEscalation, fresh: true}
			}
		}
		return move{}
	case st.Canary > 0:
		return move{} // the current model has only just taken over
	}
	if _, stuck := continuity.Stuck(req.Messages); stuck {
		hard := *q
		hard.Mode, hard.Complexity = router.PreferSkill, router.High
		if better := c.better(others, current, hard); len(better) > 0 {
			*q = hard
			return move{to: better, reason: router.ReasonEscalation, fresh: true}
		}
	}
	if time.Since(s.LastAt.Time) > c.Config.Routing.CacheLifetime && len(others) > 1 {
		return move{to: others, reason: router.ReasonIdle} // the prompt cache is gone, so a move is free
	}
	if q.Pressure >= highPressure {
		cheaper := slices.DeleteFunc(others, func(d *control.Deployment) bool {
			// A session goes on for about as long as it has lasted.
			return d != current && (d.Unpriced() || !router.SwitchSaves(current.Price.V, d.Price.V, float64(size), 1500, 350, float64(s.Steps)))
		})
		if len(cheaper) > 1 {
			q.Mode = router.PreferCost
			return move{to: cheaper, reason: router.ReasonBudget}
		}
	}
	return move{}
}

// without leaves out deployments, unless none would remain.
func without(list []*control.Deployment, unwanted func(*control.Deployment) bool) []*control.Deployment {
	if rest := slices.DeleteFunc(slices.Clone(list), unwanted); len(rest) > 0 {
		return rest
	}
	return list
}

// better returns the candidates that are expected to do clearly better at the
// task than the current model.
func (c *call) better(candidates []*control.Deployment, current *control.Deployment, q router.Query) []*control.Deployment {
	expected := make(map[string]float64)
	for _, s := range c.router.Score(q, c.weigh(candidates)) {
		expected[s.DeploymentID] = s.Success
	}
	var out []*control.Deployment
	for _, d := range candidates {
		if expected[d.ID] > expected[current.ID]+clearlyBetter {
			out = append(out, d)
		}
	}
	return out
}

// query describes the session to the router. Little known models are tried at
// the start of a session only, and never for an agent with a high risk.
func (c *call) query(load router.Load) router.Query {
	s, spec := c.session, &c.agent.Spec.V
	q := router.Query{Task: s.Task, Complexity: s.Complexity, Mode: c.want.mode, Incumbent: s.ModelID, Pressure: c.budgetPressure(), Tokens: load}
	if s.DeploymentID == "" {
		q.Explore = spec.RiskTier != "high"
		q.Trial = spec.RiskTier == "low" || q.Explore && spec.Environment != "production"
	}
	return q
}

func (c *call) weigh(list []*control.Deployment) []router.Candidate {
	out := make([]router.Candidate, len(list))
	for i, d := range list {
		out[i] = router.Candidate{
			DeploymentID: d.ID, ModelID: d.ModelID, Trial: d.Model.Lifecycle == catalog.Trial, Price: d.Price.V, Unpriced: d.Unpriced(), Prior: d.Prior,
			Context: d.ContextWindow, Loaded: d.Loaded, Latency: c.Pool.Seconds(d.ID),
		}
	}
	return out
}

func (c *call) choose(list []*control.Deployment, q router.Query) (router.Choice, *control.Deployment) {
	choice := c.router.Choose(q, c.weigh(list))
	return choice, c.rules.Deployments[choice.Candidate.DeploymentID]
}

// expected guesses the size of the whole session from its first request, so
// that models can be compared by what the task is going to cost.
func expected(size, output int64, tools bool) router.Load {
	if !tools {
		return router.Load{In: size, Out: min(output, 800)}
	}
	const steps, growth, answer = 12, 1500, 350
	in := steps*size + growth*steps*(steps-1)/2
	return router.Load{In: in, Cached: in - size - growth*(steps-1), Out: steps * answer}
}

func (c *call) budgetPressure() float64 {
	v, _ := c.pressure.Load(c.agent.ID)
	p, _ := v.(float64)
	return p
}

// dialect returns what a model needs to be different in a conversation.
func dialect(d *control.Deployment) continuity.Dialect {
	card := &d.Model.Card.V
	lab := card.Lab()
	return continuity.Dialect{
		Images:        d.ReadsImages(),
		EmptyThoughts: lab == "deepseek" && card.Reasoning,
		ShortCallIDs:  lab == "mistral" || lab == "mistralai",
	}
}

// adopt makes a plan the state of the session after a server accepted it.
func (c *call) adopt(p *plan) {
	s, st := c.session, &c.session.State.V
	st.View = p.view
	if p.reason == "" {
		return
	}
	scores := p.choice.Scores
	d := &session.Decision{
		ID: ids.New("dec"), At: store.Now(), SessionID: s.ID, AgentID: s.AgentID, Task: s.Task, Complexity: s.Complexity, Requested: c.want.name,
		ModelID: p.target.ModelID, DeploymentID: p.target.ID, Previous: s.ModelID, Reason: p.reason, Propensity: cmp.Or(p.choice.Propensity, 1),
		Candidates: store.JSON[any]{V: scores[:min(len(scores), keptScores)]}, Handoff: store.JSON[any]{V: p.report},
	}
	c.switched = s.ModelID != "" && s.ModelID != p.target.ModelID
	if c.switched {
		st.Canary, st.Previous = canaryAnswers, s.DeploymentID
		switch p.reason {
		case router.ReasonEscalation:
			if st.Stuck == "" { // a later one only had the hard work of the first
				st.Stuck, c.abandoned = s.ModelID, s.ModelID
			}
		case router.ReasonRollback:
			st.Canary, st.Previous = 0, ""
		}
		if p.reason == router.ReasonEscalation || s.ModelID == st.Rescuer && p.reason != router.ReasonFailover {
			st.Rescuer = p.target.ModelID // after a failure, the target only stands in for it
		}
	}
	if s.DeploymentID == "" {
		st.Chosen = d.Propensity
	}
	st.Since, st.Decision, c.decision = p.since, d.ID, d
	s.ModelID, s.DeploymentID = p.target.ModelID, p.target.ID
}
