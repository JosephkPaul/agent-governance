package api

import (
	"context"
	"net/http"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/approval"
	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/learn"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/report"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/sprawl"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tools"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

// overview is what somebody sees first: how much is going on, how much of it
// is under control, and what waits for them.
type overview struct {
	Control   store.Control     `json:"control"`
	Coverage  sprawl.Coverage   `json:"coverage"`
	Usage     report.Usage      `json:"usage"`
	Findings  map[string]int    `json:"findings"` // open ones by severity
	Urgent    []sprawl.Finding  `json:"urgent"`
	Approvals int               `json:"approvals"` // waiting for a person
	Reviews   int               `json:"reviews"`   // tools to look at
	Requests  int               `json:"requests"`  // agents, or changes of agents, to approve
	Running   int               `json:"running"`
	Models    map[string]int    `json:"models"` // by lifecycle
	Deployed  int               `json:"deployed"`
	Backends  []backend.Backend `json:"backends"`
}

type sessionRow struct {
	session.Session
	Agent string `json:"agent"`
}

type decisionRow struct {
	session.Decision
	Agent string `json:"agent"`
}

type sessionPage struct {
	sessionRow
	Spans     []trace.Span       `json:"spans"`
	Decisions []session.Decision `json:"decisions"`
	Outcomes  []learn.Outcome    `json:"outcomes"`
}

// insight adds the endpoints for usage, traces, and what was learned from them.
func (a *API) insight(mux *http.ServeMux) {
	a.on(mux, "GET /overview", identity.Viewer, a.overview)
	a.on(mux, "GET /usage", identity.Viewer, func(r *request) (any, error) {
		return a.usage(r.Context(), days(r), r.query("agent"))
	})
	a.on(mux, "GET /routing", identity.Viewer, func(r *request) (any, error) {
		analysis, err := learn.Analyse(r.Context(), a.DB, a.Arms, a.Rules.Now().Priors, days(r))
		if err != nil {
			return nil, err
		}
		decisions, err := session.Decisions(r.Context(), a.DB, "", 50)
		if err != nil {
			return nil, err
		}
		rows := make([]decisionRow, len(decisions))
		for i, d := range decisions {
			rows[i] = decisionRow{d, a.nameOf(d.AgentID)}
		}
		return map[string]any{"analysis": analysis, "decisions": rows}, nil
	})
	a.on(mux, "GET /sessions", identity.Viewer, func(r *request) (any, error) {
		f := session.Filter{AgentID: r.query("agent"), Task: r.query("task"), ModelID: r.query("model"), Limit: min(r.number("limit", 50), 200)}
		if t, err := time.Parse(time.RFC3339, r.query("before")); err == nil {
			f.Before = store.At(t)
		}
		list, err := session.List(r.Context(), a.DB, f)
		if err != nil {
			return nil, err
		}
		rows := make([]sessionRow, len(list))
		for i, s := range list {
			rows[i] = sessionRow{s, a.nameOf(s.AgentID)}
		}
		return rows, nil
	})
	a.on(mux, "GET /sessions/{id}", identity.Viewer, a.session)
	a.on(mux, "POST /sessions/{id}/outcome", identity.Operator, func(r *request) (any, error) {
		in, err := read[struct {
			Value float64 `json:"value"`
			Note  string  `json:"note"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		return nil, a.DB.Tx(r.Context(), func(tx *store.Tx) error {
			s, err := session.Get(r.Context(), tx, r.PathValue("id"))
			if err != nil {
				return err
			}
			return learn.Report(r.Context(), tx, &s, learn.Human, r.actor, in.Value, in.Note)
		})
	})
}

func (a *API) usage(ctx context.Context, days int, agentID string) (report.Usage, error) {
	return report.Of(ctx, a.DB, a.Rules.Now(), a.Arms, days, agentID)
}

func days(r *request) int { return max(1, min(r.number("days", 30), 365)) }

func (a *API) overview(r *request) (any, error) {
	ctx, rules := r.Context(), a.Rules.Now()
	out := overview{Control: rules.Control, Findings: make(map[string]int), Models: make(map[string]int)}
	var err error
	if out.Usage, err = a.usage(ctx, days(r), ""); err != nil {
		return nil, err
	}
	open, err := sprawl.Findings(ctx, a.DB, sprawl.Open)
	if err != nil {
		return nil, err
	}
	out.Coverage = sprawl.Cover(rules.Agents, open)
	for _, f := range open {
		out.Findings[f.Severity]++
	}
	out.Urgent = open[:min(len(open), 6)]
	waiting, err := approval.List(ctx, a.DB, approval.Pending, 1000)
	if err != nil {
		return nil, err
	}
	out.Approvals = len(waiting)
	all, err := a.Servers.Tools(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range all {
		if t.Present && (t.Status == tools.New || t.Status == tools.Changed) {
			out.Reviews++
		}
	}
	for _, agent := range rules.Agents {
		if agent.Approval == registry.Pending || agent.Proposed.V != nil {
			out.Requests++
		}
	}
	for _, n := range a.Gate.Running() {
		out.Running += n
	}
	for _, m := range rules.Models {
		out.Models[m.Lifecycle]++
	}
	deployed := make(map[string]bool)
	for _, d := range rules.Deployments {
		deployed[d.ModelID] = true
	}
	out.Deployed = len(deployed)
	if out.Backends, err = a.Backends.List(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (a *API) session(r *request) (any, error) {
	ctx := r.Context()
	s, err := session.Get(ctx, a.DB, r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	page := sessionPage{sessionRow: sessionRow{s, a.nameOf(s.AgentID)}}
	if page.Spans, err = trace.OfSession(ctx, a.DB, s.ID); err != nil {
		return nil, err
	}
	if page.Decisions, err = session.Decisions(ctx, a.DB, s.ID, 200); err != nil {
		return nil, err
	}
	page.Outcomes, err = store.Select[learn.Outcome](ctx, a.DB, `SELECT `+store.Columns[learn.Outcome]()+` FROM outcomes WHERE session_id = ? ORDER BY at`, s.ID)
	return page, err
}
