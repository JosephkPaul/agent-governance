package gateway

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/learn"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/sprawl"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

// models lists what the agent may use.
func (c *call) models(ctx context.Context, _ *http.Request) error {
	c.session = session.New(c.agent.ID, "")
	allowed := make(map[string]*control.Deployment)
	for _, d := range c.rules.Deployments {
		if old := allowed[d.ModelID]; (old == nil || d.ContextWindow > old.ContextWindow) && c.unusable(ctx, d, need{kind: d.Model.Card.V.Kind}) == nil {
			allowed[d.ModelID] = d
		}
	}
	entry := func(id, name, owner string, created time.Time) map[string]any {
		// The fields of two API families that clients read.
		return map[string]any{
			"id": id, "object": "model", "type": "model", "display_name": name, "owned_by": owner, "created": created.Unix(), "created_at": created.UTC().Format(time.RFC3339),
		}
	}
	data := []map[string]any{
		entry("auto", "Best value for the task", "agentgov", time.Unix(0, 0)),
		entry("auto:cost", "Cheapest model that is good enough", "agentgov", time.Unix(0, 0)),
		entry("auto:quality", "Most capable model for the task", "agentgov", time.Unix(0, 0)),
	}
	for _, id := range slices.Sorted(maps.Keys(allowed)) {
		d := allowed[id]
		card := &d.Model.Card.V
		released, _ := time.Parse(time.DateOnly, card.Released)
		e := entry(id, card.Name, card.Lab(), released)
		e["context_length"], e["kind"], e["license"] = d.ContextWindow, card.Kind, card.License
		e["supports_tools"], e["supports_images"] = card.Tools, slices.Contains(card.Inputs, "image")
		data = append(data, e)
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
	return nil
}

// find returns a session of this agent by its ID or by the client's own ID.
func (c *call) find(ctx context.Context, ref string) (*session.Session, error) {
	s, err := session.Get(ctx, c.DB, ref)
	if err == nil {
		return &s, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	found, err := session.Find(ctx, c.DB, c.agent.ID, ref, "")
	if err == nil && found == nil {
		return nil, access.Refuse(http.StatusNotFound, "session_not_found", "There is no session %q.", ref)
	}
	return found, err
}

// outcome stores how a session went. Without outcomes the router has only
// published benchmarks to go by.
func (c *call) outcome(ctx context.Context, r *http.Request) error {
	var in struct {
		Session string   `json:"session"`
		Tier    string   `json:"tier"`
		Source  string   `json:"source"`
		Passed  *bool    `json:"passed"`
		Value   *float64 `json:"value"`
		Note    string   `json:"note"`
	}
	if err := json.UnmarshalRead(r.Body, &in); err != nil {
		return access.Refuse(http.StatusBadRequest, codeInvalid, "The request is not valid JSON: %s", err)
	}
	s, err := c.find(ctx, in.Session)
	if err != nil {
		return err
	}
	if s.AgentID != c.agent.ID {
		return access.Refuse(http.StatusNotFound, "session_not_found", "There is no session %q.", in.Session)
	}
	value := 0.0
	switch {
	case in.Value != nil:
		value = *in.Value
	case in.Passed != nil && *in.Passed:
		value = 1
	case in.Passed == nil:
		return access.Refuse(http.StatusBadRequest, codeInvalid, "Say how it went: \"passed\" with true or false, or \"value\" from 0 to 1.")
	}
	in.Tier, in.Source = cmp.Or(in.Tier, learn.Verified), cmp.Or(in.Source, "agent")
	err = c.DB.Tx(ctx, func(tx *store.Tx) error {
		if err := learn.Report(ctx, tx, s, in.Tier, in.Source, value, in.Note); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Event{Kind: "outcome.report", Actor: "agent:" + c.agent.ID, AgentID: c.agent.ID, SessionID: s.ID, Resource: "model:" + s.ModelID, Detail: map[string]any{
			"tier": in.Tier, "source": in.Source, "value": value,
		}})
	})
	if errors.Is(err, learn.ErrInvalid) {
		return access.Refuse(http.StatusBadRequest, codeInvalid, "%s", err)
	}
	if err != nil {
		return err
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"session": s.ID, "model": s.ModelID, "task": s.Task, "value": value})
	return nil
}

// taskState returns the state of a task as text, so that another agent of the
// same team can continue it.
func (c *call) taskState(ctx context.Context, r *http.Request) error {
	s, err := c.find(ctx, r.PathValue("id"))
	if err != nil {
		return err
	}
	owner, team := c.rules.Agents[s.AgentID], c.agent.Spec.V.Team
	if s.AgentID != c.agent.ID && (owner == nil || team == "" || owner.Spec.V.Team != team) {
		return access.Refuse(http.StatusNotFound, "session_not_found", "There is no session %q.", r.PathValue("id"))
	}
	if s.Capsule == "" {
		return access.Refuse(http.StatusNotFound, "no_task_state", "No task state was stored for this session. An administrator can switch it on with guard.store_task_state.")
	}
	text, err := c.Keys.Decrypt("session:"+s.ID, s.Capsule)
	if err != nil {
		return err
	}
	if err := c.Audit.Append(ctx, audit.Event{
		Kind: "session.handover", Actor: "agent:" + c.agent.ID, AgentID: c.agent.ID, SessionID: s.ID, Resource: "session:" + s.ID, Decision: audit.Allow, Detail: map[string]any{"from": s.AgentID},
	}); err != nil {
		return err
	}
	writeJSON(c.w, http.StatusOK, map[string]any{"session": s.ID, "task": s.Task, "steps": s.Steps, "state": text})
	return nil
}

// token exchanges an agent key for a short-lived access token (RFC 6749,
// section 4.4). A program that only gets the token can do harm for minutes, not
// for months.
func (g *Gateway) token(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, code, description string) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, status, map[string]string{"error": code, "error_description": description})
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if r.PostFormValue("grant_type") != "client_credentials" {
		fail(http.StatusBadRequest, "unsupported_grant_type", "Use grant_type=client_credentials.")
		return
	}
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	if _, _, complete := registry.ParseKey(secret); !complete {
		secret = id + "_" + secret // the key was split into its ID and its secret
	}
	if _, _, isKey := registry.ParseKey(secret); !isKey {
		fail(http.StatusUnauthorized, "invalid_client", "Use an agent key to get an access token.")
		return
	}
	caller, err := g.Gate.Authenticate(secret)
	if err != nil {
		fail(http.StatusUnauthorized, "invalid_client", err.Error())
		return
	}
	if why := caller.Rules.Blocked(caller.Agent.ID); why != "" {
		fail(http.StatusBadRequest, "unauthorized_client", why)
		return
	}
	token, err := g.Tokens.Issue(caller.Agent.ID, caller.KeyID, r.PostFormValue("on_behalf_of"))
	if err != nil {
		g.Log.Error("cannot issue an access token", "error", err)
		fail(http.StatusInternalServerError, "server_error", "The token could not be issued.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"access_token": token, "token_type": "Bearer", "expires_in": int(identity.TokenLifetime.Seconds())})
}

// authorizationServer describes the token endpoint (RFC 8414).
func (g *Gateway) authorizationServer(w http.ResponseWriter, _ *http.Request) {
	issuer := g.Config.Gateway.PublicURL
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer": issuer, "token_endpoint": issuer + "/oauth/token", "grant_types_supported": []string{"client_credentials"}, "response_types_supported": []string{},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
	})
}

// traces accepts spans over OTLP/HTTP, either from an agent with its own key or
// from a central collector with the token of an operator.
func (g *Gateway) traces(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	credential := access.Credential(r)
	var received []trace.Received
	var rejected int64
	var agent *access.Caller
	if strings.HasPrefix(credential, "agu_") {
		u, _, err := g.People.Authenticate(ctx, credential)
		if err != nil || !u.Role.Includes(identity.Operator) {
			g.fail(ctx, w, "", access.Refuse(http.StatusUnauthorized, access.Unauthenticated, "The token is not valid, or its owner may not send traces for all agents."))
			return
		}
	} else {
		// A stopped agent may still report what it did.
		var err error
		if agent, err = g.Gate.Authenticate(credential); err != nil {
			g.fail(ctx, w, "", err)
			return
		}
	}
	data, err := trace.Decode(r.Header, r.Body, g.Config.Gateway.MaxBodyMB<<20)
	switch {
	case errors.Is(err, trace.ErrTooLarge):
		g.fail(ctx, w, "", access.Refuse(http.StatusRequestEntityTooLarge, codeTooLarge, "%s", err))
		return
	case err != nil:
		g.fail(ctx, w, "", access.Refuse(http.StatusBadRequest, codeInvalid, "%s", err))
		return
	}
	received, rejected = trace.Convert(data)
	resolver, err := g.resolver(ctx, agent, received)
	if err == nil {
		err = session.Ingest(ctx, g.DB, received, resolver)
	}
	if err != nil {
		g.Log.Error("cannot store spans", "error", err)
		g.fail(ctx, w, "", access.Refuse(http.StatusServiceUnavailable, codeUnavailable, "The spans could not be stored. Send them again later."))
		return
	}
	kind, body := trace.Answer(r.Header, rejected, "malformed spans were dropped")
	w.Header().Set("Content-Type", kind)
	_, _ = w.Write(body) //nolint:gosec // Protocol Buffers or JSON, never HTML
}

// resolver connects the names in spans with agents and models. Senders that are
// not registered become discoveries.
func (g *Gateway) resolver(ctx context.Context, agent *access.Caller, received []trace.Received) (session.Resolver, error) {
	rules := g.Rules.Now()
	out := session.Resolver{Model: func(name string) (string, func(llm.Tokens) float64) {
		card := rules.Cards.Match(name)
		if card == nil {
			return name, func(llm.Tokens) float64 { return 0 }
		}
		price := card.Price
		for _, d := range rules.Deployments {
			if d.ModelID == card.ID {
				price = d.Price.V
			}
		}
		return card.ID, func(t llm.Tokens) float64 { return router.Cost(price, router.Load(t)) }
	}}
	if agent != nil {
		out.Agent = func(string) (string, string) { return agent.Agent.ID, agent.Agent.Spec.V.DefaultTask }
		return out, nil
	}
	known := make(map[string][2]string)
	for _, a := range rules.Agents {
		for _, name := range []string{a.ID, a.Slug, strings.ToLower(a.Spec.V.Name)} {
			known[name] = [2]string{a.ID, a.Spec.V.DefaultTask}
		}
	}
	var unknown []sprawl.Sighting
	for _, r := range received {
		name := cmp.Or(strings.ToLower(strings.TrimSpace(r.Agent)), "unnamed")
		if _, ok := known[name]; !ok {
			known[name] = [2]string{}
			unknown = append(unknown, sprawl.Sighting{Source: sprawl.Telemetry, Name: cmp.Or(strings.TrimSpace(r.Agent), "unnamed"), Framework: r.Framework})
		}
	}
	if len(unknown) > 0 {
		found, err := sprawl.Sight(ctx, g.DB, "system", unknown...)
		if err != nil {
			return out, err
		}
		for i, d := range found {
			known[strings.ToLower(unknown[i].Name)] = [2]string{cmp.Or(d.AgentID, d.ID), ""}
		}
	}
	out.Agent = func(name string) (string, string) {
		k := known[cmp.Or(strings.ToLower(strings.TrimSpace(name)), "unnamed")]
		return k[0], k[1]
	}
	return out, nil
}
