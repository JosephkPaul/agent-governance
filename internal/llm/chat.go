// Package llm holds the wire formats of the model APIs. Fields that the
// gateway does not know are kept and passed on unchanged.
package llm

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"strings"
)

// Roles of chat messages.
const (
	System    = "system"
	Developer = "developer"
	User      = "user"
	Assistant = "assistant"
	ToolRole  = "tool"
)

// Request is a chat completion request.
type Request struct {
	Model               string         `json:"model"`
	Messages            []Message      `json:"messages"`
	Tools               []Tool         `json:"tools,omitzero"`
	Stream              bool           `json:"stream,omitzero"`
	StreamOptions       *StreamOptions `json:"stream_options,omitzero"`
	MaxTokens           int64          `json:"max_tokens,omitzero"`
	MaxCompletionTokens int64          `json:"max_completion_tokens,omitzero"`
	N                   int            `json:"n,omitzero"`
	Temperature         *float64       `json:"temperature,omitzero"`
	ResponseFormat      jsontext.Value `json:"response_format,omitzero"`
	PromptCacheKey      string         `json:"prompt_cache_key,omitzero"`
	Extra               jsontext.Value `json:",embed"`
}

// StreamOptions controls a streamed answer.
type StreamOptions struct {
	IncludeUsage bool           `json:"include_usage,omitzero"`
	Extra        jsontext.Value `json:",embed"`
}

// OutputLimit returns the output cap the client set, or 0.
func (r *Request) OutputLimit() int64 { return max(r.MaxTokens, r.MaxCompletionTokens) }

// Message is one entry of a conversation.
type Message struct {
	Role             string         `json:"role,omitzero"`
	Content          Content        `json:"content,omitzero"`
	Name             string         `json:"name,omitzero"`
	ToolCalls        []ToolCall     `json:"tool_calls,omitzero"`
	ToolCallID       string         `json:"tool_call_id,omitzero"`
	Reasoning        *string        `json:"reasoning,omitzero"`         // vLLM, Ollama
	ReasoningContent *string        `json:"reasoning_content,omitzero"` // SGLang, llama.cpp, DeepSeek
	Extra            jsontext.Value `json:",embed"`
}

// ToolCall is a call that the model asks the agent to make.
type ToolCall struct {
	Index    *int           `json:"index,omitzero"` // only in stream chunks
	ID       string         `json:"id,omitzero"`
	Type     string         `json:"type,omitzero"`
	Function FunctionCall   `json:"function,omitzero"`
	Extra    jsontext.Value `json:",embed"`
}

// FunctionCall names a function and carries its arguments as JSON text.
type FunctionCall struct {
	Name      string `json:"name,omitzero"`
	Arguments string `json:"arguments"`
}

// Tool is a function offered to the model.
type Tool struct {
	Type     string         `json:"type"`
	Function Function       `json:"function,omitzero"`
	Extra    jsontext.Value `json:",embed"`
}

// Function describes a tool.
type Function struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitzero"`
	Parameters  jsontext.Value `json:"parameters,omitzero"`
	Extra       jsontext.Value `json:",embed"`
}

// Content is a string, a list of parts, or null.
type Content struct {
	text  string
	parts []Part
	kind  contentKind
}

type contentKind uint8

const (
	contentAbsent contentKind = iota
	contentNull
	contentText
	contentParts
)

// Part is one element of a multi-part message.
type Part struct {
	Type  string         `json:"type"`
	Text  string         `json:"text,omitzero"`
	Extra jsontext.Value `json:",embed"`
}

// TextContent returns plain text content.
func TextContent(s string) Content { return Content{text: s, kind: contentText} }

// Text returns all text, with parts joined by newlines.
func (c *Content) Text() string {
	if c.kind != contentParts {
		return c.text
	}
	var texts []string
	for _, p := range c.parts {
		if p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// MapText applies fn to every piece of text and leaves other parts alone.
func (c *Content) MapText(fn func(string) string) {
	if c.kind != contentParts {
		c.text = fn(c.text)
		return
	}
	parts := make([]Part, len(c.parts))
	for i, p := range c.parts {
		if p.Text != "" {
			p.Text = fn(p.Text)
		}
		parts[i] = p
	}
	c.parts = parts
}

// Prepend puts text in front of the content.
func (c *Content) Prepend(text string) {
	if c.kind == contentParts {
		c.parts = append([]Part{{Type: "text", Text: text}}, c.parts...)
		return
	}
	*c = TextContent(text + c.text)
}

// Media returns the types of the parts that are not text.
func (c *Content) Media() []string {
	var kinds []string
	for _, p := range c.parts {
		if p.Type != "text" {
			kinds = append(kinds, p.Type)
		}
	}
	return kinds
}

// DropMedia replaces parts that are not text with a note.
func (c *Content) DropMedia() {
	if len(c.Media()) == 0 {
		return
	}
	var texts []string
	for _, p := range c.parts {
		if p.Type == "text" {
			texts = append(texts, p.Text)
		} else {
			texts = append(texts, "["+strings.ReplaceAll(strings.TrimPrefix(p.Type, "input_"), "_", " ")+" omitted: the current model cannot read it]")
		}
	}
	*c = TextContent(strings.Join(texts, "\n"))
}

// IsZero supports omitzero: absent content is left out, null is kept.
func (c Content) IsZero() bool { return c.kind == contentAbsent }

// MarshalJSONTo writes the content in the form it was read.
func (c Content) MarshalJSONTo(enc *jsontext.Encoder) error {
	switch c.kind {
	case contentParts:
		return json.MarshalEncode(enc, c.parts)
	case contentText:
		return enc.WriteToken(jsontext.String(c.text))
	}
	return enc.WriteToken(jsontext.Null)
}

// UnmarshalJSONFrom reads a string, a list of parts, or null.
func (c *Content) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	switch dec.PeekKind() {
	case 'n':
		*c = Content{kind: contentNull}
		return dec.SkipValue()
	case '"':
		*c = Content{kind: contentText}
		return json.UnmarshalDecode(dec, &c.text)
	case '[':
		*c = Content{kind: contentParts}
		return json.UnmarshalDecode(dec, &c.parts)
	}
	return errors.New("content must be a string or a list of parts")
}

// Response is a complete chat completion.
type Response struct {
	ID      string   `json:"id"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   *Usage   `json:"usage"`
}

// Choice is one answer of a completion or the delta of one in a stream.
type Choice struct {
	Index        int     `json:"index"`
	Message      Message `json:"message"`
	Delta        Message `json:"delta"`
	FinishReason string  `json:"finish_reason"`
}

// Usage counts tokens the way the backend billed them.
type Usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	PromptDetails    struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitzero"`
}

// Tokens is token usage in one form for all APIs. In includes Cached.
type Tokens struct {
	In, Cached, Out int64
}

// Tokens converts chat completion usage.
func (u *Usage) Tokens() Tokens {
	return Tokens{In: u.PromptTokens, Cached: min(u.PromptDetails.CachedTokens, u.PromptTokens), Out: u.CompletionTokens}
}
