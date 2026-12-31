// Package registry is the inventory of agents: who answers for each one, what
// it may use, whether it is approved, and whether it is allowed to run.
package registry

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Approval states. Approval answers "may this agent exist?".
const (
	Pending  = "pending"
	Approved = "approved"
	Rejected = "rejected"
)

// Containment states. Containment answers "may it run now?" and is separate
// from approval, so lifting an incident never approves anything by accident.
const (
	Active      = "active"
	Quarantined = "quarantined" // models yes, tools no
	Suspended   = "suspended"   // nothing works
	Retired     = "retired"     // final: keys are revoked and it cannot return
)

// Risk tiers, data classes, and environments that a spec may name.
var (
	RiskTiers    = []string{"low", "medium", "high"}
	DataClasses  = []string{"public", "internal", "confidential", "restricted"}
	Environments = []string{"development", "staging", "production"}
)

// Spec describes an agent and its permissions.
type Spec struct {
	Name        string   `json:"name"`
	Purpose     string   `json:"purpose"`
	Sponsor     string   `json:"sponsor"` // the person who answers for the agent
	Owner       string   `json:"owner"`   // the technical contact
	Team        string   `json:"team"`
	Environment string   `json:"environment"`
	RiskTier    string   `json:"risk_tier"`
	DataClasses []string `json:"data_classes"`
	Models      []string `json:"models"` // patterns such as "qwen/*"; empty means every approved model
	Tools       []string `json:"tools"`  // patterns such as "github__get_*"; empty means none
	DefaultTask string   `json:"default_task"`
	Framework   string   `json:"framework"`
	Repository  string   `json:"repository"`
}

// Agent is a registered agent.
type Agent struct {
	ID                string            `db:"id" json:"id"`
	Slug              string            `db:"slug" json:"slug"`
	Origin            string            `db:"origin" json:"origin"`
	Approval          string            `db:"approval" json:"approval"`
	Containment       string            `db:"containment" json:"containment"`
	ContainmentReason string            `db:"containment_reason" json:"containment_reason"`
	Spec              store.JSON[Spec]  `db:"spec" json:"spec"`
	Proposed          store.JSON[*Spec] `db:"proposed" json:"proposed"`
	RequestedBy       string            `db:"requested_by" json:"requested_by"`
	Revision          int64             `db:"revision" json:"revision"`
	ApprovedBy        string            `db:"approved_by" json:"approved_by"`
	ApprovedAt        store.Time        `db:"approved_at" json:"approved_at,omitzero"`
	ReviewDue         store.Time        `db:"review_due" json:"review_due,omitzero"`
	TokensValidFrom   store.Time        `db:"tokens_valid_from" json:"-"`
	LastSeenAt        store.Time        `db:"last_seen_at" json:"last_seen_at,omitzero"`
	CreatedBy         string            `db:"created_by" json:"created_by"`
	CreatedAt         store.Time        `db:"created_at" json:"created_at"`
	UpdatedAt         store.Time        `db:"updated_at" json:"updated_at"`
}

// Blocked returns why the agent may not call anything, or "".
func (a *Agent) Blocked() string {
	switch {
	case a.Containment == Suspended, a.Containment == Retired:
		return strings.TrimSuffix("the agent is "+a.Containment+": "+a.ContainmentReason, ": ")
	case a.Approval != Approved:
		return "the agent is not approved yet"
	}
	return ""
}

// MayUseModel reports whether the spec grants a model.
func (s *Spec) MayUseModel(id string) bool { return len(s.Models) == 0 || matchAny(s.Models, id) }

// MayUseTool reports whether the spec grants a tool.
func (s *Spec) MayUseTool(name string) bool { return matchAny(s.Tools, name) }

func matchAny(patterns []string, name string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		if p == "*" {
			return true
		}
		ok, err := path.Match(p, name)
		return err == nil && ok
	})
}

// Revision is an approved version of a spec.
type Revision struct {
	AgentID    string           `db:"agent_id" json:"-"`
	Revision   int64            `db:"revision" json:"revision"`
	Spec       store.JSON[Spec] `db:"spec" json:"spec"`
	Note       string           `db:"note" json:"note"`
	ApprovedBy string           `db:"approved_by" json:"approved_by"`
	ApprovedAt store.Time       `db:"approved_at" json:"approved_at"`
}

// Errors that callers turn into client errors.
var (
	ErrInvalid      = errors.New("invalid agent")
	ErrState        = errors.New("not possible in the current state")
	ErrSecondPerson = errors.New("a change must be approved by someone other than the person who made it")
)

// Rules are the organisation's settings for the registry.
type Rules struct {
	KeyLifetime    time.Duration
	ReviewInterval time.Duration
	SecondPerson   bool // the approver must differ from the requester
}

// Registry changes the inventory. Every change writes its audit event in the
// same transaction.
type Registry struct {
	db    *store.DB
	keys  *secrets.Keyring
	rules Rules
}

// New returns a registry.
func New(db *store.DB, keys *secrets.Keyring, rules Rules) *Registry {
	return &Registry{db: db, keys: keys, rules: rules}
}

// Get returns one agent by ID or slug.
func (r *Registry) Get(ctx context.Context, ref string) (Agent, error) { return get(ctx, r.db, ref) }

func get(ctx context.Context, q store.Queryer, ref string) (Agent, error) {
	return store.Get[Agent](ctx, q, `SELECT `+store.Columns[Agent]()+` FROM agents WHERE id = ? OR slug = ?`, ref, ref)
}

// List returns every agent, newest first.
func (r *Registry) List(ctx context.Context) ([]Agent, error) {
	return store.Select[Agent](ctx, r.db, `SELECT `+store.Columns[Agent]()+` FROM agents ORDER BY created_at DESC, id DESC`)
}

// ValidKeys returns the keys of all agents that are neither revoked nor
// expired.
func (r *Registry) ValidKeys(ctx context.Context) ([]Key, error) {
	return store.Select[Key](ctx, r.db, `SELECT `+store.Columns[Key]()+` FROM agent_keys WHERE revoked_at = 0 AND expires_at > ?`, store.Now())
}

// Touch records when agents and keys were last used.
func (r *Registry) Touch(ctx context.Context, agents, keys map[string]time.Time) error {
	if len(agents)+len(keys) == 0 {
		return nil
	}
	return r.db.Tx(ctx, func(tx *store.Tx) error {
		for id, at := range agents {
			if _, err := tx.Exec(ctx, `UPDATE agents SET last_seen_at = ? WHERE id = ?`, store.At(at), id); err != nil {
				return err
			}
		}
		for id, at := range keys {
			if _, err := tx.Exec(ctx, `UPDATE agent_keys SET last_used_at = ? WHERE id = ?`, store.At(at), id); err != nil {
				return err
			}
		}
		return nil
	})
}

// Revisions returns the approval history of an agent, newest first.
func (r *Registry) Revisions(ctx context.Context, id string) ([]Revision, error) {
	return store.Select[Revision](ctx, r.db, `SELECT * FROM agent_revisions WHERE agent_id = ? ORDER BY revision DESC`, id)
}

// Create registers an agent. It cannot do anything until it is approved.
func (r *Registry) Create(ctx context.Context, actor, origin string, spec Spec) (Agent, error) {
	if err := spec.normalise(); err != nil {
		return Agent{}, err
	}
	now := store.Now()
	a := Agent{
		ID: ids.New("agt"), Slug: slugify(spec.Name), Origin: origin, Approval: Pending, Containment: Active,
		Spec: store.JSON[Spec]{V: spec}, RequestedBy: actor, CreatedBy: actor, CreatedAt: now, UpdatedAt: now,
	}
	err := r.db.Tx(ctx, func(tx *store.Tx) error {
		var taken int
		if err := store.Scalar(ctx, tx, &taken, `SELECT COUNT(*) FROM agents WHERE slug = ?`, a.Slug); err != nil {
			return err
		}
		if taken > 0 {
			return fmt.Errorf("%w: the name %q is already in use", ErrInvalid, spec.Name)
		}
		if err := store.Insert(ctx, tx, "agents", a); err != nil {
			return err
		}
		return r.changed(ctx, tx, "agent.register", actor, a, map[string]any{"spec": spec, "origin": origin})
	})
	return a, err
}

// Update changes a spec. Changes to what an approved agent may do wait for
// approval, and the approved permissions stay in force until then; other
// changes apply at once. Whoever changes a registration that still waits for
// approval becomes the one who requests it.
func (r *Registry) Update(ctx context.Context, actor, id string, spec Spec) (Agent, error) {
	if err := spec.normalise(); err != nil {
		return Agent{}, err
	}
	return r.modify(ctx, id, func(tx *store.Tx, a *Agent) error {
		if a.Containment == Retired {
			return fmt.Errorf("%w: the agent is retired", ErrState)
		}
		old, kind := a.Spec.V, "agent.update"
		switch {
		case a.Approval != Approved:
			a.Spec.V, a.Approval, a.RequestedBy = spec, Pending, actor
		case samePermissions(old, spec):
			a.Spec.V, a.Proposed.V = spec, nil
		default:
			kind = "agent.propose"
			a.Proposed.V, a.RequestedBy = &spec, actor
		}
		return r.changed(ctx, tx, kind, actor, *a, map[string]any{"changes": diff(old, spec)})
	})
}

// samePermissions reports whether two specs grant the same rights and name the
// same accountable person.
func samePermissions(a, b Spec) bool {
	return slices.Equal(a.Models, b.Models) && slices.Equal(a.Tools, b.Tools) && slices.Equal(a.DataClasses, b.DataClasses) &&
		a.RiskTier == b.RiskTier && a.Environment == b.Environment && a.Sponsor == b.Sponsor && a.Purpose == b.Purpose
}

// Approve puts the pending spec into force.
func (r *Registry) Approve(ctx context.Context, actor, id, note string) (Agent, error) {
	return r.modify(ctx, id, func(tx *store.Tx, a *Agent) error {
		if a.Containment == Retired || (a.Approval == Approved && a.Proposed.V == nil) {
			return fmt.Errorf("%w: nothing waits for approval", ErrState)
		}
		if r.rules.SecondPerson && a.RequestedBy == actor {
			return ErrSecondPerson
		}
		if a.Proposed.V != nil {
			a.Spec.V, a.Proposed.V = *a.Proposed.V, nil
		}
		if a.Spec.V.Sponsor == "" {
			return fmt.Errorf("%w: name a sponsor before approval", ErrInvalid)
		}
		now := store.Now()
		a.Approval, a.Revision, a.ApprovedBy, a.ApprovedAt = Approved, a.Revision+1, actor, now
		a.ReviewDue = store.At(now.Add(r.rules.ReviewInterval))
		rev := Revision{a.ID, a.Revision, a.Spec, note, actor, now}
		if err := store.Insert(ctx, tx, "agent_revisions", rev); err != nil {
			return err
		}
		return r.changed(ctx, tx, "agent.approve", actor, *a, map[string]any{"revision": a.Revision, "note": note, "spec": a.Spec.V})
	})
}

// Reject refuses a new agent, or drops a proposed change and keeps the spec
// that is in force.
func (r *Registry) Reject(ctx context.Context, actor, id, note string) (Agent, error) {
	return r.modify(ctx, id, func(tx *store.Tx, a *Agent) error {
		switch {
		case a.Proposed.V != nil:
			a.Proposed.V = nil
		case a.Approval == Pending:
			a.Approval = Rejected
		default:
			return fmt.Errorf("%w: nothing waits for approval", ErrState)
		}
		return r.changed(ctx, tx, "agent.reject", actor, *a, map[string]any{"note": note})
	})
}

// Confirm records a periodic review that found nothing to change.
func (r *Registry) Confirm(ctx context.Context, actor, id, note string) (Agent, error) {
	return r.modify(ctx, id, func(tx *store.Tx, a *Agent) error {
		if a.Approval != Approved {
			return fmt.Errorf("%w: the agent is not approved", ErrState)
		}
		a.ReviewDue = store.At(time.Now().Add(r.rules.ReviewInterval))
		return r.changed(ctx, tx, "agent.review", actor, *a, map[string]any{"note": note})
	})
}

// Contain moves an agent between active, quarantined, suspended, and retired.
// Suspending and retiring end every access token at once; retiring also
// revokes all keys and cannot be undone.
func (r *Registry) Contain(ctx context.Context, actor, id, state, reason string) (Agent, error) {
	if !slices.Contains([]string{Active, Quarantined, Suspended, Retired}, state) {
		return Agent{}, fmt.Errorf("%w: unknown containment state %q", ErrInvalid, state)
	}
	return r.modify(ctx, id, func(tx *store.Tx, a *Agent) error {
		if a.Containment == Retired {
			return fmt.Errorf("%w: the agent is retired", ErrState)
		}
		before := a.Containment
		a.Containment, a.ContainmentReason = state, reason
		if state == Suspended || state == Retired {
			a.TokensValidFrom = store.Now()
		}
		if state == Retired {
			if _, err := tx.Exec(ctx, `UPDATE agent_keys SET revoked_at = ? WHERE agent_id = ? AND revoked_at = 0`, store.Now(), a.ID); err != nil {
				return err
			}
		}
		return r.changed(ctx, tx, "agent.contain", actor, *a, map[string]any{"from": before, "to": state, "reason": reason})
	})
}

func (r *Registry) modify(ctx context.Context, id string, fn func(*store.Tx, *Agent) error) (Agent, error) {
	var a Agent
	err := r.db.Tx(ctx, func(tx *store.Tx) error {
		var err error
		if a, err = get(ctx, tx, id); err != nil {
			return err
		}
		// The update time guards against a concurrent change.
		seen := a.UpdatedAt
		a.UpdatedAt = store.Now()
		if !a.UpdatedAt.After(seen.Time) {
			a.UpdatedAt = store.At(seen.Add(time.Millisecond))
		}
		if err := fn(tx, &a); err != nil {
			return err
		}
		n, err := tx.Exec(ctx, `UPDATE agents SET approval = ?, containment = ?, containment_reason = ?, spec = ?, proposed = ?, requested_by = ?,
			revision = ?, approved_by = ?, approved_at = ?, review_due = ?, tokens_valid_from = ?, updated_at = ? WHERE id = ? AND updated_at = ?`,
			a.Approval, a.Containment, a.ContainmentReason, a.Spec, a.Proposed, a.RequestedBy,
			a.Revision, a.ApprovedBy, a.ApprovedAt, a.ReviewDue, a.TokensValidFrom, a.UpdatedAt, a.ID, seen)
		if err == nil && n == 0 {
			return fmt.Errorf("%w: the agent was changed by someone else, try again", ErrState)
		}
		return err
	})
	return a, err
}

// changed records the audit event for a change and tells the gateway.
func (r *Registry) changed(ctx context.Context, tx *store.Tx, kind, actor string, a Agent, detail map[string]any) error {
	if err := store.Bump(ctx, tx); err != nil {
		return err
	}
	return audit.Write(ctx, tx, audit.Event{Kind: kind, Actor: actor, AgentID: a.ID, Resource: "agent:" + a.Slug, Detail: detail})
}

var slugRE = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(name string) string {
	return strings.Trim(slugRE.ReplaceAllString(strings.ToLower(name), "-"), "-")
}

// normalise trims and validates a spec in place.
func (s *Spec) normalise() error {
	for _, f := range []*string{&s.Name, &s.Purpose, &s.Sponsor, &s.Owner, &s.Team, &s.DefaultTask, &s.Framework, &s.Repository} {
		*f = strings.TrimSpace(*f)
	}
	setDefault(&s.Environment, "production")
	setDefault(&s.RiskTier, "medium")
	s.Models, s.Tools = cleanList(s.Models), cleanList(s.Tools)
	s.DataClasses = cleanList(s.DataClasses)
	if len(s.DataClasses) == 0 {
		s.DataClasses = []string{"internal"}
	}
	switch {
	case slugify(s.Name) == "" || len(s.Name) > 80:
		return fmt.Errorf("%w: give the agent a name of at most 80 characters", ErrInvalid)
	case len(s.Purpose) < 10:
		return fmt.Errorf("%w: describe the purpose in at least 10 characters", ErrInvalid)
	case !slices.Contains(RiskTiers, s.RiskTier):
		return fmt.Errorf("%w: risk_tier must be one of %s", ErrInvalid, strings.Join(RiskTiers, ", "))
	case !slices.Contains(Environments, s.Environment):
		return fmt.Errorf("%w: environment must be one of %s", ErrInvalid, strings.Join(Environments, ", "))
	}
	for _, c := range s.DataClasses {
		if !slices.Contains(DataClasses, c) {
			return fmt.Errorf("%w: data classes must be from %s", ErrInvalid, strings.Join(DataClasses, ", "))
		}
	}
	for _, p := range slices.Concat(s.Models, s.Tools) {
		if _, err := path.Match(p, "x"); err != nil {
			return fmt.Errorf("%w: %q is not a valid pattern", ErrInvalid, p)
		}
	}
	return nil
}

func setDefault(s *string, value string) {
	if *s = strings.TrimSpace(*s); *s == "" {
		*s = value
	}
}

// cleanList trims, sorts, and removes duplicates and empty entries.
func cleanList(in []string) []string {
	out := []string{}
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// diff lists the changed fields as {field: [old, new]}.
func diff(a, b Spec) map[string]any {
	d := make(map[string]any)
	add := func(name string, x, y any, same bool) {
		if !same {
			d[name] = []any{x, y}
		}
	}
	add("name", a.Name, b.Name, a.Name == b.Name)
	add("purpose", a.Purpose, b.Purpose, a.Purpose == b.Purpose)
	add("sponsor", a.Sponsor, b.Sponsor, a.Sponsor == b.Sponsor)
	add("owner", a.Owner, b.Owner, a.Owner == b.Owner)
	add("team", a.Team, b.Team, a.Team == b.Team)
	add("environment", a.Environment, b.Environment, a.Environment == b.Environment)
	add("risk_tier", a.RiskTier, b.RiskTier, a.RiskTier == b.RiskTier)
	add("data_classes", a.DataClasses, b.DataClasses, slices.Equal(a.DataClasses, b.DataClasses))
	add("models", a.Models, b.Models, slices.Equal(a.Models, b.Models))
	add("tools", a.Tools, b.Tools, slices.Equal(a.Tools, b.Tools))
	add("default_task", a.DefaultTask, b.DefaultTask, a.DefaultTask == b.DefaultTask)
	add("framework", a.Framework, b.Framework, a.Framework == b.Framework)
	add("repository", a.Repository, b.Repository, a.Repository == b.Repository)
	return d
}
