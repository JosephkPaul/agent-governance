package api

import (
	"cmp"
	"net/http"

	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/sprawl"
)

// sprawl adds the endpoints for unregistered agents and for problems with
// registered ones.
func (a *API) sprawl(mux *http.ServeMux) {
	a.on(mux, "GET /discoveries", identity.Viewer, func(r *request) (any, error) {
		return sprawl.Discoveries(r.Context(), a.DB, r.query("status"))
	})
	// The scanner reports here, from a laptop or a pipeline.
	a.on(mux, "POST /discoveries", identity.Operator, func(r *request) (any, error) {
		in, err := read[struct {
			Sightings []sprawl.Sighting `json:"sightings"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		for i := range in.Sightings {
			in.Sightings[i].Source = sprawl.Repository
		}
		return sprawl.Sight(r.Context(), a.DB, r.actor, in.Sightings...)
	})
	a.on(mux, "POST /discoveries/{id}/resolve", identity.Operator, func(r *request) (any, error) {
		in, err := read[struct {
			Status  string `json:"status"`
			AgentID string `json:"agent_id"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		switch in.Status {
		case sprawl.Open, sprawl.Ignored:
		case sprawl.Registered:
			if _, err := a.Registry.Get(r.Context(), in.AgentID); err != nil {
				return nil, bad("Name the registered agent that this is.")
			}
		default:
			return nil, bad("The status must be open, registered, or ignored.")
		}
		return nil, sprawl.Resolve(r.Context(), a.DB, r.actor, r.PathValue("id"), in.Status, in.AgentID)
	})

	a.on(mux, "GET /findings", identity.Viewer, func(r *request) (any, error) {
		return sprawl.Findings(r.Context(), a.DB, cmp.Or(r.query("status"), sprawl.Open))
	})
	a.on(mux, "POST /findings/check", identity.Operator, func(r *request) (any, error) {
		if err := a.CheckSprawl(r.Context()); err != nil {
			return nil, err
		}
		return sprawl.Findings(r.Context(), a.DB, sprawl.Open)
	})
	// Dismissing a finding accepts a risk, so it takes the same role as an
	// approval.
	for path, dismiss := range map[string]bool{"dismiss": true, "reopen": false} {
		a.on(mux, "POST /findings/{id}/"+path, identity.Approver, func(r *request) (any, error) {
			in, err := read[struct {
				Reason string `json:"reason"`
			}](r.Request)
			if err != nil {
				return nil, err
			}
			if dismiss && in.Reason == "" {
				return nil, bad("Say why this can be accepted.")
			}
			return nil, sprawl.Dismiss(r.Context(), a.DB, r.actor, r.PathValue("id"), in.Reason, dismiss)
		})
	}
}
