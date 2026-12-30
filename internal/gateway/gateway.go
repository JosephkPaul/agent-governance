// Package gateway is the endpoint that agents use to reach models. For every
// request it checks what the agent may do, picks a model, keeps the context of
// the task when the model changes, and records what happened.
package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/guard"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/metrics"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tokens"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

// Services are the parts of the platform that the gateway works with.
type Services struct {
	Config    config.Config
	DB        *store.DB
	Keys      *secrets.Keyring
	Rules     *control.Watcher
	Gate      *access.Gate
	Audit     *audit.Log
	Pool      *backend.Pool
	Arms      *router.Arms
	Estimator *tokens.Estimator
	Tokens    *identity.Tokens
	People    *identity.People
	Metrics   *metrics.Metrics
	Log       *slog.Logger
	// Export receives every span, for forwarding to another collector. It must
	// not block. Nil switches it off.
	Export func([]trace.Span)
}

// Gateway serves the model APIs.
type Gateway struct {
	Services
	guard    *guard.Guard
	router   *router.Router
	answers  *answers
	pressure sync.Map // agent ID to how close its budget is to the limit
}

// New returns a gateway.
func New(s Services) *Gateway {
	g := &Gateway{Services: s, guard: guard.New(s.Keys, s.Config.Guard), router: router.New(s.Arms, s.Config.Routing)}
	if s.Config.Tokens.CacheResponses {
		g.answers = newAnswers()
	}
	return g
}

// Register adds the endpoints for agents.
func (g *Gateway) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/chat/completions", g.serve(llm.ChatAPI, (*call).chat))
	mux.HandleFunc("POST /v1/responses", g.serve(llm.ResponsesAPI, (*call).passThrough))
	mux.HandleFunc("POST /v1/messages", g.serve(llm.MessagesAPI, (*call).passThrough))
	mux.HandleFunc("POST /v1/messages/count_tokens", g.serve(llm.MessagesAPI, (*call).countTokens))
	mux.HandleFunc("POST /v1/embeddings", g.serve(llm.EmbeddingsAPI, (*call).passThrough))
	mux.HandleFunc("GET /v1/models", g.serve("", (*call).models))
	mux.HandleFunc("POST /v1/outcomes", g.serve("", (*call).outcome))
	mux.HandleFunc("GET /v1/sessions/{id}/state", g.serve("", (*call).taskState))
	mux.HandleFunc("POST /v1/traces", g.traces)
	mux.HandleFunc("POST /oauth/token", g.token)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", g.authorizationServer)
}

// serve admits the agent, runs a handler, and answers its error.
func (g *Gateway) serve(api llm.API, handle func(*call, context.Context, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, g.Config.Gateway.MaxBodyMB<<20)
		ctx, caller, done, err := g.Gate.Admit(r.Context(), access.Credential(r))
		if err != nil {
			g.fail(ctx, w, api, err)
			return
		}
		defer done()
		c := &call{Gateway: g, w: w, api: api, caller: caller, agent: caller.Agent, rules: caller.Rules, started: time.Now(), trace: trace.ParseContext(r.Header.Get("Traceparent"))}
		if err := handle(c, ctx, r); err != nil && !c.answered {
			g.fail(ctx, w, api, err)
		}
	}
}
