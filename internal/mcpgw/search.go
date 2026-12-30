package mcpgw

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"net/http"

	"github.com/JosephkPaul/agent-governance/internal/match"
)

// Tools of the search endpoint.
const (
	findTools = "find_tools"
	runTool   = "call_tool"
	maxFound  = 20
)

func (c *call) listedForSearch() []listedTool {
	return []listedTool{{
		Name: findTools, Description: "Finds tools by what they do. Returns their names, descriptions, and argument schemas. Search before you say that something cannot be done.",
		InputSchema: jsontext.Value(`{"type":"object","properties":{"query":{"type":"string","description":"What the tool should do, in a few words"},` +
			`"limit":{"type":"integer","minimum":1,"maximum":20,"description":"How many tools to return, 5 by default"}},"required":["query"]}`),
		Annotations: annotations{ReadOnly: true, Idempotent: true},
	}, {
		Name: runTool, Description: "Calls a tool that " + findTools + " returned.",
		InputSchema: jsontext.Value(`{"type":"object","properties":{"name":{"type":"string","description":"Exact name of the tool"},` +
			`"arguments":{"type":"object","description":"Arguments that fit the schema of the tool"}},"required":["name"]}`),
		Annotations: annotations{Destructive: true, OpenWorld: true},
	}}
}

func (c *call) callThroughSearch(ctx context.Context) (*result, *rpcError) {
	switch c.req.Name {
	case findTools:
		var in struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(c.req.Arguments, &in); err != nil {
			return problem("The arguments do not fit: %v", err), nil
		}
		return c.find(in.Query, in.Limit)
	case runTool:
		var in struct {
			Name      string         `json:"name"`
			Arguments jsontext.Value `json:"arguments"`
		}
		if err := json.Unmarshal(c.req.Arguments, &in); err != nil {
			return problem("The arguments do not fit: %v", err), nil
		}
		if c.rules.Tools[in.Name] == nil {
			return problem("There is no tool %q. Look for the right name with %s.", in.Name, findTools), nil
		}
		return c.use(ctx, in.Name, in.Arguments)
	}
	return nil, fail(http.StatusBadRequest, codeParams, "There is no tool %q.", c.req.Name)
}

func (c *call) find(query string, limit int) (*result, *rpcError) {
	if limit <= 0 {
		limit = 5
	}
	tools := c.visible()
	texts := make([][]string, len(tools))
	for i, t := range tools {
		// The name says most about a tool, so it counts twice.
		name := match.Terms(t.Public)
		texts[i] = append(append(name, name...), match.Terms(t.Definition.V.Title+" "+t.Definition.V.Description)...)
	}
	found := []listedTool{}
	for _, hit := range match.NewIndex(texts).Search(match.Terms(query), min(limit, maxFound)) {
		found = append(found, present(tools[hit.Doc]))
	}
	if len(found) == 0 {
		return problem("None of the %d tools fits %q. Try other words.", len(tools), query), nil
	}
	structured := map[string]any{"tools": found}
	text, err := json.Marshal(structured, json.Deterministic(true))
	if err != nil {
		return nil, c.broken("cannot list tools", err)
	}
	return &result{Content: []any{textContent{"text", string(text)}}, Structured: structured}, nil
}
