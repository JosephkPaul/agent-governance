package gateway

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/budget"
	"github.com/JosephkPaul/agent-governance/internal/continuity"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/guard"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/optimize"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tokens"
)

const (
	maxAttempts = 4                // servers asked for one request
	silence     = 5 * time.Minute  // a server that sends nothing for this long is given up
	impatient   = 5 * time.Second  // waiting for a free place while other servers could answer
	patient     = 10 * time.Minute // waiting for a free place on the only server
	maxAnswer   = 64 << 20
)

var errSilent = errors.New("the model server stopped sending")

// chat answers a chat completion request.
func (c *call) chat(ctx context.Context, r *http.Request) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	req, err := llm.ParseRequest(body)
	if err != nil {
		return access.Refuse(http.StatusBadRequest, codeInvalid, "The request is not a valid chat completion request: %s", err)
	}
	if len(req.Messages) == 0 {
		return access.Refuse(http.StatusBadRequest, codeInvalid, "The request has no messages.")
	}
	if c.want, err = c.resolve(req.Model); err != nil {
		return err
	}
	c.digest = c.Keys.Digest(body)

	last := len(req.Messages) - 1
	for last >= 0 && req.Messages[last].Role != llm.Assistant {
		last--
	}
	o := opening{hint: sessionHint(r) + req.PromptCacheKey, continues: last >= 0, json: len(req.ResponseFormat) > 0}
	o.system, o.user = openingOf(req.Messages)
	if last >= 0 {
		o.last = session.AnswerDigest(&req.Messages[last])
	}
	for _, t := range req.Tools {
		o.tools = append(o.tools, t.Function.Name)
	}
	o.size = c.Estimator.Estimate("", countMessages(req.Messages), len(req.Messages))
	if err := c.begin(ctx, r, o); err != nil {
		return err
	}
	if limit := c.Config.Limits.RepeatedCalls; limit > 0 {
		if n := continuity.Repeats(req.Messages); n >= limit {
			return c.deny(ctx, access.Refuse(http.StatusForbidden, codeLoop,
				"The agent has made exactly the same tool call %d times in a row, so the session was stopped. Change the approach or start a new session.", n), "session:"+c.session.ID, nil)
		}
	}
	c.learnFrom(req.Messages[max(last, 0):])
	c.protect(&req)
	c.saving = optimize.Request(&req, c.Config.Tokens)
	c.watchPrompt(&req, o.system)
	return c.answer(ctx, &req)
}

// openingOf returns the system prompt and the first user message.
func openingOf(messages []llm.Message) (system, user string) {
	for i := range messages {
		switch m := &messages[i]; m.Role {
		case llm.System, llm.Developer:
			system += m.Content.Text()
		case llm.User:
			return system, m.Content.Text()
		}
	}
	return system, ""
}

// learnFrom looks at the last answer and what followed it: the results of the
// tools, and whether the work is going well.
func (c *call) learnFrom(messages []llm.Message) {
	state := continuity.Extract(messages)
	failures := make(map[string]string)
	for _, p := range state.Problems {
		failures[p.Tool] = p.Line
	}
	c.inspect(llm.Results(messages), failures)
	changed := slices.ContainsFunc(state.Files, func(f continuity.File) bool { return f.Changed })
	st := &c.session.State.V
	switch {
	case len(state.Checks) > 0:
		st.Signal = session.Passed
		if slices.ContainsFunc(state.Checks, func(k continuity.Check) bool { return !k.Passed }) {
			st.Signal = session.Failed
		}
	case changed:
		st.Signal = "" // the last test run says nothing about the new code
	}
}

// protect removes hidden characters from tool results and replaces values
// that the model must not see.
func (c *call) protect(req *llm.Request) {
	for i := range req.Messages {
		m := &req.Messages[i]
		if m.Role == llm.ToolRole {
			m.Content.MapText(func(text string) string {
				text, _ = guard.Reveal(text)
				return text
			})
		}
		m.Content.MapText(func(text string) string { return c.guard.Text(&c.vault, text) })
		for j := range m.ToolCalls {
			f := &m.ToolCalls[j].Function
			f.Arguments = c.guard.JSON(&c.vault, f.Arguments)
		}
		c.media = c.media || len(m.Content.Media()) > 0
	}
	c.session.Sensitive = c.session.Sensitive || !c.vault.Empty()
}

// watchPrompt notices prompts whose beginning changes from request to request,
// which voids the prompt cache every time.
func (c *call) watchPrompt(req *llm.Request, system string) {
	parts := []string{system}
	for _, t := range req.Tools {
		parts = append(parts, t.Function.Name, t.Function.Description, string(t.Function.Parameters))
	}
	st, head := &c.session.State.V, session.Digest(parts...)
	if st.Head != "" && st.Head != head {
		st.HeadChanges++
	}
	st.Head = head
}

// answer finds a server that answers and passes the answer on.
func (c *call) answer(ctx context.Context, req *llm.Request) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watchdog := time.AfterFunc(silence, func() { cancel(&backend.Unavailable{Err: errSilent}) })
	defer watchdog.Stop()

	excluded := make(map[string]bool)
	var failed error
	for range maxAttempts {
		p, err := c.plan(ctx, req, excluded)
		if err != nil {
			return cmp.Or(failed, err) // why the servers did not answer matters more
		}
		out := c.compose(req, p)
		if err := c.reserve(ctx, out); err != nil {
			return err
		}
		body, err := llm.Encode(out)
		if err != nil {
			return err
		}
		key := c.answers.key(c.agent.ID, p.target.ID, out, body)
		if kept, ok := c.answers.get(key); ok {
			c.adopt(p)
			return c.repeatAnswer(ctx, kept)
		}
		patience := impatient
		if c.alone {
			patience = patient
		}
		watchdog.Reset(silence)
		resp, other, err := c.send(ctx, nil, body, patience)
		if other {
			excluded[p.target.ID], failed = true, err
			continue
		}
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusOK {
			c.adopt(p)
			watched := &heartbeat{resp.Body, func() { watchdog.Reset(silence) }}
			defer watched.Close() //nolint:errcheck // the answer has been read
			if out.Stream && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
				return c.relayStream(ctx, watched, req)
			}
			return c.relayBody(ctx, watched, req, key)
		}
		c.release(ctx)
		note, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if err != nil {
			return err
		}
		if tooLong(note) && !c.tight[p.target.ID] {
			// The conversation is longer than estimated. Shorten it and try again.
			if c.tight == nil {
				c.tight = make(map[string]bool)
			}
			c.tight[p.target.ID] = true
			continue
		}
		c.adopt(p)
		return c.relayRefusal(ctx, resp, note)
	}
	return cmp.Or(failed, error(access.Refuse(http.StatusBadRequest, codeContext, "The conversation is too long for the models that may answer.")))
}

// send asks the target for an answer. When it fails, other tells whether
// another server may be asked instead. A server that refuses the gateway's key
// or does not know the model is no better than one that is down, and neither
// is the agent's fault.
func (c *call) send(ctx context.Context, header http.Header, body []byte, patience time.Duration) (resp *http.Response, other bool, err error) {
	t, note := c.target, []byte(nil)
	resp, err = c.Pool.Send(ctx, t.Backend, t.APIKey, c.api.Path(), header, body, patience)
	if err == nil {
		// When the server holds the conversation, 404 says that it has
		// forgotten it, which the agent must know.
		s := resp.StatusCode
		if refused := s == http.StatusUnauthorized || s == http.StatusForbidden || s == http.StatusNotFound && !c.bound; !refused {
			return resp, false, nil
		}
		note, _ = io.ReadAll(io.LimitReader(resp.Body, 300))
		_ = resp.Body.Close()
		err = &backend.Unavailable{Status: s}
	}
	c.release(ctx)
	var u *backend.Unavailable
	if other = errors.As(err, &u) && ctx.Err() == nil; other {
		c.Log.Warn("a model server did not answer", "backend", t.Backend.Name, "model", t.ModelID, "error", err, "answer", string(note))
	}
	return nil, other, err
}

// tooLong recognises the error of a server whose context window is exceeded.
func tooLong(answer []byte) bool {
	text := strings.ToLower(string(answer[:min(len(answer), 4000)]))
	return strings.Contains(text, "context") && (strings.Contains(text, "length") || strings.Contains(text, "window") || strings.Contains(text, "exceed") || strings.Contains(text, "too long"))
}

// heartbeat calls a function whenever data arrives.
type heartbeat struct {
	io.ReadCloser
	beat func()
}

func (h *heartbeat) Read(p []byte) (int, error) {
	n, err := h.ReadCloser.Read(p)
	if n > 0 {
		h.beat()
	}
	return n, err
}

// compose builds the request that the target of a plan receives.
func (c *call) compose(req *llm.Request, p *plan) *llm.Request {
	c.target = p.target
	out := *req
	viewed, _ := p.view.Apply(req.Messages)
	// The view may have fewer messages than the conversation. What is left of
	// the end is unchanged, so positions are counted from there.
	since := min(max(len(viewed)-(len(req.Messages)-p.since), 0), len(viewed))
	out.Messages = continuity.Adapt(viewed, since, dialect(p.target))
	out.Model = p.target.UpstreamName
	if out.Stream {
		options := llm.StreamOptions{}
		if req.StreamOptions != nil {
			options = *req.StreamOptions
		}
		options.IncludeUsage = true
		out.StreamOptions = &options
	}
	tools := countTools(out.Tools)
	c.sent, c.messages = tools.Add(countMessages(out.Messages)), len(out.Messages)
	c.trimmed = 0
	if p.view.Cut > 0 {
		full := c.Estimator.Estimate(p.target.ModelID, tools.Add(countMessages(req.Messages)), len(req.Messages))
		c.trimmed = max(full-c.size(p.target), 0)
	}
	return &out
}

// reserve holds the expected cost on the budgets and lowers the output limit
// when little is left.
func (c *call) reserve(ctx context.Context, out *llm.Request) error {
	answer := c.room(c.target, out.OutputLimit()).answer
	known := tokens.Counts{}
	if !c.fresh() {
		last := len(out.Messages) - 1
		for last >= 0 && out.Messages[last].Role != llm.Assistant {
			last--
		}
		known = countMessages(out.Messages[:last+1])
	}
	limit, err := c.holdBudget(ctx, c.size(c.target), c.Estimator.Estimate(c.target.ModelID, known, 0), answer)
	if err != nil || limit == 0 {
		return err
	}
	if out.MaxCompletionTokens > 0 {
		out.MaxCompletionTokens = min(out.MaxCompletionTokens, limit)
	} else {
		out.MaxTokens = limit
	}
	return nil
}

// size estimates the prompt tokens of the current request on a server.
func (c *call) size(d *control.Deployment) int64 {
	return c.Estimator.Estimate(d.ModelID, c.sent, c.messages)
}

// fresh reports whether the target has not cached the conversation.
func (c *call) fresh() bool {
	s := c.session
	return s.DeploymentID != c.target.ID || s.Steps == 0 || time.Since(s.LastAt.Time) > c.Config.Routing.CacheLifetime
}

// holdBudget reserves the cost of a call and returns the output limit that the
// budgets leave, or 0 when there is none.
func (c *call) holdBudget(ctx context.Context, input, cached, output int64) (int64, error) {
	price := c.target.Price.V
	hold, err := budget.Reserve(ctx, c.DB, c.rules.Budgets, c.subject(), budget.Need{
		InputUSD: router.Cost(price, router.Load{In: input, Cached: min(cached, input)}), InputTokens: input, OutputPrice: price.Out / 1e6, OutputCap: output,
	})
	if err != nil {
		var exceeded *budget.Exceeded
		if errors.As(err, &exceeded) {
			c.pressure.Store(c.agent.ID, 1.0)
			return 0, c.deny(ctx, refusalOf(ctx, err), "budget:"+exceeded.Budget.ID, nil)
		}
		return 0, err
	}
	c.hold = hold
	c.pressure.Store(c.agent.ID, hold.Pressure)
	return hold.OutputCap, nil
}

func (c *call) subject() budget.Subject {
	return budget.Subject{Team: c.agent.Spec.V.Team, Agent: c.agent.ID, Session: c.session.ID}
}

// release gives a reservation back when no server took the request.
func (c *call) release(ctx context.Context) {
	if c.hold == nil {
		return
	}
	ctx, cancel := afterwards(ctx)
	defer cancel()
	if err := c.DB.Tx(ctx, func(tx *store.Tx) error { return c.hold.Settle(ctx, tx, 0, 0) }); err != nil {
		c.Log.Error("cannot release a budget reservation", "error", err)
	}
	c.hold = nil
}

// afterwards returns a context for work that must be done even when the client
// is gone.
func afterwards(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
}

// rewriter returns what puts replaced values back into an answer, or nil.
func (c *call) rewriter() *llm.Rewriter {
	if c.vault.Empty() {
		return nil
	}
	return &llm.Rewriter{Open: func(json bool) llm.TextStream { return c.vault.Restorer(json) }}
}

// relayStream passes a streamed answer on, event by event. The end marker is
// sent only after everything has been recorded.
func (c *call) relayStream(ctx context.Context, body io.Reader, req *llm.Request) error {
	wantsUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
	c.headers()
	h := c.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	c.w.WriteHeader(http.StatusOK)
	c.answered = true
	out := http.NewResponseController(c.w)
	_ = out.Flush()

	var (
		assembler llm.Assembler
		first     time.Time
		done      bool
		problem   error
		events    = llm.NewEventReader(body)
		rewriter  = c.rewriter()
	)
	for {
		event, err := events.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				problem = err
			}
			break
		}
		if event.Done() {
			done = true
			break
		}
		if first.IsZero() {
			first = time.Now()
		}
		raw := event.Raw
		data := event.Data
		if rewriter != nil {
			if changed, err := rewriter.Chunk(event.Data); err == nil {
				data = changed
				raw = slices.Concat([]byte("data: "), changed, []byte("\n\n"))
			}
		}
		usageOnly, err := assembler.Add(data)
		if err == nil && usageOnly && !wantsUsage {
			continue
		}
		if _, err := c.w.Write(raw); err != nil {
			problem = err
			break
		}
		_ = out.Flush()
	}
	answer := assembler.Answer()
	res := result{answer: &answer, used: answer.Tokens, metered: answer.Metered, first: first}
	switch {
	case ctx.Err() != nil:
		problem = context.Cause(ctx)
	case !done && problem == nil && answer.Finish == "":
		problem = errors.New("the model server ended the answer early")
	}
	if problem != nil {
		res.failed = problem.Error()
	} else if answer.Failed() {
		res.failed = "the model server reported an error"
	}
	c.settle(ctx, res, req)
	if problem != nil {
		message := access.Refuse(http.StatusBadGateway, codeInterrupted, "The answer was interrupted: %s", problem)
		if r := refusalOf(ctx, problem); r != nil {
			message = r
		}
		if note, err := llm.Encode(errorBody(c.api, message)); err == nil {
			_, _ = c.w.Write(slices.Concat([]byte("data: "), note, []byte("\n\n")))
		}
		return nil
	}
	_, _ = io.WriteString(c.w, "data: [DONE]\n\n")
	return nil
}

// relayBody passes a complete answer on.
func (c *call) relayBody(ctx context.Context, from io.Reader, req *llm.Request, key string) error {
	body, err := io.ReadAll(io.LimitReader(from, maxAnswer))
	if err != nil {
		c.settle(ctx, result{failed: err.Error()}, req)
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return &backend.Unavailable{Err: err}
	}
	if rewriter := c.rewriter(); rewriter != nil {
		if changed, err := rewriter.Body(body); err == nil {
			body = changed
		}
	}
	answer, err := llm.ParseResponse(body)
	res := result{answer: &answer, used: answer.Tokens, metered: answer.Metered}
	switch {
	case err != nil:
		res.answer, res.failed = nil, err.Error()
	case answer.Failed():
		res.failed = "the model server reported an error"
	default:
		c.answers.put(key, kept{body: body, used: answer.Tokens})
	}
	c.settle(ctx, res, req)
	if err != nil {
		return access.Refuse(http.StatusBadGateway, codeInterrupted, "The model server sent an answer that cannot be read.")
	}
	c.reply(http.StatusOK, body)
	return nil
}

func (c *call) reply(status int, body []byte) {
	c.headers()
	c.w.Header().Set("Content-Type", "application/json")
	c.w.WriteHeader(status)
	c.answered = true
	_, _ = c.w.Write(body)
}

// repeatAnswer sends an answer that was given to the same request before.
func (c *call) repeatAnswer(ctx context.Context, k kept) error {
	c.settle(ctx, result{cached: true, metered: true, spared: k.used}, nil)
	c.w.Header().Set("X-Agentgov-Cache", "hit")
	c.reply(http.StatusOK, k.body)
	return nil
}

// relayRefusal passes on that the model server does not accept the request.
func (c *call) relayRefusal(ctx context.Context, resp *http.Response, body []byte) error {
	c.settle(ctx, result{metered: true, failed: "the model server answered " + resp.Status}, nil)
	c.headers()
	for name, values := range maps.All(resp.Header) {
		if name == "Content-Type" || name == "Retry-After" || name == "X-Should-Retry" {
			c.w.Header()[name] = values
		}
	}
	c.w.WriteHeader(resp.StatusCode)
	c.answered = true
	_, _ = io.Copy(c.w, bytes.NewReader(body))
	return nil
}
