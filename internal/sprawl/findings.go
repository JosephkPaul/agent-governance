package sprawl

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/budget"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tools"
)

// Severities of a finding.
const (
	High   = "high"
	Medium = "medium"
	Low    = "low"
)

// States of a finding. Open is shared with discoveries.
const (
	Closed    = "closed"    // the problem is gone
	Dismissed = "dismissed" // a person decided to accept it
)

// Finding is a problem that somebody should look at. It closes by itself when
// the problem is gone.
type Finding struct {
	ID        string                     `db:"id" json:"id"`
	Kind      string                     `db:"kind" json:"kind"`
	Subject   string                     `db:"subject" json:"subject"`
	AgentID   string                     `db:"agent_id" json:"agent_id"`
	Severity  string                     `db:"severity" json:"severity"`
	Title     string                     `db:"title" json:"title"`
	Detail    store.JSON[map[string]any] `db:"detail" json:"detail"`
	Status    string                     `db:"status" json:"status"`
	Note      string                     `db:"note" json:"note"`
	ClosedBy  string                     `db:"closed_by" json:"closed_by"`
	FirstSeen store.Time                 `db:"first_seen" json:"first_seen"`
	LastSeen  store.Time                 `db:"last_seen" json:"last_seen"`
}

// Inputs is what the checks look at.
type Inputs struct {
	Rules     *control.Snapshot
	People    []identity.User
	Servers   []tools.Server
	Tools     []tools.Tool
	Lifecycle config.Lifecycle
	Now       time.Time
}

type checker struct {
	Inputs
	ctx    context.Context
	q      store.Queryer
	agents []*registry.Agent // that can run, by ID
	found  []Finding
}

// Check looks for everything that is wrong at the moment.
func Check(ctx context.Context, q store.Queryer, in Inputs) ([]Finding, error) {
	c := &checker{Inputs: in, ctx: ctx, q: q}
	for _, a := range in.Rules.Agents {
		if a.Approval == registry.Approved && a.Containment != registry.Retired {
			c.agents = append(c.agents, a)
		}
	}
	slices.SortFunc(c.agents, func(a, b *registry.Agent) int { return cmp.Compare(a.ID, b.ID) })
	c.ownership()
	c.lifecycle()
	c.duplicates()
	for _, check := range []func() error{c.unregistered, c.permissions, c.refusals, c.prompts, c.budgets} {
		if err := check(); err != nil {
			return nil, err
		}
	}
	c.reviews()
	c.models()
	return c.found, nil
}

func (c *checker) add(kind, subject, agentID, severity string, detail map[string]any, title string, args ...any) {
	c.found = append(c.found, Finding{
		Kind: kind, Subject: subject, AgentID: agentID, Severity: severity, Title: fmt.Sprintf(title, args...), Detail: store.JSON[map[string]any]{V: detail},
	})
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// ownership finds agents whose responsible people have left.
func (c *checker) ownership() {
	gone := make(map[string]bool)
	for _, p := range c.People {
		gone[strings.ToLower(p.Email)] = p.Disabled
	}
	for _, a := range c.agents {
		var missing []string
		for _, person := range []string{a.Spec.V.Sponsor, a.Spec.V.Owner} {
			if gone[strings.ToLower(person)] && !slices.Contains(missing, person) {
				missing = append(missing, person)
			}
		}
		if len(missing) > 0 {
			c.add("ownerless", a.ID, a.ID, High, map[string]any{"people": missing}, "%s has nobody who answers for it: the account of %s is closed", a.Spec.V.Name, strings.Join(missing, " and "))
		}
	}
}

// lastUse returns when an agent was last seen, or approved if never.
func lastUse(a *registry.Agent) time.Time {
	if a.LastSeenAt.IsZero() {
		return a.ApprovedAt.Time
	}
	return a.LastSeenAt.Time
}

func daysSince(now, t time.Time) int { return int(now.Sub(t).Hours() / 24) }

func (c *checker) lifecycle() {
	for _, a := range c.agents {
		if days := daysSince(c.Now, lastUse(a)); c.Lifecycle.IdleDays > 0 && days >= c.Lifecycle.IdleDays && a.Containment == registry.Active {
			detail, title := map[string]any{"days": days, "never_used": a.LastSeenAt.IsZero()}, "%s has not been used for %d days"
			if a.LastSeenAt.IsZero() {
				title = "%s was approved %[2]d days ago and has never been used"
			}
			c.add("idle", a.ID, a.ID, Medium, detail, title, a.Spec.V.Name, days)
		}
		if !a.ReviewDue.IsZero() && c.Now.After(a.ReviewDue.Time) {
			severity := Medium
			if a.Spec.V.RiskTier == "high" {
				severity = High
			}
			c.add("overdue_review", a.ID, a.ID, severity, map[string]any{"due": a.ReviewDue}, "The review of %s was due %s", a.Spec.V.Name, a.ReviewDue.Format(time.DateOnly))
		}
	}
	soon := c.Now.Add(14 * 24 * time.Hour)
	for _, k := range c.Rules.Keys {
		a := c.Rules.Agents[k.AgentID]
		if a != nil && k.ExpiresAt.Before(soon) && c.Now.Sub(k.LastUsedAt.Time) < 14*24*time.Hour {
			c.add("key_expiring", k.ID, a.ID, Medium, map[string]any{"key": k.ID, "label": k.Label, "expires": k.ExpiresAt},
				"A key that %s uses expires on %s", a.Spec.V.Name, k.ExpiresAt.Format(time.DateOnly))
		}
	}
}

func (c *checker) duplicates() {
	for _, p := range overlaps(c.agents) {
		c.add("overlap", p.a.ID+"+"+p.b.ID, p.a.ID, Medium, map[string]any{"agents": []string{p.a.ID, p.b.ID}, "score": p.score},
			"%s and %s seem to do the same (%.0f%% alike)", p.a.Spec.V.Name, p.b.Spec.V.Name, 100*p.score)
	}
}

func (c *checker) unregistered() error {
	open, err := Discoveries(c.ctx, c.q, Open)
	if err != nil {
		return err
	}
	for _, d := range open {
		severity, where := Medium, "in "+d.Location
		if d.Source == Telemetry {
			severity, where = High, "running"
		}
		c.add("unregistered", d.ID, "", severity, map[string]any{"source": d.Source, "location": d.Location, "framework": d.Framework, "sightings": d.Sightings},
			"The agent %s is not registered and was seen %s", d.Name, where)
	}
	return nil
}

// observed is the time over which behaviour is judged.
const observed = 30 * 24 * time.Hour

// permissions finds tools that an agent may use but never does. Every unused
// permission is one that an attacker could use instead.
func (c *checker) permissions() error {
	type use struct {
		AgentID string `db:"agent_id"`
		Tool    string `db:"tool"`
	}
	rows, err := store.Select[use](c.ctx, c.q, `SELECT DISTINCT agent_id, tool FROM spans WHERE kind = 'tool' AND started_at > ?`, store.At(c.Now.Add(-observed)))
	if err != nil {
		return err
	}
	used := make(map[use]bool)
	for _, r := range rows {
		used[r] = true
	}
	for _, a := range c.agents {
		var granted, unused []string
		effect := policy.Read
		subject := control.Subject(a)
		for name, t := range c.Rules.Tools {
			if !a.Spec.V.MayUseTool(name) || c.Rules.Policy.SeeTool(subject, t.Rules).Outcome == audit.Deny {
				continue
			}
			granted = append(granted, name)
			if !used[use{a.ID, name}] {
				if unused = append(unused, name); t.Effect != policy.Read {
					effect = t.Effect
				}
			}
		}
		if len(granted) > manyTools {
			c.add("many_tools", a.ID, a.ID, Low, map[string]any{"tools": len(granted)},
				"%s receives the descriptions of %d tools with every request. The endpoint /mcp/search would replace them with two", a.Spec.V.Name, len(granted))
		}
		// New agents have not had the time to use everything, and quarantined
		// ones cannot use anything.
		if len(unused) == 0 || a.Containment != registry.Active || c.Now.Sub(a.ApprovedAt.Time) < observed || c.Now.Sub(a.LastSeenAt.Time) > observed {
			continue
		}
		slices.Sort(unused)
		severity := Low
		if effect != policy.Read {
			severity = Medium
		}
		c.add("unused_permissions", a.ID, a.ID, severity, map[string]any{"unused": unused, "granted": len(granted)},
			"%s has not used %d of its %s in 30 days", a.Spec.V.Name, len(unused), plural(len(granted), "tool", "tools"))
	}
	return nil
}

// manyTools is the number of tools from which their descriptions cost more
// than looking for the right one.
const manyTools = 64

// refusals finds agents that the gateway stops often, and ones that run in
// circles.
func (c *checker) refusals() error {
	week := c.Now.Add(-7 * 24 * time.Hour)
	type total struct {
		AgentID string `db:"agent_id"`
		Calls   int64  `db:"calls"`
		Denied  int64  `db:"denied"`
	}
	totals, err := store.Select[total](c.ctx, c.q, `SELECT agent_id, SUM(calls + tool_calls) AS calls, SUM(denied) AS denied FROM usage_daily WHERE day >= ? GROUP BY agent_id ORDER BY agent_id`,
		week.UTC().Format(time.DateOnly))
	if err != nil {
		return err
	}
	for _, t := range totals {
		if a := c.Rules.Agents[t.AgentID]; a != nil && t.Denied >= 10 && t.Denied*5 >= t.Calls {
			c.add("often_refused", a.ID, a.ID, Medium, map[string]any{"refused": t.Denied, "calls": t.Calls},
				"The gateway refused %s %d times in 7 days. It lacks a permission that it needs, or it tries what it should not", a.Spec.V.Name, t.Denied)
		}
	}
	type loop struct {
		AgentID string `db:"agent_id"`
		Times   int64  `db:"times"`
	}
	loops, err := store.Select[loop](c.ctx, c.q, `SELECT agent_id, COUNT(*) AS times FROM audit_events
		WHERE kind = 'model.refuse' AND at > ? AND record LIKE '%"code":"loop_detected"%' GROUP BY agent_id ORDER BY agent_id`, store.At(week))
	if err != nil {
		return err
	}
	for _, l := range loops {
		if a := c.Rules.Agents[l.AgentID]; a != nil {
			c.add("loop", a.ID, a.ID, Medium, map[string]any{"times": l.Times}, "%s repeated the same step without progress and was stopped (%s in 7 days)", a.Spec.V.Name, plural(int(l.Times), "time", "times"))
		}
	}
	return nil
}

// prompts finds agents whose prompts change at the beginning with every
// request, for example because they contain the time. Models then cannot reuse
// what they have already read, which multiplies the cost.
func (c *checker) prompts() error {
	type row struct {
		AgentID      string                    `db:"agent_id"`
		DeploymentID string                    `db:"deployment_id"`
		State        store.JSON[session.State] `db:"state"`
		Steps        int64                     `db:"steps"`
		In           int64                     `db:"tokens_in"`
		Cached       int64                     `db:"tokens_cached"`
	}
	rows, err := store.Select[row](c.ctx, c.q, `SELECT agent_id, deployment_id, state, steps, tokens_in, tokens_cached FROM sessions
		WHERE last_at > ? AND steps >= 4 ORDER BY last_at DESC LIMIT 5000`, store.At(c.Now.Add(-7*24*time.Hour)))
	if err != nil {
		return err
	}
	type sum struct {
		steps, changes int64
		wasted         float64
	}
	sums := make(map[string]*sum)
	for _, r := range rows {
		s := sums[r.AgentID]
		if s == nil {
			s = new(sum)
			sums[r.AgentID] = s
		}
		s.steps, s.changes = s.steps+r.Steps-1, s.changes+int64(r.State.V.HeadChanges)
		if d := c.Rules.Deployments[r.DeploymentID]; d != nil {
			s.wasted += float64(r.In-r.Cached) * max(d.Price.V.In-d.Price.V.Cached, 0) / 1e6
		}
	}
	for _, a := range c.agents {
		if s := sums[a.ID]; s != nil && s.steps >= 20 && s.changes*2 > s.steps {
			c.add("unstable_prompt", a.ID, a.ID, Low, map[string]any{"requests": s.steps, "changed": s.changes, "wasted_usd": s.wasted},
				"The beginning of %s's prompt changes with most requests, so nothing is read from the prompt cache. A fixed one would save up to $%.2f a week", a.Spec.V.Name, s.wasted)
		}
	}
	return nil
}

func (c *checker) budgets() error {
	usage, err := budget.Current(c.ctx, c.q, c.Rules.Budgets)
	if err != nil {
		return err
	}
	for i := range c.Rules.Budgets {
		b := &c.Rules.Budgets[i]
		u, share := usage[b.ID], 0.0
		if b.LimitUSD > 0 {
			share = u.UsedUSD / b.LimitUSD
		}
		if b.LimitTokens > 0 {
			share = max(share, float64(u.UsedTokens)/float64(b.LimitTokens))
		}
		if share < 0.9 {
			continue
		}
		whose, agentID, severity := "the organisation", "", Medium
		switch b.Scope {
		case budget.Team:
			whose = "the team " + b.ScopeID
		case budget.Agent:
			whose = b.ScopeID
			if a := c.Rules.Agents[b.ScopeID]; a != nil {
				whose, agentID = a.Spec.V.Name, a.ID
			}
		}
		if share >= 0.999 {
			severity = High
		}
		c.add("over_budget", b.ID, agentID, severity, map[string]any{"share": share, "period": b.Period}, "The budget of %s is %.0f%% used", whose, 100*share)
	}
	return nil
}

// reviews finds tools that wait for a person.
func (c *checker) reviews() {
	names, waiting := make(map[string]string), make(map[string][]string)
	for _, s := range c.Servers {
		if names[s.ID] = s.Name; s.Enabled && !s.Healthy && !s.CheckedAt.IsZero() {
			c.add("server_unreachable", s.ID, "", Medium, map[string]any{"error": s.StatusDetail}, "The tool server %s does not answer", s.Name)
		}
	}
	for _, t := range c.Tools {
		switch {
		case !t.Present:
		case t.Status == tools.Changed:
			c.add("tool_changed", t.ID, "", High, map[string]any{"tool": tools.PublicName(names[t.ServerID], t.Name), "warnings": t.Warnings.V},
				"The tool %s changed after its review and is switched off until somebody has seen the difference", tools.PublicName(names[t.ServerID], t.Name))
		case t.Status == tools.New:
			waiting[t.ServerID] = append(waiting[t.ServerID], t.Name)
		}
	}
	for id, list := range waiting {
		slices.Sort(list)
		c.add("tool_review", id, "", Low, map[string]any{"tools": list}, "%s for a review on the server %s", plural(len(list), "tool waits", "tools wait"), names[id])
	}
}

// models finds models that wait for a decision and ones that have a successor.
func (c *checker) models() {
	var inUse []string
	waiting := make(map[string]bool)
	for _, d := range c.Rules.Deployments {
		switch d.Model.Lifecycle {
		case catalog.Approved, catalog.Trial, catalog.Deprecated:
			if !slices.Contains(inUse, d.ModelID) {
				inUse = append(inUse, d.ModelID)
			}
			if class := d.Model.Card.V.Class(); !slices.Contains(c.allowed(), class) {
				c.add("restricted_licence", d.ModelID, "", Medium, map[string]any{"model": d.ModelID, "license": d.Model.Card.V.License, "class": class},
					"%s is approved, but the policy refuses its licence, so nobody can use it", d.Model.Card.V.Name)
			}
		case catalog.Available:
			waiting[d.ModelID] = true
		}
	}
	if len(waiting) > 0 {
		var list []string
		for id := range waiting {
			list = append(list, id)
		}
		slices.Sort(list)
		c.add("model_review", "models", "", Low, map[string]any{"models": list}, "%s for a decision on your servers", plural(len(list), "model waits", "models wait"))
	}
	cards := make([]catalog.Card, 0, len(c.Rules.Models))
	for _, m := range c.Rules.Models {
		if m.Lifecycle != catalog.Blocked {
			cards = append(cards, m.Card.V)
		}
	}
	slices.SortFunc(cards, func(a, b catalog.Card) int { return cmp.Compare(a.ID, b.ID) })
	slices.Sort(inUse)
	for _, u := range catalog.Upgrades(cards, c.Rules.Priors, inUse, c.allowed()) {
		from, to := c.Rules.Models[u.From], c.Rules.Models[u.To]
		title := "%s has a successor: %s"
		if u.Gain > 0.005 {
			title += fmt.Sprintf(", with an expected success rate that is %.0f points higher", 100*u.Gain)
		}
		c.add("model_update", u.From, "", Low, map[string]any{"from": u.From, "to": u.To, "gain": u.Gain}, title, from.Card.V.Name, to.Card.V.Name)
	}
}

// allowed returns the licence classes that the policy accepts for an ordinary
// agent.
func (c *checker) allowed() []catalog.Class {
	var out []catalog.Class
	for _, class := range catalog.Classes {
		m := policy.Model{ID: "any/model", License: string(class), Lifecycle: catalog.Approved, SelfHosted: true}
		if c.Rules.Policy.UseModel(policy.Agent{ID: "any", Environment: "production", Risk: "low"}, m, policy.Session{}, false).Outcome == audit.Allow {
			out = append(out, class)
		}
	}
	return out
}

// Update makes the stored findings match what a check has found. A finding
// that a person dismissed stays dismissed for as long as the problem exists.
func Update(ctx context.Context, db *store.DB, found []Finding) error {
	return db.Change(ctx, func(tx *store.Tx) error {
		stored, err := store.Select[Finding](ctx, tx, `SELECT `+store.Columns[Finding]()+` FROM findings`)
		if err != nil {
			return err
		}
		type key struct{ kind, subject string }
		known := make(map[key]Finding)
		for _, f := range stored {
			known[key{f.Kind, f.Subject}] = f
		}
		now := store.Now()
		var events []audit.Event
		note := func(kind string, f *Finding) {
			events = append(events, audit.Event{Kind: kind, Actor: "system", AgentID: f.AgentID, Resource: "finding:" + f.ID, Detail: map[string]any{"kind": f.Kind, "severity": f.Severity, "title": f.Title}})
		}
		for _, f := range found {
			k := key{f.Kind, f.Subject}
			f.ID, f.Status, f.FirstSeen, f.LastSeen = ids.New("fnd"), Open, now, now
			if old, ok := known[k]; ok {
				f.ID = old.ID
				if old.Status != Closed {
					f.Status, f.Note, f.ClosedBy, f.FirstSeen = old.Status, old.Note, old.ClosedBy, old.FirstSeen
				}
				if old.Status == Closed {
					note("finding.open", &f)
				}
				delete(known, k)
			} else {
				note("finding.open", &f)
			}
			if err := store.Upsert(ctx, tx, "findings", "id", f); err != nil {
				return err
			}
		}
		for _, f := range known {
			if f.Status == Closed {
				continue
			}
			f.Status, f.ClosedBy, f.LastSeen = Closed, "system", now
			if err := store.Upsert(ctx, tx, "findings", "id", f); err != nil {
				return err
			}
			note("finding.close", &f)
		}
		return audit.Write(ctx, tx, events...)
	})
}

// Findings returns the findings with a status, the most severe first.
func Findings(ctx context.Context, q store.Queryer, status string) ([]Finding, error) {
	return store.Select[Finding](ctx, q, `SELECT `+store.Columns[Finding]()+` FROM findings WHERE status = ?
		ORDER BY CASE severity WHEN 'high' THEN 0 WHEN 'medium' THEN 1 ELSE 2 END, first_seen DESC, id LIMIT 1000`, status)
}

// ErrStatus is returned for a finding that cannot get the wanted status.
var ErrStatus = errors.New("only an open finding can be dismissed, and only a dismissed one reopened")

// Dismiss accepts a problem, or takes that back.
func Dismiss(ctx context.Context, db *store.DB, actor, id, reason string, dismiss bool) error {
	from, to, by := Open, Dismissed, actor
	if !dismiss {
		from, to, by, reason = Dismissed, Open, "", ""
	}
	return db.Change(ctx, func(tx *store.Tx) error {
		n, err := tx.Exec(ctx, `UPDATE findings SET status = ?, note = ?, closed_by = ? WHERE id = ? AND status = ?`, to, reason, by, id, from)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrStatus
		}
		return audit.Write(ctx, tx, audit.Event{Kind: "finding." + to, Actor: actor, Resource: "finding:" + id, Detail: map[string]any{"note": reason}})
	})
}

// SuspendIdle stops agents that nobody has used for a long time. Waking one up
// again takes a person, which is the moment to ask whether it is still needed.
func SuspendIdle(ctx context.Context, r *registry.Registry, in Inputs) (int, error) {
	n := 0
	if in.Lifecycle.SuspendDays <= 0 {
		return 0, nil
	}
	for _, a := range in.Rules.Agents {
		// An agent that somebody has just woken up gets another chance.
		last := lastUse(a)
		if a.UpdatedAt.After(last) {
			last = a.UpdatedAt.Time
		}
		days := daysSince(in.Now, last)
		if a.Approval != registry.Approved || a.Containment != registry.Active || days < in.Lifecycle.SuspendDays {
			continue
		}
		if _, err := r.Contain(ctx, "system:lifecycle", a.ID, registry.Suspended, fmt.Sprintf("Not used for %d days", days)); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// Coverage says how much of the known agent population is under control. Every
// number is a count of the same list of agents, so the parts add up.
type Coverage struct {
	Known        int     `json:"known"` // registered and discovered
	Governed     int     `json:"governed"`
	Unregistered int     `json:"unregistered"`
	Pending      int     `json:"pending"`
	NeedsWork    int     `json:"needs_work"` // registered, but idle, ownerless, or overdue
	Share        float64 `json:"share"`
}

// Cover computes the coverage from the open findings.
func Cover(agents map[string]*registry.Agent, open []Finding) Coverage {
	troubled := make(map[string]bool)
	var c Coverage
	for _, f := range open {
		switch f.Kind {
		case "unregistered":
			c.Unregistered++
		case "ownerless", "idle", "overdue_review":
			troubled[f.AgentID] = true
		}
	}
	for id, a := range agents {
		switch {
		case a.Containment == registry.Retired || a.Approval == registry.Rejected:
			continue
		case a.Approval == registry.Pending:
			c.Pending++
		case troubled[id]:
			c.NeedsWork++
		default:
			c.Governed++
		}
	}
	c.Known = c.Governed + c.Unregistered + c.Pending + c.NeedsWork
	if c.Known > 0 {
		c.Share = float64(c.Governed) / float64(c.Known)
	}
	return c
}
