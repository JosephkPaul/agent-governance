package api

import (
	"net/http"

	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/tools"
)

type toolRow struct {
	tools.Tool
	Public string `json:"public"` // the name that agents see
}

type serverRow struct {
	tools.Server
	Tools    []toolRow `json:"tools"`
	HasToken bool      `json:"has_token"`
}

func (a *API) tools(mux *http.ServeMux) {
	a.on(mux, "GET /servers", identity.Viewer, a.servers)
	a.on(mux, "POST /servers", identity.Admin, func(r *request) (any, error) { return a.saveServer(r, "") })
	a.on(mux, "PUT /servers/{id}", identity.Admin, func(r *request) (any, error) { return a.saveServer(r, r.PathValue("id")) })
	a.on(mux, "DELETE /servers/{id}", identity.Admin, func(r *request) (any, error) {
		return nil, a.Servers.Delete(r.Context(), r.actor, r.PathValue("id"))
	})
	a.on(mux, "POST /servers/refresh", identity.Operator, func(r *request) (any, error) {
		if _, err := a.Servers.Refresh(r.Context()); err != nil {
			return nil, err
		}
		return a.servers(r)
	})
	a.on(mux, "POST /tools/{id}/decide", identity.Approver, func(r *request) (any, error) {
		v, err := read[tools.Verdict](r.Request)
		if err != nil {
			return nil, err
		}
		return a.Servers.Decide(r.Context(), r.actor, r.PathValue("id"), v)
	})
}

func (a *API) servers(r *request) (any, error) {
	servers, err := a.Servers.List(r.Context())
	if err != nil {
		return nil, err
	}
	all, err := a.Servers.Tools(r.Context())
	if err != nil {
		return nil, err
	}
	rows := make([]serverRow, len(servers))
	for i, s := range servers {
		rows[i] = serverRow{Server: s, HasToken: s.Credential != ""}
		for _, t := range all {
			if t.ServerID == s.ID {
				rows[i].Tools = append(rows[i].Tools, toolRow{t, tools.PublicName(s.Name, t.Name)})
			}
		}
	}
	return rows, nil
}

func (a *API) saveServer(r *request, id string) (any, error) {
	in, err := read[tools.Input](r.Request)
	if err != nil {
		return nil, err
	}
	s, err := a.Servers.Save(r.Context(), r.actor, id, in)
	if err != nil {
		return nil, err
	}
	if _, err := a.Servers.Refresh(r.Context()); err != nil {
		a.Log.Warn("cannot ask the tool servers for their tools", "error", err)
	}
	return s, nil
}
