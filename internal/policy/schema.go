package policy

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/cedar-policy/cedar-go"
	"github.com/cedar-policy/cedar-go/x/exp/ast"
	"github.com/cedar-policy/cedar-go/x/exp/schema"
	"github.com/cedar-policy/cedar-go/x/exp/schema/validate"
	"github.com/google/jsonschema-go/jsonschema"
)

// Effects of a tool, from its reviewed definition.
const (
	Read        = "read"
	Write       = "write"
	Destructive = "destructive"
)

// Tool holds the attributes that rules can test on a tool, and the typed form
// of its arguments.
type Tool struct {
	Name      string // "<server>__<tool>"
	Server    string
	Effect    string
	OpenWorld bool // talks to systems outside the organisation
	Sensitive bool // returns data that must not leave
	args      argType
}

// NewTool prepares a tool. Rules can test the arguments whose JSON type has a
// Cedar counterpart; the others are invisible to rules.
func NewTool(tool Tool, input *jsonschema.Schema) *Tool {
	t := &tool
	var ok bool
	if t.args, ok = mapType(input, input, 0); !ok || !strings.HasPrefix(t.args.cedar, "{") {
		t.args = recordType(nil, nil)
	}
	return t
}

func (t *Tool) entities(e cedar.EntityMap) cedar.EntityUID {
	id, server := uid("Tool", t.Name), uid("Server", t.Server)
	entity(e, server, nil)
	entity(e, id, cedar.RecordMap{"effect": cedar.String(t.Effect), "open_world": cedar.Boolean(t.OpenWorld), "sensitive": cedar.Boolean(t.Sensitive)}, server)
	return id
}

func (t *Tool) input(args map[string]any) (cedar.Value, error) {
	if args == nil {
		args = map[string]any{}
	}
	return t.args.convert(args)
}

const baseSchema = `namespace Gov {
  entity Team;
  entity Agent in [Team] = { environment: String, risk: String, data: Set<String> };
  entity Model = { license: String, lifecycle: String, publisher: String, backend: String, self_hosted: Bool };
  entity Server;
  entity Tool in [Server] = { effect: String, open_world: Bool, sensitive: Bool };
  type Session = { untrusted: Bool, sensitive: Bool };
  action use_model appliesTo { principal: [Agent], resource: [Model], context: { session: Session, approved: Bool } };
  action see_tool appliesTo { principal: [Agent], resource: [Tool], context: { approved: Bool } };
  action call_tool;
  // Stands for every tool, so that rules on the group are valid before any server is connected.
  action "any" in [call_tool] appliesTo { principal: [Agent], resource: [Tool], context: { session: Session, approved: Bool, input: {} } };
`

// Schema returns the Cedar schema for the given tools, with one action per
// tool. The dashboard shows it next to the policy editor.
func Schema(tools []*Tool) string {
	var b strings.Builder
	b.WriteString(baseSchema)
	for _, t := range tools {
		fmt.Fprintf(&b, "  action %s in [call_tool] appliesTo { principal: [Agent], resource: [Tool], context: { session: Session, approved: Bool, input: %s } };\n",
			strconv.Quote(t.Name), t.args.cedar)
	}
	b.WriteString("}\n")
	return b.String()
}

// Check validates every rule against the schema for the given tools. It finds
// misspelt attributes, unknown tools, and comparisons that can never hold.
func (s *Set) Check(tools []*Tool) []error {
	var sch schema.Schema
	if err := sch.UnmarshalCedar([]byte(Schema(tools))); err != nil {
		return []error{fmt.Errorf("schema: %w", err)}
	}
	resolved, err := sch.Resolve()
	if err != nil {
		return []error{fmt.Errorf("schema: %w", err)}
	}
	v := validate.New(resolved)
	var problems []error
	for id, rule := range s.rules.All() {
		if err := v.Policy(string(id), (*ast.Policy)(rule.AST())); err != nil {
			detail := strings.ReplaceAll(err.Error(), fmt.Sprintf("for policy `%s`, ", id), "")
			problems = append(problems, fmt.Errorf("rule %q: %s", s.names[id], detail))
		}
	}
	slices.SortFunc(problems, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return problems
}

// argType is the Cedar form of a JSON Schema type.
type argType struct {
	cedar   string
	convert func(any) (cedar.Value, error)
}

const maxDepth = 4

var fieldRE = regexp.MustCompile(`^[A-Za-z0-9_.$-]{1,64}$`)

// mapType finds the Cedar type for a JSON Schema. It reports false for types
// without a counterpart, such as unions.
func mapType(root, s *jsonschema.Schema, depth int) (argType, bool) {
	if s == nil || depth > maxDepth {
		return argType{}, false
	}
	if s.Ref != "" {
		name, ok := strings.CutPrefix(s.Ref, "#/$defs/")
		if !ok {
			name, ok = strings.CutPrefix(s.Ref, "#/definitions/")
		}
		def := root.Defs[name]
		if def == nil {
			def = root.Definitions[name]
		}
		if !ok || def == nil {
			return argType{}, false
		}
		return mapType(root, def, depth+1)
	}
	switch jsonType(s) {
	case "string":
		return argType{"String", convertTo(func(v string) (cedar.Value, error) { return cedar.String(v), nil })}, true
	case "boolean":
		return argType{"Bool", convertTo(func(v bool) (cedar.Value, error) { return cedar.Boolean(v), nil })}, true
	case "integer":
		return argType{"Long", convertTo(func(v float64) (cedar.Value, error) {
			if v != math.Trunc(v) || math.Abs(v) > 1<<53 {
				return nil, fmt.Errorf("%v is not an exact integer", v)
			}
			return cedar.Long(int64(v)), nil
		})}, true
	case "number":
		return argType{"decimal", convertTo(func(v float64) (cedar.Value, error) { return cedar.NewDecimalFromFloat(v) })}, true
	case "array":
		item, ok := mapType(root, s.Items, depth+1)
		if !ok || strings.HasPrefix(item.cedar, "{") || strings.HasPrefix(item.cedar, "Set") {
			return argType{}, false
		}
		return argType{"Set<" + item.cedar + ">", convertTo(func(v []any) (cedar.Value, error) {
			values := make([]cedar.Value, len(v))
			for i, x := range v {
				var err error
				if values[i], err = item.convert(x); err != nil {
					return nil, err
				}
			}
			return cedar.NewSet(values...), nil
		})}, true
	case "object":
		fields := make(map[string]argType)
		for name, prop := range s.Properties {
			if f, ok := mapType(root, prop, depth+1); ok && fieldRE.MatchString(name) {
				fields[name] = f
			}
		}
		return recordType(fields, s.Required), true
	}
	return argType{}, false
}

// jsonType returns the single type of a schema. Optional values are often
// written as a union with null, which counts as the other type.
func jsonType(s *jsonschema.Schema) string {
	if s.Type != "" {
		return s.Type
	}
	types := slices.DeleteFunc(slices.Clone(s.Types), func(t string) bool { return t == "null" })
	for _, alt := range slices.Concat(s.AnyOf, s.OneOf) {
		if t := alt.Type; t != "null" {
			if t == "object" || t == "array" {
				return "" // the details of the alternative would be lost
			}
			types = append(types, t)
		}
	}
	slices.Sort(types)
	if types = slices.Compact(types); len(types) == 1 {
		return types[0]
	}
	return ""
}

func convertTo[T any](fn func(T) (cedar.Value, error)) func(any) (cedar.Value, error) {
	return func(v any) (cedar.Value, error) {
		typed, ok := v.(T)
		if !ok {
			return nil, errors.New("a value has the wrong type")
		}
		return fn(typed)
	}
}

func recordType(fields map[string]argType, required []string) argType {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	parts := make([]string, len(names))
	for i, name := range names {
		optional := "?"
		if slices.Contains(required, name) {
			optional = ""
		}
		parts[i] = strconv.Quote(name) + optional + ": " + fields[name].cedar
	}
	return argType{"{ " + strings.Join(parts, ", ") + " }", convertTo(func(v map[string]any) (cedar.Value, error) {
		record := make(cedar.RecordMap, len(names))
		for _, name := range names {
			x, ok := v[name]
			if !ok || x == nil {
				continue
			}
			value, err := fields[name].convert(x)
			if err != nil {
				return nil, fmt.Errorf("argument %q: %w", name, err)
			}
			record[cedar.String(name)] = value
		}
		return cedar.NewRecord(record), nil
	})}
}
