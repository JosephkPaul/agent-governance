package gateway

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/tokens"
)

// passThrough serves the APIs whose content must not be changed, because
// signatures or the state on the server depend on it. They are routed when a
// session starts and then stay with their model.
func (c *call) passThrough(ctx context.Context, r *http.Request) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	env, err := llm.ParseEnvelope(body)
	if err != nil {
		return access.Refuse(http.StatusBadRequest, codeInvalid, "The request is not valid JSON: %s", err)
	}
	if c.want, err = c.resolve(env.Model); err != nil {
		return err
	}
	if c.api == llm.EmbeddingsAPI && c.want.models == nil {
		return access.Refuse(http.StatusBadRequest, codeInvalid, "Name the embedding model. Vectors of different models cannot be compared, so the gateway does not choose one.")
	}
	c.digest = c.Keys.Digest(body)
	c.sent, c.messages = tokens.Count(string(env.Extra)), 1
	size := c.Estimator.Estimate("", c.sent, 1)
	o := openingOfEnvelope(&env)
	o.hint, o.size = o.hint+sessionHint(r), size
	if err := c.begin(ctx, r, o); err != nil {
		return err
	}
	c.inspect(env.Results(), nil)
	c.guard.Text(&c.vault, string(env.Extra)) // only to notice what is in it
	c.session.Sensitive = c.session.Sensitive || !c.vault.Empty()

	header := make(http.Header)
	for _, name := range []string{"Anthropic-Version", "Anthropic-Beta", "Openai-Beta", "Accept"} {
		if v := r.Header.Values(name); len(v) > 0 {
			header[name] = v
		}
	}
	return c.forward(ctx, &env, header, size, o.previous != "")
}

// openingOfEnvelope reads what identifies the task of a pass-through request.
func openingOfEnvelope(env *llm.Envelope) opening {
	var extra struct {
		Previous string `json:"previous_response_id"`
		CacheKey string `json:"prompt_cache_key"`
		Metadata struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
		Tools []struct {
			Name     string `json:"name"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
		Input jsontext.Value `json:"input"`
	}
	_ = json.Unmarshal(env.Extra, &extra, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	o := opening{hint: extra.CacheKey + extra.Metadata.UserID, previous: extra.Previous}
	o.system, o.user = env.Opening()
	for _, t := range extra.Tools {
		o.tools = append(o.tools, cmp.Or(t.Name, t.Function.Name))
	}
	for _, m := range extra.Messages {
		o.continues = o.continues || m.Role == llm.Assistant
	}
	if extra.Input.Kind() == '[' {
		o.continues = o.continues || strings.Contains(string(extra.Input), `"function_call_output"`) || strings.Contains(string(extra.Input), `"assistant"`)
	}
	return o
}

func (c *call) forward(ctx context.Context, env *llm.Envelope, header http.Header, size int64, bound bool) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	watchdog := time.AfterFunc(silence, func() { cancel(&backend.Unavailable{Err: errSilent}) })
	defer watchdog.Stop()
	excluded := make(map[string]bool)
	asked := env.OutputLimit()
	var failed error
	for range maxAttempts {
		p, err := c.pick(ctx, excluded, size, asked, bound)
		if err != nil {
			return cmp.Or(failed, err)
		}
		c.target = p.target
		env.Model = p.target.UpstreamName
		_, output := c.room(p.target, asked)
		if c.api == llm.EmbeddingsAPI {
			output = 0
		}
		known := int64(0)
		if !c.fresh() {
			known = size * 3 / 4
		}
		limit, err := c.holdBudget(ctx, size, known, output)
		if err != nil {
			return err
		}
		if limit > 0 {
			switch c.api {
			case llm.MessagesAPI:
				env.MaxTokens = limit
			case llm.ResponsesAPI:
				env.MaxOutputTokens = limit
			}
		}
		body, err := llm.Encode(env)
		if err != nil {
			return err
		}
		if c.api == llm.MessagesAPI && p.target.APIKey != "" {
			header.Set("X-Api-Key", p.target.APIKey)
		}
		watchdog.Reset(silence)
		resp, err := c.Pool.Send(ctx, p.target.Backend, p.target.APIKey, c.api.Path(), header, body, patient) //nolint:bodyclose // closed through the heartbeat
		var u *backend.Unavailable
		switch {
		case errors.As(err, &u) && ctx.Err() == nil:
			c.release(ctx)
			c.Log.Warn("a model server did not answer", "backend", p.target.Backend.Name, "model", p.target.ModelID, "error", err)
			excluded[p.target.ID], failed = true, err
			continue
		case err != nil:
			c.release(ctx)
			return err
		}
		watched := &heartbeat{resp.Body, func() { watchdog.Reset(silence) }}
		defer watched.Close() //nolint:errcheck // the answer has been read
		c.adopt(p)
		if resp.StatusCode == http.StatusOK && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			return c.meterStream(ctx, watched)
		}
		return c.meterBody(ctx, resp, watched)
	}
	return failed
}

// pick chooses a deployment for a pass-through request.
func (c *call) pick(ctx context.Context, excluded map[string]bool, size, asked int64, bound bool) (*plan, error) {
	n := need{kind: catalog.Chat}
	if c.api == llm.EmbeddingsAPI {
		n.kind = catalog.Embedding
	}
	options, err := c.options(ctx, n, excluded)
	if err != nil {
		return nil, err
	}
	s := c.session
	if d := options[s.DeploymentID]; d != nil {
		return &plan{target: d}, nil
	}
	if bound && s.DeploymentID != "" {
		return nil, access.Refuse(http.StatusServiceUnavailable, codeUnavailable, "The model server that holds this conversation is not available.")
	}
	var all, same []*control.Deployment
	for _, d := range options {
		window, output := c.room(d, asked)
		if n.kind == catalog.Chat && size+output > window {
			continue
		}
		all = append(all, d)
		if d.ModelID == s.ModelID {
			same = append(same, d)
		}
	}
	if len(same) > 0 {
		all = same
	}
	if len(all) == 0 {
		return nil, access.Refuse(http.StatusBadRequest, codeContext, "The request has about %d tokens, which is more than any allowed model can take.", size)
	}
	slices.SortFunc(all, func(a, b *control.Deployment) int { return cmp.Compare(a.ID, b.ID) })
	risk := c.agent.Spec.V.RiskTier
	choice, d := c.choose(all, router.Query{
		Task: s.Task, Complexity: s.Complexity, Mode: c.want.mode, Incumbent: s.ModelID, Pressure: c.budgetPressure(), Tokens: expected(size, defaultOutput, true),
		Explore: s.DeploymentID == "" && risk != "high", Trial: s.DeploymentID == "" && risk == "low",
	})
	p := &plan{target: d, choice: choice, reason: choice.Reason}
	switch {
	case len(excluded) > 0:
		p.reason = router.ReasonFailover
	case c.want.models != nil && !c.want.models[s.ModelID]:
		p.reason = router.ReasonRequested
	case s.DeploymentID != "":
		p.reason = router.ReasonFailover
	}
	return p, nil
}

// meterStream passes a stream on unchanged and reads what has to be recorded.
func (c *call) meterStream(ctx context.Context, body io.Reader) error {
	c.headers()
	h := c.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	c.w.WriteHeader(http.StatusOK)
	c.answered = true
	out := http.NewResponseController(c.w)
	_ = out.Flush()

	meter := llm.NewMeter(c.api)
	events := llm.NewEventReader(body)
	var first time.Time
	var problem error
	var last []byte // held back until the call has been recorded
	for {
		event, err := events.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				problem = err
			}
			break
		}
		if first.IsZero() {
			first = time.Now()
		}
		meter.Event(event)
		if len(last) > 0 {
			if _, err := c.w.Write(last); err != nil {
				problem = err
				break
			}
			_ = out.Flush()
		}
		last = append(last[:0], event.Raw...)
		if !final(event) {
			if _, err := c.w.Write(last); err != nil {
				problem = err
				break
			}
			_ = out.Flush()
			last = last[:0]
		}
	}
	res := result{id: meter.ID, calls: meter.Calls, used: meter.Tokens(), metered: meter.Metered, first: first}
	if ctx.Err() != nil {
		problem = context.Cause(ctx)
	}
	switch {
	case problem != nil:
		res.failed = problem.Error()
	case meter.Failed:
		res.failed = "the model server reported an error"
	}
	c.settle(ctx, res, nil)
	if problem != nil {
		message := access.Refuse(http.StatusBadGateway, codeInterrupted, "The answer was interrupted: %s", problem)
		if r := refusalOf(ctx, problem); r != nil {
			message = r
		}
		if note, err := llm.Encode(errorBody(c.api, message)); err == nil {
			last = slices.Concat([]byte("event: error\ndata: "), note, []byte("\n\n"))
		}
	}
	_, _ = c.w.Write(last)
	return nil
}

// final reports whether an event ends a stream.
func final(e llm.Event) bool {
	return e.Name == "message_stop" || e.Name == "response.completed" || e.Name == "response.failed" || e.Name == "response.incomplete" || e.Done()
}

// meterBody does the same with an answer in one piece.
func (c *call) meterBody(ctx context.Context, resp *http.Response, from io.Reader) error {
	body, err := io.ReadAll(io.LimitReader(from, maxAnswer))
	if err != nil {
		c.settle(ctx, result{failed: err.Error()}, nil)
		return cmp.Or(context.Cause(ctx), error(&backend.Unavailable{Err: err}))
	}
	meter := llm.NewMeter(c.api)
	res := result{}
	if err := meter.Body(body); err != nil {
		res.failed = err.Error()
	}
	res.id, res.calls, res.used, res.metered = meter.ID, meter.Calls, meter.Tokens(), meter.Metered
	switch {
	case resp.StatusCode != http.StatusOK:
		res.failed, res.metered = "the model server answered "+resp.Status, true
	case meter.Failed:
		res.failed = "the model server reported an error"
	}
	c.settle(ctx, res, nil)
	c.reply(resp.StatusCode, body)
	return nil
}

// countTokens estimates the size of a request, which the clients of this API
// use to decide when to shorten a conversation.
func (c *call) countTokens(_ context.Context, r *http.Request) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	env, err := llm.ParseEnvelope(body)
	if err != nil {
		return access.Refuse(http.StatusBadRequest, codeInvalid, "The request is not valid JSON: %s", err)
	}
	if c.want, err = c.resolve(env.Model); err != nil {
		return err
	}
	model := ""
	for id := range c.want.models {
		model = id
	}
	writeJSON(c.w, http.StatusOK, map[string]int64{"input_tokens": c.Estimator.Estimate(model, tokens.Count(string(env.Extra)), 1)})
	return nil
}
