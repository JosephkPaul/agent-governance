package llm

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
)

// maxEvent bounds one server-sent event.
const maxEvent = 16 << 20

// Event is one server-sent event. Raw is its exact text including the blank
// line at the end, and is only valid until the next read.
type Event struct {
	Raw  []byte
	Name string
	Data []byte
}

// Done reports whether this is the end marker of a chat completion stream.
func (e *Event) Done() bool { return bytes.Equal(e.Data, []byte("[DONE]")) }

// EventReader splits a stream into server-sent events.
type EventReader struct {
	r    *bufio.Reader
	raw  []byte
	data []byte
}

// NewEventReader reads events from r.
func NewEventReader(r io.Reader) *EventReader {
	return &EventReader{r: bufio.NewReaderSize(r, 32<<10)}
}

// Next returns the next event, or io.EOF at the end of the stream.
func (er *EventReader) Next() (Event, error) {
	er.raw, er.data = er.raw[:0], er.data[:0]
	name := ""
	for {
		start := len(er.raw)
		for {
			chunk, err := er.r.ReadSlice('\n')
			er.raw = append(er.raw, chunk...)
			if len(er.raw) > maxEvent {
				return Event{}, errors.New("a stream event is too large")
			}
			if err == nil {
				break
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if errors.Is(err, io.EOF) && len(er.data) > 0 {
				// Some servers end the stream without the last blank line.
				er.raw = append(er.raw, '\n', '\n')
				return Event{er.raw, name, er.data}, nil
			}
			return Event{}, err
		}
		line := bytes.TrimRight(er.raw[start:], "\r\n")
		if len(line) == 0 {
			if len(er.data) == 0 && name == "" {
				er.raw = er.raw[:0] // comment or keep-alive
				continue
			}
			return Event{er.raw, name, er.data}, nil
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			name = string(value)
		case "data":
			if len(er.data) > 0 {
				er.data = append(er.data, '\n')
			}
			er.data = append(er.data, value...)
		}
	}
}

// Answer is what a model returned, assembled from a response or a stream.
type Answer struct {
	Message Message
	Finish  string
	Tokens  Tokens
	Metered bool // the backend reported usage
}

// Failed reports whether the backend ended the answer because of a fault.
func (a *Answer) Failed() bool {
	switch a.Finish {
	case "error", "abort", "server_interrupted":
		return true
	}
	return false
}

// ParseResponse reads a complete chat completion.
func ParseResponse(body []byte) (Answer, error) {
	var r Response
	if err := json.Unmarshal(body, &r, lenient); err != nil {
		return Answer{}, err
	}
	if len(r.Choices) == 0 {
		return Answer{}, errors.New("the response has no choices")
	}
	a := Answer{Message: r.Choices[0].Message, Finish: r.Choices[0].FinishReason}
	if r.Usage != nil {
		a.Tokens, a.Metered = r.Usage.Tokens(), true
	}
	return a, nil
}

// lenient accepts what real servers send, such as repeated member names.
var lenient = json.JoinOptions(allowDuplicates, allowInvalidUTF8)

// Assembler builds an answer from the chunks of a chat completion stream.
type Assembler struct {
	answer           Answer
	text, reasoning  bytes.Buffer
	args             []bytes.Buffer
	hasText, hasNote bool
}

// Add reads one chunk. The first result reports whether the chunk carries
// usage only, which clients that did not ask for usage must not see.
func (a *Assembler) Add(data []byte) (usageOnly bool, err error) {
	var c struct {
		Response
		Error jsontext.Value `json:"error"`
	}
	if err := json.Unmarshal(data, &c, lenient); err != nil {
		return false, err
	}
	if c.Error.Kind() == '{' || c.Error.Kind() == '"' {
		a.answer.Finish = "error" // servers report faults in the middle of a stream this way
	}
	if c.Usage != nil {
		a.answer.Tokens, a.answer.Metered = c.Usage.Tokens(), true
	}
	for _, ch := range c.Choices {
		if ch.Index != 0 {
			continue
		}
		d := &ch.Delta
		if s := d.Content.Text(); s != "" {
			a.text.WriteString(s)
			a.hasText = true
		}
		for _, r := range []*string{d.Reasoning, d.ReasoningContent} {
			if r != nil && *r != "" {
				a.reasoning.WriteString(*r)
				a.hasNote = true
				break // servers that send both names repeat the same text
			}
		}
		for _, tc := range d.ToolCalls {
			i := len(a.answer.Message.ToolCalls)
			if tc.Index != nil {
				i = *tc.Index
			}
			if i < 0 || i > 1024 {
				continue
			}
			for len(a.answer.Message.ToolCalls) <= i {
				a.answer.Message.ToolCalls = append(a.answer.Message.ToolCalls, ToolCall{Type: "function"})
				a.args = append(a.args, bytes.Buffer{})
			}
			call := &a.answer.Message.ToolCalls[i]
			if tc.ID != "" {
				call.ID = tc.ID
			}
			if tc.Function.Name != "" {
				call.Function.Name = tc.Function.Name
			}
			a.args[i].WriteString(tc.Function.Arguments)
		}
		if ch.FinishReason != "" {
			a.answer.Finish = ch.FinishReason
		}
	}
	return len(c.Choices) == 0 && c.Usage != nil, nil
}

// Answer returns the assembled answer.
func (a *Assembler) Answer() Answer {
	out := a.answer
	out.Message.Role = Assistant
	if a.hasText {
		out.Message.Content = TextContent(a.text.String())
	}
	if a.hasNote {
		s := a.reasoning.String()
		out.Message.ReasoningContent = &s
	}
	for i := range out.Message.ToolCalls {
		out.Message.ToolCalls[i].Function.Arguments = a.args[i].String()
	}
	return out
}
