// Package policy decides, with Cedar rules, whether an agent may use a model
// or call a tool. A decision has three outcomes: allow, deny, or ask a person.
package policy

import (
	"cmp"
	_ "embed" // for the default policy
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cedar-policy/cedar-go"

	"github.com/JosephkPaul/agent-governance/internal/audit"
)

// Default is the policy of a new installation.
//
//go:embed default.cedar
var Default string

// ErrInvalid marks a policy text that cannot be used.
var ErrInvalid = errors.New("invalid policy")

// Agent holds the attributes that rules can test on the principal.
type Agent struct {
	ID          string
	Team        string
	Environment string
	Risk        string
	Data        []string
}

// Model holds the attributes that rules can test on a model. The same model
// can be self-hosted on one backend and remote on another.
type Model struct {
	ID         string
	License    string // licence class
	Lifecycle  string
	Backend    string
	SelfHosted bool
}

// Session holds what the agent has been exposed to so far.
type Session struct {
	Untrusted bool // has read content that anybody could have written
	Sensitive bool // has read data that must not leave
}

// Decision is the result of an evaluation.
type Decision struct {
	Outcome string   `json:"outcome"` // audit.Allow, audit.Deny, or audit.NeedsApproval
	Rules   []string `json:"rules"`   // the rules that decided
	Reason  string   `json:"reason"`
}

// Set is a compiled policy.
type Set struct {
	Version int64
	Hash    string
	rules   *cedar.PolicySet
	names   map[cedar.PolicyID]string
	reasons map[cedar.PolicyID]string
}

// Compile parses a policy text. Every rule needs a unique @id annotation,
// because audit events and error messages refer to rules by that name.
func Compile(source string) (*Set, error) {
	rules, err := cedar.NewPolicySetFromBytes("policy", []byte(source))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	s := &Set{Hash: hash(source), rules: rules, names: make(map[cedar.PolicyID]string), reasons: make(map[cedar.PolicyID]string)}
	seen := make(map[string]bool)
	for id, rule := range rules.All() {
		notes := rule.Annotations()
		name := string(notes["id"])
		switch {
		case name == "":
			return nil, fmt.Errorf(`%w: the rule at line %d needs an @id("...") annotation`, ErrInvalid, rule.Position().Line)
		case seen[name]:
			return nil, fmt.Errorf("%w: two rules are called %q", ErrInvalid, name)
		}
		seen[name] = true
		s.names[id], s.reasons[id] = name, string(notes["reason"])
	}
	return s, nil
}

const (
	useModel = "use_model"
	seeTool  = "see_tool"
	callTool = "call_tool"
)

func uid(kind, id string) cedar.EntityUID {
	return cedar.NewEntityUID(cedar.EntityType("Gov::"+kind), cedar.String(id))
}

func entity(e cedar.EntityMap, id cedar.EntityUID, attrs cedar.RecordMap, parents ...cedar.EntityUID) {
	e[id] = cedar.Entity{UID: id, Parents: cedar.NewEntityUIDSet(parents...), Attributes: cedar.NewRecord(attrs)}
}

// UseModel decides whether an agent may send this session to a model.
func (s *Set) UseModel(a Agent, m Model, session Session, approved bool) Decision {
	entities := principal(a)
	action, resource := uid("Action", useModel), uid("Model", m.ID)
	publisher, _, _ := strings.Cut(m.ID, "/")
	entity(entities, action, nil)
	entity(entities, resource, cedar.RecordMap{
		"license": cedar.String(m.License), "lifecycle": cedar.String(m.Lifecycle), "publisher": cedar.String(publisher),
		"backend": cedar.String(m.Backend), "self_hosted": cedar.Boolean(m.SelfHosted),
	})
	return s.decide(entities, a, action, resource, contextOf(session, nil), approved)
}

// SeeTool decides whether a tool is listed for an agent.
func (s *Set) SeeTool(a Agent, t *Tool) Decision {
	entities := principal(a)
	action, resource := uid("Action", seeTool), t.entities(entities)
	entity(entities, action, nil)
	return s.decide(entities, a, action, resource, cedar.RecordMap{}, false)
}

// CallTool decides whether an agent may call a tool with these arguments.
func (s *Set) CallTool(a Agent, t *Tool, session Session, args map[string]any, approved bool) Decision {
	input, err := t.input(args)
	if err != nil {
		return Decision{Outcome: audit.Deny, Rules: []string{}, Reason: "The arguments cannot be checked: " + err.Error()}
	}
	entities := principal(a)
	action, resource := uid("Action", t.Name), t.entities(entities)
	// Without the group entity, rules on the group "call_tool" would silently
	// not apply.
	entity(entities, uid("Action", callTool), nil)
	entity(entities, action, nil, uid("Action", callTool))
	return s.decide(entities, a, action, resource, contextOf(session, cedar.RecordMap{"input": input}), approved)
}

func principal(a Agent) cedar.EntityMap {
	entities := make(cedar.EntityMap, 6)
	data := make([]cedar.Value, len(a.Data))
	for i, d := range a.Data {
		data[i] = cedar.String(d)
	}
	team := uid("Team", a.Team)
	entity(entities, team, nil)
	entity(entities, uid("Agent", a.ID), cedar.RecordMap{
		"environment": cedar.String(a.Environment), "risk": cedar.String(a.Risk), "data": cedar.NewSet(data...),
	}, team)
	return entities
}

func contextOf(s Session, more cedar.RecordMap) cedar.RecordMap {
	c := cedar.RecordMap{"session": cedar.NewRecord(cedar.RecordMap{
		"untrusted": cedar.Boolean(s.Untrusted), "sensitive": cedar.Boolean(s.Sensitive),
	})}
	for k, v := range more {
		c[k] = v
	}
	return c
}

// decide evaluates the rules. When they refuse, it evaluates them once more as
// if a person had approved: if that is enough, the outcome is NeedsApproval.
func (s *Set) decide(e cedar.EntityMap, a Agent, action, resource cedar.EntityUID, context cedar.RecordMap, approved bool) Decision {
	eval := func(approved bool) (cedar.Decision, cedar.Diagnostic) {
		context["approved"] = cedar.Boolean(approved)
		return cedar.Authorize(s.rules, e, cedar.Request{
			Principal: uid("Agent", a.ID), Action: action, Resource: resource, Context: cedar.NewRecord(context),
		})
	}
	allowed, diag := eval(approved)
	if len(diag.Errors) > 0 {
		// Cedar skips a rule that fails to evaluate. A skipped "forbid" would
		// let the call through, so any failure refuses it.
		rule := s.names[diag.Errors[0].PolicyID]
		return Decision{Outcome: audit.Deny, Rules: []string{rule}, Reason: fmt.Sprintf("The rule %q failed to evaluate: %s", rule, diag.Errors[0].Message)}
	}
	if allowed {
		rules, _ := s.explain(diag)
		return Decision{Outcome: audit.Allow, Rules: rules}
	}
	d := Decision{Outcome: audit.Deny}
	if !approved {
		if allowed, final := eval(true); len(final.Errors) == 0 {
			if allowed {
				d.Outcome = audit.NeedsApproval
			} else {
				diag = final // name the rules that no approval can lift
			}
		}
	}
	d.Rules, d.Reason = s.explain(diag)
	return d
}

// explain returns the rules that decided and the reason of the first one.
func (s *Set) explain(diag cedar.Diagnostic) (rules []string, reason string) {
	reasons := make(map[string]string)
	rules = make([]string, 0, len(diag.Reasons))
	for _, r := range diag.Reasons {
		name := s.names[r.PolicyID]
		rules, reasons[name] = append(rules, name), s.reasons[r.PolicyID]
	}
	if len(rules) == 0 {
		return rules, "No rule allows this."
	}
	slices.Sort(rules)
	return rules, cmp.Or(reasons[rules[0]], fmt.Sprintf("The rule %q decided this.", rules[0]))
}
