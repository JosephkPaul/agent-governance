package api

import (
	"net/http"

	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/report"
)

// modelRow is a model of the catalogue with what the platform knows about it.
type modelRow struct {
	catalog.Model
	Class   catalog.Class      `json:"class"`
	Lab     string             `json:"lab"`
	Skill   map[string]float64 `json:"skill"`   // from published results
	Servers []string           `json:"servers"` // where it can run now
	Usage   report.Totals      `json:"usage"`   // of the last 30 days
}

type backendRow struct {
	backend.Backend
	Deployments []backend.Deployment `json:"deployments"`
	HasKey      bool                 `json:"has_key"`
}

func (a *API) models(mux *http.ServeMux) {
	a.on(mux, "GET /models", identity.Viewer, a.catalogue)
	a.on(mux, "POST /models/decide", identity.Approver, func(r *request) (any, error) {
		in, err := read[struct {
			ID    string `json:"id"`
			State string `json:"state"`
			Note  string `json:"note"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		return nil, a.Catalog.Decide(r.Context(), r.actor, in.ID, in.State, in.Note)
	})
	a.on(mux, "POST /models/custom", identity.Admin, func(r *request) (any, error) {
		card, err := read[catalog.Card](r.Request)
		if err != nil {
			return nil, err
		}
		return nil, a.Catalog.PutCustom(r.Context(), r.actor, card)
	})
	a.on(mux, "POST /models/sync", identity.Operator, func(r *request) (any, error) { return nil, a.SyncModels(r.Context()) })

	a.on(mux, "GET /backends", identity.Viewer, a.backends)
	a.on(mux, "POST /backends", identity.Admin, func(r *request) (any, error) { return a.saveBackend(r, "") })
	a.on(mux, "PUT /backends/{id}", identity.Admin, func(r *request) (any, error) { return a.saveBackend(r, r.PathValue("id")) })
	a.on(mux, "DELETE /backends/{id}", identity.Admin, func(r *request) (any, error) {
		return nil, a.Backends.Delete(r.Context(), r.actor, r.PathValue("id"))
	})
	a.on(mux, "POST /backends/refresh", identity.Operator, func(r *request) (any, error) {
		if _, err := a.Backends.Refresh(r.Context()); err != nil {
			return nil, err
		}
		return a.backends(r)
	})
}

func (a *API) catalogue(r *request) (any, error) {
	models, err := a.Catalog.List(r.Context())
	if err != nil {
		return nil, err
	}
	rules := a.Rules.Now()
	usage, err := report.Of(r.Context(), a.DB, rules, 30, "")
	if err != nil {
		return nil, err
	}
	used := make(map[string]report.Totals)
	for _, g := range usage.Models {
		used[g.Key] = g.Totals
	}
	servers := make(map[string][]string)
	for _, d := range rules.Deployments {
		servers[d.ModelID] = append(servers[d.ModelID], d.Backend.Name)
	}
	rows := make([]modelRow, len(models))
	cards, inUse := make([]catalog.Card, len(models)), []string{}
	for i, m := range models {
		card := &m.Card.V
		rows[i] = modelRow{Model: m, Class: card.Class(), Lab: card.Lab(), Skill: rules.Priors[m.ID].Skill, Servers: servers[m.ID], Usage: used[m.ID]}
		cards[i] = *card
		if m.Lifecycle == catalog.Approved || m.Lifecycle == catalog.Trial || used[m.ID].Calls > 0 {
			inUse = append(inUse, m.ID)
		}
	}
	upgrades := catalog.Upgrades(cards, rules.Priors, inUse, []catalog.Class{catalog.OpenSource, catalog.Permissive})
	return map[string]any{"models": rows, "upgrades": upgrades}, nil
}

func (a *API) backends(r *request) (any, error) {
	list, err := a.Backends.List(r.Context())
	if err != nil {
		return nil, err
	}
	deployments, err := a.Backends.Deployments(r.Context())
	if err != nil {
		return nil, err
	}
	rows := make([]backendRow, len(list))
	for i, b := range list {
		rows[i] = backendRow{Backend: b, HasKey: b.Credential != ""}
		for _, d := range deployments {
			if d.BackendID == b.ID && d.Present {
				rows[i].Deployments = append(rows[i].Deployments, d)
			}
		}
	}
	return rows, nil
}

func (a *API) saveBackend(r *request, id string) (any, error) {
	in, err := read[backend.Input](r.Request)
	if err != nil {
		return nil, err
	}
	b, err := a.Backends.Save(r.Context(), r.actor, id, in)
	if err != nil {
		return nil, err
	}
	// The new server should show its models right away, not half a minute
	// later. If it does not answer, its status says so.
	if _, err := a.Backends.Refresh(r.Context()); err != nil {
		a.Log.Warn("cannot ask the model servers for their models", "error", err)
	}
	return b, nil
}
