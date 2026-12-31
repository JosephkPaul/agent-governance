package llm

import (
	json "encoding/json/v2"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestRequestKeepsUnknownFields(t *testing.T) {
	in := `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"data:x"}}]},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"1","type":"function","function":{"name":"f","arguments":"{}"}}],"reasoning_content":""},` +
		`{"role":"tool","content":"ok","tool_call_id":"1","cache":true}],"top_k":5,"guided_json":{"a":[1,2]}}`
	var r Request
	if err := json.Unmarshal([]byte(in), &r); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(&r)
	if err != nil || string(out) != in {
		t.Fatalf("round trip changed the request:\n got %s\nwant %s\n%v", out, in, err)
	}
	if got := r.Messages[0].Content.Media(); len(got) != 1 || got[0] != "image_url" {
		t.Errorf("got media %v", got)
	}
	r.Messages[0].Content.DropMedia()
	if got := r.Messages[0].Content.Text(); !strings.HasPrefix(got, "hi\n[image url omitted") {
		t.Errorf("got %q", got)
	}
	if err := json.Unmarshal([]byte(`{"model":"m","messages":[{"role":"user","content":5}]}`), &r); err == nil {
		t.Error("numeric content must be refused")
	}
}

// Agents cut texts in the middle of an emoji, and other servers accept that.
func TestHalfCharacters(t *testing.T) {
	for _, content := range []string{`"cut \ud83d"`, `[{"type":"text","type":"text","text":"cut \ud83d"}]`} {
		r, err := ParseRequest([]byte(`{"model":"m","messages":[{"role":"user","content":` + content + `}]}`))
		if err != nil || r.Messages[0].Content.Text() != "cut \uFFFD" {
			t.Errorf("%s: got %+v, %v", content, r.Messages, err)
			continue
		}
		if out, err := Encode(r); err != nil || !strings.Contains(string(out), "cut \uFFFD") {
			t.Errorf("%s: got %s, %v", content, out, err)
		}
	}
}

const stream = `: keep-alive

data: {"id":"1","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"reasoning":"hm","reasoning_content":"hm"}}]}

data: {"choices":[{"index":0,"delta":{"content":"Hel"}}]}

data: {"choices":[{"index":0,"delta":{"content":"lo"}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"get","arguments":""}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":"}},{"index":1,"id":"c2","function":{"name":"put","arguments":"{}"}}]}}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":16}}}

data: [DONE]
`

func TestStreamAssembly(t *testing.T) {
	var a Assembler
	var raw strings.Builder
	r, usageOnly, done := NewEventReader(strings.NewReader(stream)), 0, false
	for {
		e, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		raw.Write(e.Raw)
		if e.Done() {
			done = true
			continue
		}
		only, err := a.Add(e.Data)
		if err != nil {
			t.Fatal(err)
		}
		if only {
			usageOnly++
		}
	}
	got := a.Answer()
	if got.Message.Content.Text() != "Hello" || *got.Message.ReasoningContent != "hm" || got.Finish != "tool_calls" {
		t.Errorf("got %+v", got)
	}
	if c := got.Message.ToolCalls; len(c) != 2 || c[0].Function.Arguments != `{"a":1}` || c[1].ID != "c2" || c[1].Function.Name != "put" {
		t.Errorf("got tool calls %+v", c)
	}
	if got.Tokens != (Tokens{20, 16, 9}) || usageOnly != 1 || !done {
		t.Errorf("got tokens %+v, %d usage chunks, done=%v", got.Tokens, usageOnly, done)
	}
	if want := strings.TrimPrefix(stream, ": keep-alive\n\n") + "\n\n"; raw.String() != want {
		t.Errorf("events must keep their exact text:\n got %q\nwant %q", raw.String(), want)
	}
}

func TestEventReaderHandlesLongLines(t *testing.T) {
	long := strings.Repeat("x", 200_000)
	e, err := NewEventReader(strings.NewReader("event: big\ndata: " + long + "\r\n\r\n")).Next()
	if err != nil || e.Name != "big" || string(e.Data) != long {
		t.Fatalf("got %d bytes, name %q, %v", len(e.Data), e.Name, err)
	}
}

func TestEnvelopeKeepsBytesAndFindsOpening(t *testing.T) {
	in := `{"model":"auto","max_tokens":100,"system":[{"type":"text","text":"Be brief","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"Fix the bug"}]}],"thinking":{"budget":1.50}}`
	var e Envelope
	if err := json.Unmarshal([]byte(in), &e); err != nil {
		t.Fatal(err)
	}
	if out, err := json.Marshal(&e); err != nil || string(out) != in {
		t.Errorf("got %s, %v", out, err)
	}
	if s, u := e.Opening(); s != "Be brief" || u != "Fix the bug" {
		t.Errorf("got %q, %q", s, u)
	}
	var r Envelope
	if err := json.Unmarshal([]byte(`{"model":"m","instructions":"Sys","input":"Question"}`), &r); err != nil {
		t.Fatal(err)
	}
	if s, u := r.Opening(); s != "Sys" || u != "Question" {
		t.Errorf("got %q, %q", s, u)
	}
}

func TestMeter(t *testing.T) {
	m := NewMeter(MessagesAPI)
	m.Event(Event{Data: []byte(`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":90,"output_tokens":1}}}`)})
	m.Event(Event{Data: []byte(`{"type":"message_delta","usage":{"output_tokens":25}}`)})
	if got := m.Tokens(); got != (Tokens{100, 90, 25}) || !m.Metered {
		t.Errorf("messages: got %+v", got)
	}
	m = NewMeter(ResponsesAPI)
	m.Event(Event{Data: []byte(`{"type":"response.completed","response":{"usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":40},"output_tokens":5}}}`)})
	if got := m.Tokens(); got != (Tokens{50, 40, 5}) {
		t.Errorf("responses: got %+v", got)
	}
	m = NewMeter(EmbeddingsAPI)
	if err := m.Body([]byte(`{"data":[],"usage":{"prompt_tokens":7,"total_tokens":7}}`)); err != nil || m.Tokens().In != 7 {
		t.Errorf("embeddings: got %+v, %v", m.Tokens(), err)
	}
}

func TestMeterNotesToolCalls(t *testing.T) {
	want := []FunctionCall{{"list", "{}"}, {"read", `{"path":"a.txt"}`}}
	for name, answer := range map[string]struct {
		api    API
		events []string // a single one is a complete answer
	}{
		"responses": {ResponsesAPI, []string{`{"id":"r","output":[{"type":"reasoning","summary":[]},{"type":"function_call","name":"list","arguments":"{}"},{"type":"function_call","name":"read","arguments":"{\"path\":\"a.txt\"}"}]}`}},
		"responses, streamed": {ResponsesAPI, []string{
			`{"type":"response.output_item.added","item":{"type":"function_call","name":"list","arguments":""}}`,
			`{"type":"response.function_call_arguments.delta","delta":"{}"}`,
			`{"type":"response.output_item.done","item":{"type":"function_call","name":"list","arguments":"{}"}}`,
			`{"type":"response.output_item.done","item":{"type":"function_call","name":"read","arguments":"{\"path\":\"a.txt\"}"}}`,
		}},
		"messages": {MessagesAPI, []string{`{"content":[{"type":"text","text":"Ok"},{"type":"tool_use","name":"list","input":{}},{"type":"tool_use","name":"read","input":{"path":"a.txt"}}]}`}},
		"messages, streamed": {MessagesAPI, []string{
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Ok"}}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","name":"list","input":{}}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
			`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","name":"read","input":{}}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"a.txt\"}"}}`,
		}},
	} {
		m := NewMeter(answer.api)
		if len(answer.events) == 1 {
			if err := m.Body([]byte(answer.events[0])); err != nil {
				t.Fatal(err)
			}
		} else {
			for _, e := range answer.events {
				m.Event(Event{Data: []byte(e)})
			}
		}
		if !slices.Equal(m.Calls, want) {
			t.Errorf("%s: got %+v", name, m.Calls)
		}
	}
	m := NewMeter(EmbeddingsAPI)
	if err := m.Body([]byte(`{"content":"text","output":"text"}`)); err != nil || len(m.Calls) != 0 {
		t.Errorf("got %+v, %v", m.Calls, err)
	}
}
