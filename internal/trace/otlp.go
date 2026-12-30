package trace

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Content types of the OTLP/HTTP protocol.
const (
	typeProtobuf = "application/x-protobuf"
	typeJSON     = "application/json"
)

// Errors that say how to answer an export request.
var (
	ErrFormat   = errors.New("the body is not an OTLP trace export")
	ErrTooLarge = errors.New("the body is too large")
)

// Received is a span from another program with what identifies its sender.
type Received struct {
	Span
	Agent        string // name of the agent, or of the service when it names none
	Conversation string // the sender's own session ID, if any
	Model        string // model name as the sender wrote it
	Task         string // task type, if the sender names one
	Framework    string
}

// Decode reads an export request with at most limit bytes after decompression.
func Decode(h http.Header, body io.Reader, limit int64) (*tracepb.TracesData, error) {
	if h.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(body)
		if err != nil {
			return nil, ErrFormat
		}
		body = z
	}
	// The limit applies while reading, so a small file cannot unpack to
	// gigabytes.
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	switch {
	case err != nil:
		return nil, ErrFormat
	case int64(len(raw)) > limit:
		return nil, ErrTooLarge
	}
	// An export request has the same encoding as TracesData.
	data := new(tracepb.TracesData)
	if contentType(h) == typeJSON {
		if (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, data) != nil {
			return nil, ErrFormat
		}
		fixIDs(data)
		return data, nil
	}
	if proto.Unmarshal(raw, data) != nil {
		return nil, ErrFormat
	}
	return data, nil
}

func contentType(h http.Header) string {
	if t, _, _ := mime.ParseMediaType(h.Get("Content-Type")); t == typeJSON {
		return typeJSON
	}
	return typeProtobuf
}

// fixIDs repairs the IDs of the JSON format. OTLP writes them in hexadecimal,
// while the general JSON decoder has read them as base64. Encoding them again
// gives the original text back.
func fixIDs(data *tracepb.TracesData) {
	fix := func(b []byte) []byte {
		raw, err := hex.DecodeString(base64.StdEncoding.EncodeToString(b))
		if err != nil {
			return nil
		}
		return raw
	}
	for _, rs := range data.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, s := range ss.Spans {
				s.TraceId, s.SpanId, s.ParentSpanId = fix(s.TraceId), fix(s.SpanId), fix(s.ParentSpanId)
			}
		}
	}
}

// Answer returns the response to an export request in the format the sender
// used. Rejected spans must not be sent again.
func Answer(h http.Header, rejected int64, message string) (string, []byte) {
	if contentType(h) == typeJSON {
		if rejected == 0 {
			return typeJSON, []byte("{}")
		}
		body, _ := json.Marshal(map[string]any{"partialSuccess": map[string]any{"rejectedSpans": strconv.FormatInt(rejected, 10), "errorMessage": message}})
		return typeJSON, body
	}
	if rejected == 0 {
		return typeProtobuf, nil
	}
	partial := protowire.AppendTag(nil, 1, protowire.VarintType)
	partial = protowire.AppendVarint(partial, uint64(rejected)) //nolint:gosec // a count is never negative
	partial = protowire.AppendTag(partial, 2, protowire.BytesType)
	partial = protowire.AppendString(partial, message)
	body := protowire.AppendTag(nil, 1, protowire.BytesType)
	return typeProtobuf, protowire.AppendBytes(body, partial)
}

type attributes map[string]any

func attributesOf(list []*commonpb.KeyValue) attributes {
	out := make(attributes, len(list))
	for _, kv := range list {
		if v := valueOf(kv.GetValue()); v != nil {
			out[kv.GetKey()] = v
		}
	}
	return out
}

func valueOf(v *commonpb.AnyValue) any {
	switch v := v.GetValue().(type) {
	case *commonpb.AnyValue_StringValue:
		return v.StringValue
	case *commonpb.AnyValue_BoolValue:
		return v.BoolValue
	case *commonpb.AnyValue_IntValue:
		return v.IntValue
	case *commonpb.AnyValue_DoubleValue:
		return v.DoubleValue
	}
	return nil // lists and maps hold conversation content
}

func (a attributes) text(names ...string) string {
	for _, n := range names {
		if s, ok := a[n].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func (a attributes) number(names ...string) float64 {
	for _, n := range names {
		switch v := a[n].(type) {
		case int64:
			return float64(v)
		case float64:
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				return v
			}
		case string: // some libraries write every value as text
			if f, err := strconv.ParseFloat(v, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
				return f
			}
		}
	}
	return 0
}

func (a attributes) count(names ...string) int64 { return int64(max(a.number(names...), 0)) }

// Convert turns an export into spans and counts the ones that are malformed.
// It understands the names of OpenTelemetry GenAI in all versions,
// OpenInference, OpenLLMetry, and several agent products.
func Convert(data *tracepb.TracesData) (spans []Received, rejected int64) {
	for _, rs := range data.ResourceSpans {
		resource := attributesOf(rs.GetResource().GetAttributes())
		for _, ss := range rs.ScopeSpans {
			for _, s := range ss.Spans {
				if len(s.TraceId) != 16 || len(s.SpanId) != 8 || s.EndTimeUnixNano < s.StartTimeUnixNano || s.StartTimeUnixNano > math.MaxInt64 {
					rejected++
					continue
				}
				spans = append(spans, convert(s, resource, ss.GetScope().GetName()))
			}
		}
	}
	return spans, rejected
}

func convert(s *tracepb.Span, resource attributes, scope string) Received {
	a := attributesOf(s.Attributes)
	r := Received{
		Span: Span{
			TraceID: hex.EncodeToString(s.TraceId), SpanID: hex.EncodeToString(s.SpanId), ParentID: hex.EncodeToString(s.ParentSpanId),
			Source: OTLP, Kind: kindOf(s, a), Name: clip(s.Name, 200), Status: OK, Message: clip(s.GetStatus().GetMessage(), 500),
			StartedAt:  store.At(time.Unix(0, int64(s.StartTimeUnixNano))),           //nolint:gosec // checked by the caller
			DurationMS: int64((s.EndTimeUnixNano - s.StartTimeUnixNano) / 1_000_000), //nolint:gosec // smaller than the above
		},
		Agent:        cmp.Or(a.text("gen_ai.agent.name", "agent.name", "gen_ai.workflow.name", "traceloop.workflow.name"), resource.text("gen_ai.agent.name", "service.name")),
		Conversation: a.text("gen_ai.conversation.id", "session.id", "langfuse.session.id", "traceloop.association.properties.session_id", "langsmith.trace.session_id"),
		Task:         a.text("agentgov.task", "gen_ai.task.type"),
		Framework:    frameworkOf(scope),
	}
	if e := a.text("error.type"); e != "" || s.GetStatus().GetCode() == tracepb.Status_STATUS_CODE_ERROR {
		r.Status = Error
		r.Message = cmp.Or(r.Message, e)
	}
	switch r.Kind {
	case Model:
		r.Model = a.text("gen_ai.response.model", "llm.response.model_name", "gen_ai.request.model", "llm.request.model_name", "llm.model_name", "ai.response.model", "ai.model.id", "model")
		r.TokensIn = a.count("gen_ai.usage.input_tokens", "llm.token_count.prompt", "gen_ai.usage.prompt_tokens", "ai.usage.promptTokens", "ai.usage.inputTokens", "input_tokens")
		r.TokensOut = a.count("gen_ai.usage.output_tokens", "llm.token_count.completion", "gen_ai.usage.completion_tokens", "ai.usage.completionTokens", "ai.usage.outputTokens", "output_tokens")
		r.TokensCached = a.count("gen_ai.usage.cache_read.input_tokens", "llm.token_count.prompt_details.cache_read", "gen_ai.usage.cache_read_input_tokens", "ai.usage.cachedInputTokens", "cache_read_tokens")
		written := a.count("gen_ai.usage.cache_write.input_tokens", "gen_ai.usage.cache_creation.input_tokens", "gen_ai.usage.cache_creation_input_tokens", "cache_creation_tokens")
		if a["cache_read_tokens"] != nil || r.TokensCached+written > r.TokensIn {
			r.TokensIn += r.TokensCached + written // this sender counts cached tokens apart
		}
		r.CostUSD = max(a.number("llm.cost.total", "gen_ai.usage.cost", "langfuse.cost.total"), 0)
		r.FirstMS = a.count("ttft_ms")
		if f := a.number("gen_ai.response.time_to_first_chunk"); f > 0 {
			r.FirstMS = int64(f * 1000)
		}
	case Tool:
		r.Tool = clip(cmp.Or(a.text("gen_ai.tool.name", "tool.name", "ai.toolCall.name", "traceloop.entity.name", "tool_name"), strings.TrimPrefix(s.Name, "execute_tool ")), 200)
	}
	r.Attributes.V = harmless(a)
	return r
}

func kindOf(s *tracepb.Span, a attributes) string {
	switch a.text("gen_ai.operation.name") {
	case "chat", "generate_content", "text_completion", "realtime_inference":
		return Model
	case "invoke_agent", "invoke_workflow", "invoke_runner", "create_agent":
		return Agent
	case "execute_tool":
		return Tool
	case "agent_step", "plan":
		return Step
	}
	if m := a.text("mcp.method.name"); m == "tools/call" {
		return Tool
	} else if m != "" {
		return Other
	}
	switch strings.ToLower(cmp.Or(a.text("openinference.span.kind"), a.text("traceloop.span.kind"), a.text("langsmith.span.kind"))) {
	case "llm":
		return Model
	case "agent", "workflow":
		return Agent
	case "tool":
		return Tool
	case "chain", "task":
		return Step
	}
	if t := a.text("llm.request.type"); t == "chat" || t == "completion" {
		return Model
	}
	switch op := cmp.Or(a.text("ai.operationId"), s.Name); {
	case strings.HasSuffix(op, ".doGenerate"), strings.HasSuffix(op, ".doStream"), op == "claude_code.llm_request":
		return Model
	case op == "ai.toolCall", op == "claude_code.tool":
		return Tool
	}
	return Other
}

var frameworks = []struct{ part, name string }{
	{"langchain", "LangChain"}, {"langgraph", "LangGraph"}, {"llamaindex", "LlamaIndex"}, {"llama_index", "LlamaIndex"}, {"crewai", "CrewAI"},
	{"pydantic", "Pydantic AI"}, {"autogen", "AutoGen"}, {"agent_framework", "Microsoft Agent Framework"}, {"openai_agents", "OpenAI Agents SDK"},
	{"openai-agents", "OpenAI Agents SDK"}, {"google.adk", "Google ADK"}, {"google_adk", "Google ADK"}, {"ai-sdk", "Vercel AI SDK"}, {"smolagents", "smolagents"},
	{"haystack", "Haystack"}, {"claude_code", "Claude Code"}, {"codex", "Codex"}, {"strands", "Strands Agents"}, {"mastra", "Mastra"}, {"semantic_kernel", "Semantic Kernel"},
}

func frameworkOf(scope string) string {
	scope = strings.ToLower(scope)
	for _, f := range frameworks {
		if strings.Contains(scope, f.part) {
			return f.name
		}
	}
	return ""
}

// harmless keeps the short attributes. Prompts, answers, and arguments are
// dropped by name and by length.
func harmless(a attributes) map[string]any {
	out := make(map[string]any)
	for k, v := range a {
		if s, ok := v.(string); ok {
			l := strings.ToLower(k)
			if len(s) > 200 || slices.ContainsFunc([]string{"prompt", "completion", "message", "input", "output", "instruction", "argument", "result", "content", "body", "header", "authorization"}, func(p string) bool { return strings.Contains(l, p) }) {
				continue
			}
		}
		if len(out) < 60 {
			out[clip(k, 120)] = v
		}
	}
	return out
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// Exporter forwards the platform's own spans to another collector.
type Exporter struct {
	URL    string
	Client *http.Client
}

// Export sends spans in the current OpenTelemetry GenAI format.
func (e *Exporter) Export(ctx context.Context, spans []Span) error {
	list := make([]*tracepb.Span, 0, len(spans))
	for _, s := range spans {
		list = append(list, export(s))
	}
	body, err := proto.Marshal(&tracepb.TracesData{ResourceSpans: []*tracepb.ResourceSpans{{
		Resource:   &resourcepb.Resource{Attributes: []*commonpb.KeyValue{textAttribute("service.name", "agentgov")}},
		ScopeSpans: []*tracepb.ScopeSpans{{Scope: &commonpb.InstrumentationScope{Name: "agentgov"}, Spans: list}},
	}}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", typeProtobuf)
	resp, err := e.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck // the answer has no content that matters
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the collector answered %s", resp.Status)
	}
	return nil
}

func export(s Span) *tracepb.Span {
	id := func(s string) []byte { b, _ := hex.DecodeString(s); return b }
	start := uint64(s.StartedAt.UnixNano()) //nolint:gosec // after 1970
	out := &tracepb.Span{
		TraceId: id(s.TraceID), SpanId: id(s.SpanID), ParentSpanId: id(s.ParentID), Name: s.Name, Kind: tracepb.Span_SPAN_KIND_CLIENT,
		StartTimeUnixNano: start, EndTimeUnixNano: start + uint64(s.DurationMS)*1_000_000, Status: &tracepb.Status{}, //nolint:gosec // a duration is never negative
		Attributes: []*commonpb.KeyValue{textAttribute("gen_ai.conversation.id", s.SessionID), textAttribute("gen_ai.agent.id", s.AgentID)},
	}
	if s.Status != OK {
		out.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: s.Message}
	}
	switch s.Kind {
	case Model:
		out.Attributes = append(out.Attributes, textAttribute("gen_ai.operation.name", "chat"), textAttribute("gen_ai.response.model", s.ModelID),
			countAttribute("gen_ai.usage.input_tokens", s.TokensIn), countAttribute("gen_ai.usage.cache_read.input_tokens", s.TokensCached), countAttribute("gen_ai.usage.output_tokens", s.TokensOut))
	case Tool:
		out.Attributes = append(out.Attributes, textAttribute("gen_ai.operation.name", "execute_tool"), textAttribute("gen_ai.tool.name", s.Tool))
	}
	for k, v := range s.Attributes.V {
		switch v := v.(type) {
		case string:
			out.Attributes = append(out.Attributes, textAttribute("agentgov."+k, v))
		case float64:
			out.Attributes = append(out.Attributes, &commonpb.KeyValue{Key: "agentgov." + k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: v}}})
		}
	}
	return out
}

func textAttribute(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func countAttribute(k string, v int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}}}
}
