package llm

import (
	"strings"
	"testing"
)

// holdLast is a stream that turns text to upper case and always holds back the
// last letter.
type holdLast struct{ held string }

func (h *holdLast) Next(piece string) string {
	text := h.held + piece
	if text == "" {
		return ""
	}
	h.held = text[len(text)-1:]
	return strings.ToUpper(text[:len(text)-1])
}

func (h *holdLast) Rest() string {
	rest := strings.ToUpper(h.held)
	h.held = ""
	return rest
}

func TestRewriter(t *testing.T) {
	open := func(bool) TextStream { return new(holdLast) }
	rw := Rewriter{Open: open}
	var a Assembler
	for _, chunk := range []string{
		`{"id":"x","choices":[{"index":0,"delta":{"role":"assistant","content":"hel"},"logprobs":null,"finish_reason":null}]}`,
		`{"id":"x","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
		`{"id":"x","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"f","arguments":"ab"}}]},"finish_reason":null}]}`,
		`{"id":"x","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"cd"}}]},"finish_reason":null}]}`,
		`{"id":"x","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"id":"x","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2}}`,
	} {
		out, err := rw.Chunk([]byte(chunk))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(out), `"id":"x"`) || strings.Contains(chunk, "logprobs") && !strings.Contains(string(out), `"logprobs":null`) {
			t.Errorf("fields were lost: %s", out)
		}
		if _, err := a.Add(out); err != nil {
			t.Fatal(err)
		}
	}
	got := a.Answer()
	if got.Message.Content.Text() != "HELLO" || got.Message.ToolCalls[0].Function.Arguments != "ABCD" || got.Finish != "tool_calls" || got.Tokens.In != 5 {
		t.Errorf("got %+v", got)
	}

	body, err := (&Rewriter{Open: open}).Body([]byte(`{"id":"x","system_fingerprint":"s","choices":[{"index":0,"message":{"role":"assistant","content":"hi","reasoning":"why","tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"x"}}]},"finish_reason":"stop"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"content":"HI"`, `"reasoning":"WHY"`, `"arguments":"X"`, `"system_fingerprint":"s"`, `"finish_reason":"stop"`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("%s is missing in %s", want, body)
		}
	}
}

func TestResults(t *testing.T) {
	chat, err := ParseRequest([]byte(`{"model":"m","messages":[
		{"role":"user","content":"a"},
		{"role":"assistant","tool_calls":[{"id":"1","type":"function","function":{"name":"old","arguments":"{}"}}]},{"role":"tool","tool_call_id":"1","content":"o"},
		{"role":"assistant","tool_calls":[{"id":"2","type":"function","function":{"name":"fetch","arguments":"{\"u\":1}"}}]},{"role":"tool","tool_call_id":"2","content":"page"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := ToolResult{"2", "fetch", `{"u":1}`, "page"}
	if got := Results(chat.Messages); len(got) != 1 || got[0] != want {
		t.Errorf("chat: got %+v", got)
	}
	for name, body := range map[string]string{
		"messages": `{"model":"m","messages":[{"role":"user","content":"a"},
			{"role":"assistant","content":[{"type":"tool_use","id":"1","name":"old","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"o"}]},
			{"role":"assistant","content":[{"type":"text","text":"x"},{"type":"tool_use","id":"2","name":"fetch","input":{"u":1}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"2","content":[{"type":"text","text":"page"}]}]}]}`,
		"responses": `{"model":"m","input":[{"role":"user","content":"a"},{"type":"function_call","call_id":"1","name":"old","arguments":"{}"},{"type":"function_call_output","call_id":"1","output":"o"},
			{"type":"reasoning","summary":[]},{"type":"function_call","call_id":"2","name":"fetch","arguments":"{\"u\":1}"},{"type":"function_call_output","call_id":"2","output":"page"}]}`,
	} {
		e, err := ParseEnvelope([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if got := e.Results(); len(got) != 1 || got[0] != want {
			t.Errorf("%s: got %+v", name, got)
		}
	}
}
