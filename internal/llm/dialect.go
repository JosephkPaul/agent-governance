package llm

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"strings"
	"unicode"
)

var (
	allowDuplicates  = jsontext.AllowDuplicateNames(true)
	allowInvalidUTF8 = jsontext.AllowInvalidUTF8(true)
)

// API names one of the request formats that the gateway accepts.
type API string

// Supported formats. The gateway understands Chat fully. Responses and
// Messages are governed and metered, but their content is passed through
// untouched, because signatures and server-side state depend on it.
const (
	ChatAPI       API = "chat"
	ResponsesAPI  API = "responses"
	MessagesAPI   API = "messages"
	EmbeddingsAPI API = "embeddings"
)

// APIs lists the supported formats.
var APIs = []API{ChatAPI, ResponsesAPI, MessagesAPI, EmbeddingsAPI}

// Path returns the endpoint of an API below the backend's base URL.
func (a API) Path() string {
	switch a {
	case ResponsesAPI:
		return "/v1/responses"
	case MessagesAPI:
		return "/v1/messages"
	case EmbeddingsAPI:
		return "/v1/embeddings"
	}
	return "/v1/chat/completions"
}

// Envelope is the part of a pass-through request that the gateway reads and
// may change. Everything else keeps its exact bytes.
type Envelope struct {
	Model           string         `json:"model"`
	Stream          bool           `json:"stream,omitzero"`
	MaxTokens       int64          `json:"max_tokens,omitzero"`
	MaxOutputTokens int64          `json:"max_output_tokens,omitzero"`
	Extra           jsontext.Value `json:",embed"`
}

// OutputLimit returns the output cap the client set, or 0.
func (e *Envelope) OutputLimit() int64 { return max(e.MaxTokens, e.MaxOutputTokens) }

// Opening returns the system prompt and the first user message, which identify
// the task. It understands the content formats of all pass-through APIs.
func (e *Envelope) Opening() (system, user string) {
	var body struct {
		System       jsontext.Value `json:"system"`
		Instructions string         `json:"instructions"`
		Messages     jsontext.Value `json:"messages"`
		Input        jsontext.Value `json:"input"`
	}
	if json.Unmarshal(e.Extra, &body, lenient) != nil {
		return "", ""
	}
	system = body.Instructions + looseText(body.System)
	turns := body.Messages
	if len(turns) == 0 {
		turns = body.Input
	}
	if turns.Kind() != '[' {
		return system, looseText(turns)
	}
	var list []struct {
		Role    string         `json:"role"`
		Content jsontext.Value `json:"content"`
	}
	if json.Unmarshal(turns, &list, lenient) != nil {
		return system, looseText(turns)
	}
	for _, m := range list {
		if m.Role == User {
			return system, looseText(m.Content)
		}
	}
	return system, ""
}

// Reading is what a model gets to read of a pass-through request.
type Reading struct {
	Texts    []string
	Messages int
	Pictures int
	Tools    bool
}

// Reading goes through the content of all pass-through APIs. It leaves out the
// data of pictures and files.
func (e *Envelope) Reading() Reading {
	var body struct {
		System       any              `json:"system"`
		Instructions any              `json:"instructions"`
		Messages     []any            `json:"messages"`
		Input        any              `json:"input"`
		Tools        []jsontext.Value `json:"tools"`
	}
	if json.Unmarshal(e.Extra, &body, lenient) != nil {
		return Reading{Texts: []string{string(e.Extra)}, Messages: 1}
	}
	items, _ := body.Input.([]any)
	r := Reading{Messages: max(len(body.Messages)+len(items), 1), Tools: len(body.Tools) > 0}
	for _, t := range body.Tools {
		r.Texts = append(r.Texts, string(t))
	}
	for _, v := range []any{body.System, body.Instructions, body.Messages, body.Input} {
		r.add("text", v)
	}
	return r
}

func (r *Reading) add(key string, v any) {
	switch v := v.(type) {
	case string:
		switch key {
		case "type":
			if v == "image" || v == "input_image" {
				r.Pictures++
			}
		case "role", "id", "call_id", "tool_use_id":
		default:
			if key == "text" || key == "content" || key == "output" || !encoded(v) {
				r.Texts = append(r.Texts, v)
			}
		}
	case []any:
		for _, item := range v {
			r.add(key, item)
		}
	case map[string]any:
		if key == "input" { // the arguments of a tool call
			arguments, _ := json.Marshal(v, lenient)
			r.Texts = append(r.Texts, string(arguments))
			return
		}
		for name, item := range v {
			r.add(name, item)
		}
	}
}

// encoded reports whether a string holds the data of a picture, a file, or a
// signature rather than something to read.
func encoded(s string) bool {
	const sample = 256
	return len(s) >= sample && !strings.ContainsFunc(s[len(s)-sample:], func(r rune) bool {
		return r > unicode.MaxASCII || !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("+/=-_", r)
	})
}

// looseText returns the text in a string or in a list of parts.
func looseText(v jsontext.Value) string {
	switch v.Kind() {
	case '"':
		var s string
		_ = json.Unmarshal(v, &s, lenient)
		return s
	case '[':
		var items []jsontext.Value
		if json.Unmarshal(v, &items, lenient) != nil {
			return ""
		}
		var texts []string
		for _, item := range items {
			if item.Kind() == '"' {
				texts = append(texts, looseText(item))
				continue
			}
			var part struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(item, &part, lenient) == nil && part.Text != "" {
				texts = append(texts, part.Text)
			}
		}
		return strings.Join(texts, "\n")
	}
	return ""
}

// genericUsage covers the usage objects of all three APIs.
type genericUsage struct {
	InputTokens   int64 `json:"input_tokens"`
	OutputTokens  int64 `json:"output_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	InputDetails  struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	PromptTokens int64 `json:"prompt_tokens"`
}

// Meter reads the usage of a pass-through answer, and which tools it asks for.
type Meter struct {
	api     API
	usage   genericUsage
	ID      string // of the answer, which a later request may refer to
	Calls   []FunctionCall
	Metered bool
	Failed  bool
}

// genericItem is a part of an answer: a tool call has the type function_call
// in the Responses API, and tool_use in the Messages API.
type genericItem struct {
	Type      string         `json:"type"`
	Name      string         `json:"name"`
	Arguments string         `json:"arguments"`
	Input     jsontext.Value `json:"input"`
}

func (m *Meter) item(i *genericItem) {
	switch {
	case i == nil:
	case i.Type == "function_call":
		m.Calls = append(m.Calls, FunctionCall{i.Name, i.Arguments})
	case i.Type == "tool_use":
		m.Calls = append(m.Calls, FunctionCall{i.Name, string(i.Input)})
	}
}

// NewMeter returns a meter for one answer.
func NewMeter(api API) *Meter { return &Meter{api: api} }

// Tokens returns the usage seen so far.
func (m *Meter) Tokens() Tokens {
	u := m.usage
	if m.api == MessagesAPI {
		// This API reports cached tokens beside, not within, the input tokens.
		return Tokens{In: u.InputTokens + u.CacheRead + u.CacheCreation, Cached: u.CacheRead, Out: u.OutputTokens}
	}
	in := u.InputTokens + u.PromptTokens
	return Tokens{In: in, Cached: min(u.InputDetails.CachedTokens, in), Out: u.OutputTokens}
}

// Body reads a complete, non-streamed answer.
func (m *Meter) Body(body []byte) error {
	var r struct {
		ID      string         `json:"id"`
		Usage   *genericUsage  `json:"usage"`
		Status  string         `json:"status"`
		Output  jsontext.Value `json:"output"`
		Content jsontext.Value `json:"content"`
	}
	if err := json.Unmarshal(body, &r, lenient); err != nil {
		return errors.New("the backend sent an answer that is not JSON")
	}
	m.ID, m.Failed = r.ID, r.Status == "failed"
	m.merge(r.Usage)
	for _, list := range []jsontext.Value{r.Output, r.Content} {
		var items []genericItem
		if list.Kind() == '[' && json.Unmarshal(list, &items, lenient) == nil {
			for _, i := range items {
				m.item(&i)
			}
		}
	}
	return nil
}

// Event reads one event of a streamed answer.
func (m *Meter) Event(e Event) {
	var ev struct {
		Type     string        `json:"type"`
		Usage    *genericUsage `json:"usage"`
		Response *struct {
			ID    string        `json:"id"`
			Usage *genericUsage `json:"usage"`
		} `json:"response"`
		Message *struct {
			Usage *genericUsage `json:"usage"`
		} `json:"message"`
		Item  *genericItem `json:"item"`
		Block *genericItem `json:"content_block"`
		Delta struct {
			PartialJSON string `json:"partial_json"`
		} `json:"delta"`
	}
	if json.Unmarshal(e.Data, &ev, lenient) != nil {
		return
	}
	switch ev.Type {
	case "error", "response.failed":
		m.Failed = true
	case "response.output_item.done":
		m.item(ev.Item)
	case "content_block_start":
		if ev.Block != nil {
			ev.Block.Input = nil // it follows in pieces
		}
		m.item(ev.Block)
	case "content_block_delta":
		if n := len(m.Calls); n > 0 {
			m.Calls[n-1].Arguments += ev.Delta.PartialJSON
		}
	}
	m.merge(ev.Usage)
	if ev.Response != nil {
		m.ID = ev.Response.ID
		m.merge(ev.Response.Usage)
	}
	if ev.Message != nil {
		m.merge(ev.Message.Usage)
	}
}

// merge keeps the largest value of each counter, because streams repeat and
// complete the counters as they go.
func (m *Meter) merge(u *genericUsage) {
	if u == nil {
		return
	}
	m.Metered = true
	m.usage.InputTokens = max(m.usage.InputTokens, u.InputTokens)
	m.usage.OutputTokens = max(m.usage.OutputTokens, u.OutputTokens)
	m.usage.CacheRead = max(m.usage.CacheRead, u.CacheRead)
	m.usage.CacheCreation = max(m.usage.CacheCreation, u.CacheCreation)
	m.usage.InputDetails.CachedTokens = max(m.usage.InputDetails.CachedTokens, u.InputDetails.CachedTokens)
	m.usage.PromptTokens = max(m.usage.PromptTokens, u.PromptTokens)
}
