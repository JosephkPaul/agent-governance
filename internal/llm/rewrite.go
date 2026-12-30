package llm

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
)

// ParseRequest reads a chat completion request.
func ParseRequest(body []byte) (Request, error) {
	var r Request
	err := json.Unmarshal(body, &r, lenient)
	return r, err
}

// ParseEnvelope reads the outer part of a pass-through request.
func ParseEnvelope(body []byte) (Envelope, error) {
	var e Envelope
	err := json.Unmarshal(body, &e, lenient)
	return e, err
}

// Encode writes a request so that a model server receives everything that the
// client sent.
func Encode(v any) ([]byte, error) { return json.Marshal(v, lenient) }

// ToolResult is the output of a tool that an agent passes on to a model.
type ToolResult struct {
	CallID, Tool, Arguments, Text string
}

// Results returns the tool results that arrived since the model's last answer.
func Results(messages []Message) []ToolResult {
	start := len(messages)
	for start > 0 && messages[start-1].Role != Assistant {
		start--
	}
	calls := make(map[string]FunctionCall)
	if start > 0 {
		for _, c := range messages[start-1].ToolCalls {
			calls[c.ID] = c.Function
		}
	}
	var out []ToolResult
	for i := range messages[start:] {
		if m := &messages[start+i]; m.Role == ToolRole {
			call := calls[m.ToolCallID]
			if call.Name == "" {
				call.Name = m.Name
			}
			out = append(out, ToolResult{m.ToolCallID, call.Name, call.Arguments, m.Content.Text()})
		}
	}
	return out
}

// Results returns the tool results that arrived since the model's last answer.
// It understands the content formats of all pass-through APIs.
func (e *Envelope) Results() []ToolResult {
	type block struct {
		Type      string         `json:"type"`
		ID        string         `json:"id"`
		CallID    string         `json:"call_id"`
		ToolUseID string         `json:"tool_use_id"`
		Name      string         `json:"name"`
		Arguments string         `json:"arguments"`
		Input     jsontext.Value `json:"input"`
		Content   jsontext.Value `json:"content"`
		Output    jsontext.Value `json:"output"`
		Role      string         `json:"role"`
	}
	var body struct {
		Messages []block        `json:"messages"`
		Input    jsontext.Value `json:"input"`
	}
	if json.Unmarshal(e.Extra, &body, lenient) != nil {
		return nil
	}
	items := body.Messages
	if body.Input.Kind() == '[' && json.Unmarshal(body.Input, &items, lenient) != nil {
		return nil
	}
	calls := make(map[string]ToolResult)
	var out []ToolResult
	for _, item := range items {
		blocks := []block{item}
		if item.Content.Kind() == '[' && item.Role != "" {
			blocks = nil
			if json.Unmarshal(item.Content, &blocks, lenient) != nil {
				continue
			}
		}
		if item.Role == Assistant || item.Type == "function_call" || item.Type == "reasoning" {
			out = nil
		}
		for _, b := range blocks {
			switch b.Type {
			case "tool_use":
				calls[b.ID] = ToolResult{CallID: b.ID, Tool: b.Name, Arguments: string(b.Input)}
			case "function_call":
				calls[b.CallID] = ToolResult{CallID: b.CallID, Tool: b.Name, Arguments: b.Arguments}
			case "tool_result":
				r := calls[b.ToolUseID]
				r.Text = looseText(b.Content)
				out = append(out, r)
			case "function_call_output":
				r := calls[b.CallID]
				r.Text = looseText(b.Output)
				out = append(out, r)
			}
		}
	}
	return out
}

// TextStream changes a text that arrives in pieces. It may hold back the end of
// a piece until it knows what follows.
type TextStream interface {
	Next(piece string) string
	Rest() string
}

// Rewriter passes every text of an answer through a stream of its own and
// leaves everything else as it was.
type Rewriter struct {
	// Open starts a stream for plain text, or for text that is JSON.
	Open    func(json bool) TextStream
	streams map[string]TextStream
}

// wire is an answer or a stream chunk in a form that can be written again
// without losing fields.
type wire struct {
	Choices []wireChoice   `json:"choices"`
	Extra   jsontext.Value `json:",embed"`
}

type wireChoice struct {
	Index        int            `json:"index"`
	Message      *Message       `json:"message,omitzero"`
	Delta        *Message       `json:"delta,omitzero"`
	FinishReason jsontext.Value `json:"finish_reason,omitzero"`
	Extra        jsontext.Value `json:",embed"`
}

func (rw *Rewriter) stream(json bool, format string, args ...any) TextStream {
	if rw.streams == nil {
		rw.streams = make(map[string]TextStream)
	}
	name := fmt.Sprintf(format, args...)
	s := rw.streams[name]
	if s == nil {
		s = rw.Open(json)
		rw.streams[name] = s
	}
	return s
}

// Body rewrites a complete answer.
func (rw *Rewriter) Body(body []byte) ([]byte, error) { return rw.rewrite(body, true) }

// Chunk rewrites one chunk of a stream.
func (rw *Rewriter) Chunk(data []byte) ([]byte, error) { return rw.rewrite(data, false) }

func (rw *Rewriter) rewrite(data []byte, complete bool) ([]byte, error) {
	var w wire
	if err := json.Unmarshal(data, &w, lenient); err != nil {
		return nil, err
	}
	for i := range w.Choices {
		c := &w.Choices[i]
		m := c.Delta
		if complete {
			m = c.Message
		}
		if m == nil {
			m = new(Message)
		}
		last := complete || (len(c.FinishReason) > 0 && c.FinishReason.Kind() != 'n')
		apply := func(s TextStream, text string) string {
			text = s.Next(text)
			if last {
				text += s.Rest()
			}
			return text
		}
		content := rw.stream(false, "%d text", c.Index)
		if m.Content.Text() != "" {
			m.Content.MapText(func(t string) string { return apply(content, t) })
		} else if last {
			if rest := content.Rest(); rest != "" {
				m.Content = TextContent(rest)
			}
		}
		for name, field := range map[string]**string{"reasoning": &m.Reasoning, "reasoning_content": &m.ReasoningContent} {
			s := rw.stream(false, "%d %s", c.Index, name)
			switch {
			case *field != nil:
				text := apply(s, **field)
				*field = &text
			case last:
				if rest := s.Rest(); rest != "" {
					*field = &rest
				}
			}
		}
		seen := make(map[int]bool)
		for j := range m.ToolCalls {
			call, n := &m.ToolCalls[j], j
			if call.Index != nil {
				n = *call.Index
			}
			seen[n] = true
			call.Function.Arguments = apply(rw.stream(true, "%d call %d", c.Index, n), call.Function.Arguments)
		}
		for n := 0; last && !complete && n < 1024; n++ {
			s := rw.streams[fmt.Sprintf("%d call %d", c.Index, n)]
			if s == nil {
				break
			}
			if rest := s.Rest(); !seen[n] && rest != "" {
				m.ToolCalls = append(m.ToolCalls, ToolCall{Index: &n, Function: FunctionCall{Arguments: rest}})
			}
		}
		if complete {
			c.Message = m
		} else if c.Delta != nil || !m.empty() {
			c.Delta = m
		}
	}
	return json.Marshal(w, lenient)
}

func (m *Message) empty() bool {
	return m.Content.IsZero() && m.Reasoning == nil && m.ReasoningContent == nil && len(m.ToolCalls) == 0
}
