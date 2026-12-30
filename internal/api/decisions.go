package api

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/approval"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/budget"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

type approvalRow struct {
	approval.Request
	Agent string `json:"agent"`
}

type budgetRow struct {
	budget.Budget
	Name     string       `json:"name"` // what the budget limits
	Usage    budget.Usage `json:"usage"`
	ResetsAt store.Time   `json:"resets_at,omitzero"`
}

// decisions adds the endpoints for approvals, policies, and budgets.
func (a *API) decisions(mux *http.ServeMux) {
	a.on(mux, "GET /approvals", identity.Viewer, func(r *request) (any, error) {
		list, err := approval.List(r.Context(), a.DB, r.query("status"), r.number("limit", 100))
		if err != nil {
			return nil, err
		}
		rows := make([]approvalRow, len(list))
		for i, q := range list {
			rows[i] = approvalRow{q, a.nameOf(q.AgentID)}
		}
		return rows, nil
	})
	a.on(mux, "GET /approvals/{id}", identity.Viewer, func(r *request) (any, error) {
		q, err := approval.Get(r.Context(), a.DB, r.PathValue("id"))
		return approvalRow{q, a.nameOf(q.AgentID)}, err
	})
	a.on(mux, "POST /approvals/{id}", identity.Approver, func(r *request) (any, error) {
		in, err := read[struct {
			Approve bool   `json:"approve"`
			Note    string `json:"note"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		q, err := approval.Decide(r.Context(), a.DB, r.actor, r.PathValue("id"), in.Approve, in.Note)
		return approvalRow{q, a.nameOf(q.AgentID)}, err
	})

	a.on(mux, "GET /policies", identity.Viewer, func(r *request) (any, error) {
		versions, err := policy.Versions(r.Context(), a.DB)
		return map[string]any{"versions": versions, "schema": policy.Schema(a.Rules.Now().PolicyTools()), "default": policy.Default}, err
	})
	a.on(mux, "POST /policies", identity.Admin, func(r *request) (any, error) {
		in, err := read[struct {
			Source string `json:"source"`
			Note   string `json:"note"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		return policy.Activate(r.Context(), a.DB, r.actor, in.Source, in.Note, a.Rules.Now().PolicyTools())
	})
	a.on(mux, "POST /policies/check", identity.Viewer, func(r *request) (any, error) {
		in, err := read[struct {
			Source string `json:"source"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		return checkDraft(a.Rules.Now(), in.Source), nil
	})
	a.on(mux, "POST /policies/simulate", identity.Viewer, a.simulate)

	a.on(mux, "GET /budgets", identity.Viewer, func(r *request) (any, error) { return a.budgets(r.Context()) })
	a.on(mux, "POST /budgets", identity.Admin, func(r *request) (any, error) {
		b, err := read[budget.Budget](r.Request)
		if err != nil {
			return nil, err
		}
		return budget.Save(r.Context(), a.DB, r.actor, b)
	})
	a.on(mux, "DELETE /budgets/{id}", identity.Admin, func(r *request) (any, error) {
		return nil, budget.Delete(r.Context(), a.DB, r.actor, r.PathValue("id"))
	})
}

// nameOf returns the name of an agent for display.
func (a *API) nameOf(agentID string) string {
	if agent := a.Rules.Now().Agents[agentID]; agent != nil {
		return agent.Spec.V.Name
	}
	return agentID
}

// change is a decision that a draft policy would make differently.
type change struct {
	Agent  string `json:"agent"`
	Kind   string `json:"kind"` // model or tool
	Name   string `json:"name"`
	Before string `json:"before"`
	After  string `json:"after"`
	Reason string `json:"reason"`
}

type draftReport struct {
	Errors   []string `json:"errors"`
	Changes  []change `json:"changes"`
	Compared int      `json:"compared"` // decisions that were compared
}

// checkDraft validates a policy text and says what it would change for the
// agents, models, and tools that exist now.
func checkDraft(rules *control.Snapshot, source string) draftReport {
	draft, err := policy.Compile(source)
	if err != nil {
		return draftReport{Errors: strings.Split(err.Error(), "\n")}
	}
	var out draftReport
	for _, err := range draft.Check(rules.PolicyTools()) {
		out.Errors = append(out.Errors, err.Error())
	}
	if out.Errors != nil {
		return out
	}
	for _, agent := range sorted(rules) {
		subject, spec := control.Subject(agent), &agent.Spec.V
		compare := func(kind, name string, decide func(*policy.Set) policy.Decision) {
			before, after := decide(rules.Policy), decide(draft)
			out.Compared++
			if before.Outcome != after.Outcome {
				out.Changes = append(out.Changes, change{spec.Name, kind, name, before.Outcome, after.Outcome, after.Reason})
			}
		}
		for _, d := range rules.Deployments {
			if spec.MayUseModel(d.ModelID) {
				compare("model", d.ModelID+" on "+d.Backend.Name, func(p *policy.Set) policy.Decision {
					return p.UseModel(subject, d.Policy(), policy.Session{}, false)
				})
			}
		}
		for name, t := range rules.Tools {
			if spec.MayUseTool(name) {
				compare("tool", name, func(p *policy.Set) policy.Decision {
					return p.CallTool(subject, t.Rules, policy.Session{}, map[string]any{}, false)
				})
			}
		}
	}
	slices.SortFunc(out.Changes, func(x, y change) int {
		return cmp.Or(cmp.Compare(x.Agent, y.Agent), cmp.Compare(x.Kind, y.Kind), cmp.Compare(x.Name, y.Name))
	})
	return out
}

// simulate answers "what would happen if this agent did that?".
func (a *API) simulate(r *request) (any, error) {
	in, err := read[struct {
		Source    string         `json:"source"` // empty for the policy in force
		AgentID   string         `json:"agent_id"`
		Model     string         `json:"model"`
		Tool      string         `json:"tool"`
		Arguments map[string]any `json:"arguments"`
		Untrusted bool           `json:"untrusted"`
		Sensitive bool           `json:"sensitive"`
		Approved  bool           `json:"approved"`
	}](r.Request)
	if err != nil {
		return nil, err
	}
	rules := a.Rules.Now()
	set := rules.Policy
	if in.Source != "" {
		if set, err = policy.Compile(in.Source); err != nil {
			return nil, err
		}
	}
	agent := rules.Agents[in.AgentID]
	if agent == nil {
		return nil, bad("Choose an agent.")
	}
	subject, state := control.Subject(agent), policy.Session{Untrusted: in.Untrusted, Sensitive: in.Sensitive}
	refuse := func(reason string) policy.Decision { return policy.Decision{Outcome: audit.Deny, Reason: reason} }
	if why := rules.Blocked(agent.ID); why != "" {
		return refuse(why), nil
	}
	if in.Tool != "" {
		t := rules.Tools[in.Tool]
		switch {
		case t == nil:
			return refuse("There is no approved tool with this name."), nil
		case !agent.Spec.V.MayUseTool(in.Tool):
			return refuse("The agent's registration does not include this tool."), nil
		case in.Arguments == nil:
			in.Arguments = map[string]any{}
		}
		return set.CallTool(subject, t.Rules, state, in.Arguments, in.Approved), nil
	}
	var last *policy.Decision
	for _, d := range rules.Deployments {
		if d.ModelID != in.Model {
			continue
		}
		if !agent.Spec.V.MayUseModel(in.Model) {
			return refuse("The agent's registration does not include this model."), nil
		}
		// One server that may be used is enough.
		v := set.UseModel(subject, d.Policy(), state, in.Approved)
		if last == nil || v.Outcome == audit.Allow {
			last = &v
		}
	}
	if last == nil {
		return refuse("No connected server offers this model."), nil
	}
	return last, nil
}

func (a *API) budgets(ctx context.Context) ([]budgetRow, error) {
	list, err := budget.List(ctx, a.DB)
	if err != nil {
		return nil, err
	}
	usage, err := budget.Current(ctx, a.DB, list)
	if err != nil {
		return nil, err
	}
	rows := make([]budgetRow, len(list))
	for i, b := range list {
		row := budgetRow{Budget: b, Name: b.ScopeID, Usage: usage[b.ID], ResetsAt: store.Time{Time: b.Resets(time.Now())}}
		if b.Scope == budget.Agent || b.Scope == budget.Session && b.ScopeID != "" {
			row.Name = a.nameOf(b.ScopeID)
		}
		rows[i] = row
	}
	return rows, nil
}
