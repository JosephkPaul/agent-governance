package api

import (
	"cmp"
	"net/http"
	"slices"
	"strings"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/report"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/sprawl"
)

// agentRow is an agent in the inventory.
type agentRow struct {
	registry.Agent
	Stopped  string        `json:"stopped"` // why it cannot run, or empty
	Running  int           `json:"running"`
	Findings int           `json:"findings"`
	Usage    report.Totals `json:"usage"` // of the last 30 days
}

// permission says whether an agent may use a model or a tool right now.
type permission struct {
	Name    string `json:"name"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
	Effect  string `json:"effect,omitzero"`
}

type agentPage struct {
	agentRow
	Revisions []registry.Revision `json:"revisions"`
	Keys      []registry.Key      `json:"keys"`
	Sessions  []session.Session   `json:"sessions"`
	Issues    []sprawl.Finding    `json:"issues"`
	Models    []permission        `json:"models"`
	Tools     []permission        `json:"tools"`
	Report    report.Usage        `json:"report"`
}

func (a *API) agents(mux *http.ServeMux) {
	a.on(mux, "GET /agents", identity.Viewer, func(r *request) (any, error) {
		rows, _, err := a.inventory(r)
		return rows, err
	})
	a.on(mux, "GET /agents/{id}", identity.Viewer, a.agent)
	a.on(mux, "POST /agents", identity.Operator, func(r *request) (any, error) {
		spec, err := read[registry.Spec](r.Request)
		if err != nil {
			return nil, err
		}
		return a.Registry.Create(r.Context(), r.actor, "manual", spec)
	})
	a.on(mux, "POST /agents/similar", identity.Viewer, func(r *request) (any, error) {
		spec, err := read[registry.Spec](r.Request)
		if err != nil {
			return nil, err
		}
		return sprawl.SimilarTo(spec, sorted(a.Rules.Now())), nil
	})
	a.on(mux, "PUT /agents/{id}", identity.Operator, func(r *request) (any, error) {
		spec, err := read[registry.Spec](r.Request)
		if err != nil {
			return nil, err
		}
		return a.Registry.Update(r.Context(), r.actor, r.PathValue("id"), spec)
	})

	type note struct {
		Note string `json:"note"`
	}
	for path, decide := range map[string]func(*request, string) (registry.Agent, error){
		"approve": func(r *request, n string) (registry.Agent, error) {
			return a.Registry.Approve(r.Context(), r.actor, r.PathValue("id"), n)
		},
		"reject": func(r *request, n string) (registry.Agent, error) {
			return a.Registry.Reject(r.Context(), r.actor, r.PathValue("id"), n)
		},
		"confirm": func(r *request, n string) (registry.Agent, error) {
			return a.Registry.Confirm(r.Context(), r.actor, r.PathValue("id"), n)
		},
	} {
		a.on(mux, "POST /agents/{id}/"+path, identity.Approver, func(r *request) (any, error) {
			in, err := read[note](r.Request)
			if err != nil {
				return nil, err
			}
			return decide(r, in.Note)
		})
	}
	a.on(mux, "POST /agents/{id}/contain", identity.Operator, a.contain)
	a.on(mux, "POST /agents/{id}/keys", identity.Operator, func(r *request) (any, error) {
		in, err := read[struct {
			Label string `json:"label"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		k, secret, err := a.Registry.IssueKey(r.Context(), r.actor, r.PathValue("id"), in.Label)
		return map[string]any{"key": k, "secret": secret}, err
	})
	a.on(mux, "DELETE /agents/{id}/keys/{key}", identity.Operator, func(r *request) (any, error) {
		return nil, a.Registry.RevokeKey(r.Context(), r.actor, r.PathValue("id"), r.PathValue("key"))
	})
	a.on(mux, "POST /halt", identity.Operator, func(r *request) (any, error) {
		in, err := read[struct {
			Halted bool   `json:"halted"`
			Reason string `json:"reason"`
		}](r.Request)
		switch {
		case err != nil:
			return nil, err
		case strings.TrimSpace(in.Reason) == "":
			return nil, bad("Say why. The reason is shown to everybody whose agent stops or starts.")
		case !in.Halted && !r.user.Role.Includes(identity.Admin):
			return nil, &problem{http.StatusForbidden, "Anybody who operates agents can stop them all, but only an administrator can let them run again."}
		}
		return nil, a.Registry.Halt(r.Context(), r.actor, in.Halted, in.Reason)
	})
}

// contain stops an agent or lets it run again. Stopping is easy, because it is
// urgent; lifting a stop is a decision for an administrator.
func (a *API) contain(r *request) (any, error) {
	in, err := read[struct {
		State  string `json:"state"`
		Reason string `json:"reason"`
	}](r.Request)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Reason) == "" {
		return nil, bad("Say why. The reason is shown to the owner of the agent.")
	}
	now, err := a.Registry.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	severity := []string{registry.Active, registry.Quarantined, registry.Suspended, registry.Retired}
	if slices.Index(severity, in.State) < slices.Index(severity, now.Containment) && !r.user.Role.Includes(identity.Admin) {
		return nil, &problem{http.StatusForbidden, "Only an administrator can lift the stop of an agent."}
	}
	return a.Registry.Contain(r.Context(), r.actor, r.PathValue("id"), in.State, in.Reason)
}

func sorted(rules *control.Snapshot) []*registry.Agent {
	out := make([]*registry.Agent, 0, len(rules.Agents))
	for _, a := range rules.Agents {
		out = append(out, a)
	}
	slices.SortFunc(out, func(x, y *registry.Agent) int {
		return cmp.Or(cmp.Compare(strings.ToLower(x.Spec.V.Name), strings.ToLower(y.Spec.V.Name)), cmp.Compare(x.ID, y.ID))
	})
	return out
}

func (a *API) inventory(r *request) ([]agentRow, []sprawl.Finding, error) {
	rules := a.Rules.Now()
	usage, err := report.Of(r.Context(), a.DB, rules, 30, "")
	if err != nil {
		return nil, nil, err
	}
	used := make(map[string]report.Totals)
	for _, g := range usage.Agents {
		used[g.Key] = g.Totals
	}
	open, err := sprawl.Findings(r.Context(), a.DB, sprawl.Open)
	if err != nil {
		return nil, nil, err
	}
	findings := make(map[string]int)
	for _, f := range open {
		findings[f.AgentID]++
	}
	running := a.Gate.Running()
	rows := []agentRow{}
	for _, agent := range sorted(rules) {
		rows = append(rows, agentRow{Agent: *agent, Stopped: rules.Blocked(agent.ID), Running: running[agent.ID], Findings: findings[agent.ID], Usage: used[agent.ID]})
	}
	return rows, open, nil
}

func (a *API) agent(r *request) (any, error) {
	rows, open, err := a.inventory(r)
	if err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	i := slices.IndexFunc(rows, func(row agentRow) bool { return row.ID == id || row.Slug == id })
	if i < 0 {
		// Registered a moment ago, or never.
		agent, err := a.Registry.Get(r.Context(), id)
		if err != nil {
			return nil, err
		}
		rows, i = []agentRow{{Agent: agent}}, 0
	}
	page := agentPage{agentRow: rows[i], Issues: []sprawl.Finding{}}
	agent, ctx := &page.Agent, r.Context()
	if page.Revisions, err = a.Registry.Revisions(ctx, agent.ID); err != nil {
		return nil, err
	}
	if page.Keys, err = a.Registry.Keys(ctx, agent.ID); err != nil {
		return nil, err
	}
	if page.Sessions, err = session.List(ctx, a.DB, session.Filter{AgentID: agent.ID, Limit: 20}); err != nil {
		return nil, err
	}
	if page.Report, err = report.Of(ctx, a.DB, a.Rules.Now(), 30, agent.ID); err != nil {
		return nil, err
	}
	for _, f := range open {
		if f.AgentID == agent.ID {
			page.Issues = append(page.Issues, f)
		}
	}
	page.Models, page.Tools = permissions(a.Rules.Now(), agent)
	return page, nil
}

// permissions evaluates the rules in force for one agent.
func permissions(rules *control.Snapshot, agent *registry.Agent) (models, tools []permission) {
	subject, spec := control.Subject(agent), &agent.Spec.V
	models, tools = []permission{}, []permission{}
	seen := make(map[string]bool)
	for _, d := range rules.Deployments {
		if seen[d.ModelID] {
			continue
		}
		seen[d.ModelID] = true
		p := permission{Name: d.ModelID, Outcome: audit.Deny, Reason: "The agent is limited to other models."}
		if spec.MayUseModel(d.ModelID) {
			v := rules.Policy.UseModel(subject, d.Policy(), policy.Session{}, false)
			p.Outcome, p.Reason = v.Outcome, v.Reason
		}
		models = append(models, p)
	}
	for name, t := range rules.Tools {
		if !spec.MayUseTool(name) {
			continue // what an agent did not ask for is not worth listing
		}
		p := permission{Name: name, Effect: t.Effect}
		v := rules.Policy.SeeTool(subject, t.Rules)
		if v.Outcome == audit.Allow {
			v = rules.Policy.CallTool(subject, t.Rules, policy.Session{}, map[string]any{}, false)
		}
		p.Outcome, p.Reason = v.Outcome, v.Reason
		tools = append(tools, p)
	}
	byName := func(x, y permission) int { return cmp.Compare(x.Name, y.Name) }
	slices.SortFunc(models, byName)
	slices.SortFunc(tools, byName)
	return models, tools
}
