package policy

import (
	"os"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

func parseSchema(t testing.TB, s string) *jsonschema.Schema {
	t.Helper()
	var out jsonschema.Schema
	if err := out.UnmarshalJSON([]byte(s)); err != nil {
		t.Fatal(err)
	}
	return &out
}

func compile(t testing.TB, source string) *Set {
	t.Helper()
	s, err := Compile(source)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDefaultPolicy(t *testing.T) {
	set := compile(t, Default)
	low := Agent{ID: "a", Team: "x", Environment: "production", Risk: "low", Data: []string{"internal"}}
	secret := Agent{ID: "b", Risk: "low", Data: []string{"confidential"}}
	high := Agent{ID: "c", Risk: "high"}
	open := Model{ID: "lab/open", License: "open_source"}
	local := Model{ID: "lab/open", License: "open_source", SelfHosted: true}
	limited := Model{ID: "lab/limited", License: "restricted", SelfHosted: true}
	schema := parseSchema(t, `{"type":"object","properties":{"path":{"type":"string"}}}`)
	read := NewTool(Tool{Name: "files__read", Server: "files", Effect: Read}, schema)
	write := NewTool(Tool{Name: "files__write", Server: "files", Effect: Write}, schema)
	remove := NewTool(Tool{Name: "files__delete", Server: "files", Effect: Destructive}, schema)
	fetch := NewTool(Tool{Name: "web__fetch", Server: "web", Effect: Read, OpenWorld: true}, schema)
	if problems := set.Check([]*Tool{read, write, remove, fetch}); len(problems) > 0 {
		t.Fatalf("the default policy must validate: %v", problems)
	}
	tainted := Session{Untrusted: true, Sensitive: true}
	args := map[string]any{"path": "/x"}
	for name, tc := range map[string]struct {
		got  Decision
		want string
		rule string
	}{
		"open model":                 {set.UseModel(low, open, Session{}, false), audit.Allow, "registered-permissions"},
		"restricted model":           {set.UseModel(low, limited, Session{}, false), audit.Deny, "open-licences-only"},
		"confidential, remote model": {set.UseModel(secret, open, Session{}, false), audit.Deny, "sensitive-data-stays-on-own-hardware"},
		"confidential, local model":  {set.UseModel(secret, local, Session{}, false), audit.Allow, ""},
		"read tool":                  {set.CallTool(low, read, tainted, args, false), audit.Allow, ""},
		"write tool":                 {set.CallTool(low, write, Session{Untrusted: true}, args, false), audit.Allow, ""},
		"destructive tool":           {set.CallTool(low, remove, Session{}, args, false), audit.NeedsApproval, "destructive-tools-need-approval"},
		"destructive tool, approved": {set.CallTool(low, remove, Session{}, args, true), audit.Allow, ""},
		"high risk write":            {set.CallTool(high, write, Session{}, args, false), audit.NeedsApproval, "high-risk-agents-need-approval-to-write"},
		"tainted write":              {set.CallTool(low, write, tainted, args, false), audit.NeedsApproval, "rule-of-two"},
		"tainted fetch":              {set.CallTool(low, fetch, tainted, args, false), audit.NeedsApproval, "rule-of-two"},
		"see tool":                   {set.SeeTool(low, remove), audit.Allow, ""},
	} {
		if tc.got.Outcome != tc.want || (tc.rule != "" && !strings.Contains(strings.Join(tc.got.Rules, " "), tc.rule)) {
			t.Errorf("%s: got %+v, want %s by %q", name, tc.got, tc.want, tc.rule)
		}
	}
}

const refund = `{"type":"object","required":["amount","currency"],"properties":{
	"amount":{"type":"number"},"currency":{"type":"string","enum":["EUR","USD"]},"count":{"type":"integer"},
	"tags":{"type":"array","items":{"type":"string"}},"note":{"anyOf":[{"type":"string"},{"type":"null"}]},
	"customer":{"$ref":"#/$defs/customer"},"odd":{"oneOf":[{"type":"string"},{"type":"integer"}]}},
	"$defs":{"customer":{"type":"object","properties":{"vip":{"type":"boolean"}}}}}`

func TestRulesOnArguments(t *testing.T) {
	tool := NewTool(Tool{Name: "pay__refund", Server: "pay", Effect: Write}, parseSchema(t, refund))
	set := compile(t, `
		@id("small") permit (principal, action == Gov::Action::"pay__refund", resource)
			when { context.input.amount.lessThanOrEqual(decimal("100.0")) && context.input.currency == "EUR" };
		@id("vip") permit (principal, action == Gov::Action::"pay__refund", resource)
			when { context.approved && context.input has customer && context.input.customer has vip && context.input.customer.vip };
		@id("no-tests") forbid (principal, action == Gov::Action::"pay__refund", resource)
			when { context.input has tags && context.input.tags.contains("test") };`)
	if problems := set.Check([]*Tool{tool}); len(problems) > 0 {
		t.Fatal(problems)
	}
	for name, tc := range map[string]struct {
		args map[string]any
		want string
	}{
		"small":        {map[string]any{"amount": 99.5, "currency": "EUR", "note": nil, "odd": 7.0}, audit.Allow},
		"large":        {map[string]any{"amount": 500.0, "currency": "EUR"}, audit.Deny},
		"large vip":    {map[string]any{"amount": 500.0, "currency": "EUR", "customer": map[string]any{"vip": true}}, audit.NeedsApproval},
		"forbidden":    {map[string]any{"amount": 1.0, "currency": "EUR", "tags": []any{"test"}}, audit.Deny},
		"wrong type":   {map[string]any{"amount": "1", "currency": "EUR"}, audit.Deny},
		"missing":      {map[string]any{"currency": "EUR"}, audit.Deny},
		"huge integer": {map[string]any{"amount": 1.0, "currency": "EUR", "count": 1e300}, audit.Deny},
	} {
		if got := set.CallTool(Agent{ID: "a"}, tool, Session{}, tc.args, false); got.Outcome != tc.want {
			t.Errorf("%s: got %+v, want %s", name, got, tc.want)
		}
	}
}

// The example in the documentation must work with the default policy.
func TestDocumentedRule(t *testing.T) {
	page, err := os.ReadFile("../../docs/security.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(page), "```cedar")
	example, _, found := strings.Cut(rest, "```")
	if !found {
		t.Fatal("the page has no example")
	}
	set := compile(t, Default+example)
	tool := NewTool(Tool{Name: "shop__refund", Server: "shop", Effect: Write}, parseSchema(t, `{"type":"object","required":["amount"],"properties":{"amount":{"type":"number"}}}`))
	if problems := set.Check([]*Tool{tool}); len(problems) > 0 {
		t.Fatal(problems)
	}
	call := func(amount float64, approved bool) Decision {
		return set.CallTool(Agent{ID: "a", Risk: "low"}, tool, Session{}, map[string]any{"amount": amount}, approved)
	}
	if d := call(500, false); d.Outcome != audit.Allow {
		t.Errorf("a small refund: got %+v", d)
	}
	if d := call(500.5, false); d.Outcome != audit.NeedsApproval || d.Reason != "Refunds above 500 need a person." {
		t.Errorf("a large refund: got %+v", d)
	}
	if d := call(500.5, true); d.Outcome != audit.Allow {
		t.Errorf("a large refund that was approved: got %+v", d)
	}
}

func TestCompileAndCheckRejectMistakes(t *testing.T) {
	for source, want := range map[string]string{
		`permit (principal, action, resource);`:                                                                       "@id",
		`@id("a") permit (principal, action, resource); @id("a") permit (principal, action, resource);`:               "two rules",
		`@id("a") permit (principal, action, resource`:                                                                "invalid policy",
		`@id("a") permit (principal, action == Gov::Action::"use_model", resource) when { resource.licence == "x" };`: "licence",
		`@id("a") permit (principal, action == Gov::Action::"no_such_tool", resource);`:                               "no_such_tool",
	} {
		set, err := Compile(source)
		if err == nil {
			for _, p := range set.Check(nil) {
				err = p
			}
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want an error about %q", source, err, want)
		}
	}
}

func TestVersions(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		ctx := t.Context()
		if err := EnsureDefault(ctx, db); err != nil {
			t.Fatal(err)
		}
		if _, err := Activate(ctx, db, "user:a", `@id("x") permit (principal, action, resource) when { context.nope };`, "", nil); err == nil {
			t.Fatal("an invalid policy must not be activated")
		}
		v, err := Activate(ctx, db, "user:a", `@id("all") permit (principal, action, resource);`, "open", nil)
		if err != nil || v.Version != 2 {
			t.Fatalf("got %+v, %v", v, err)
		}
		set, err := Active(ctx, db)
		if err != nil || set.Version != 2 || set.Hash != v.Hash {
			t.Fatalf("got %+v, %v", set, err)
		}
		if all, err := Versions(ctx, db); err != nil || len(all) != 2 || all[1].Active {
			t.Fatalf("got %+v, %v", all, err)
		}
	})
}

func BenchmarkCallTool(b *testing.B) {
	set, tool := compile(b, Default), NewTool(Tool{Name: "pay__refund", Server: "pay", Effect: Write}, parseSchema(b, refund))
	args := map[string]any{"amount": 5.0, "currency": "EUR"}
	for b.Loop() {
		set.CallTool(Agent{ID: "a", Risk: "low"}, tool, Session{}, args, false)
	}
}
