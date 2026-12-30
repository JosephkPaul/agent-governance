package trace

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

var jsonHeader = http.Header{"Content-Type": {"application/json; charset=utf-8"}}

// payload wraps span fields the way an exporter does.
func payload(spans ...string) string {
	return `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"invoice-bot"}}]},"unknownField":1,
		"scopeSpans":[{"scope":{"name":"openinference.instrumentation.langchain"},"spans":[` + strings.Join(spans, ",") + `]}]}]}`
}

func span(id, name, attributes string) string {
	return `{"traceId":"5B8EFFF798038103D269B633813FC60C","spanId":"` + id + `","name":"` + name + `","kind":3,
		"startTimeUnixNano":"1767052800000000000","endTimeUnixNano":1767052802500000000,"attributes":[` + attributes + `],"status":{"code":0}}`
}

func text(k, v string) string  { return `{"key":"` + k + `","value":{"stringValue":"` + v + `"}}` }
func count(k, v string) string { return `{"key":"` + k + `","value":{"intValue":"` + v + `"}}` }

func TestConventions(t *testing.T) {
	for name, tc := range map[string]struct {
		attributes, span string
		want             Received
	}{
		"OpenTelemetry": {
			strings.Join([]string{text("gen_ai.operation.name", "chat"), text("gen_ai.request.model", "a"), text("gen_ai.response.model", "qwen3"), text("gen_ai.conversation.id", "c1"),
				count("gen_ai.usage.input_tokens", "1200"), count("gen_ai.usage.cache_read.input_tokens", "1000"), count("gen_ai.usage.output_tokens", "50"), text("gen_ai.agent.name", "Planner"), text("gen_ai.input.messages", "secret")}, ","), "chat a",
			Received{Span: Span{Kind: Model, TokensIn: 1200, TokensCached: 1000, TokensOut: 50}, Model: "qwen3", Agent: "Planner", Conversation: "c1"},
		},
		"OpenInference": {
			strings.Join([]string{text("openinference.span.kind", "LLM"), text("llm.model_name", "glm"), count("llm.token_count.prompt", "10"), count("llm.token_count.completion", "2"), text("session.id", "s")}, ","), "ChatOpenAI",
			Received{Span: Span{Kind: Model, TokensIn: 10, TokensOut: 2}, Model: "glm", Agent: "invoice-bot", Conversation: "s"},
		},
		"OpenLLMetry": {
			strings.Join([]string{text("traceloop.span.kind", "tool"), text("traceloop.entity.name", "lookup")}, ","), "lookup.tool",
			Received{Span: Span{Kind: Tool, Tool: "lookup"}, Agent: "invoice-bot"},
		},
		"input without cached tokens": {
			strings.Join([]string{text("model", "m"), count("input_tokens", "10"), count("cache_read_tokens", "90"), count("output_tokens", "5")}, ","), "claude_code.llm_request",
			Received{Span: Span{Kind: Model, TokensIn: 100, TokensCached: 90, TokensOut: 5}, Model: "m", Agent: "invoice-bot"},
		},
		"anything else is kept": {text("db.system", "x"), "SELECT", Received{Span: Span{Kind: Other}, Agent: "invoice-bot"}},
	} {
		data, err := Decode(jsonHeader, strings.NewReader(payload(span("eee19b7ec3c1b174", tc.span, tc.attributes))), 1<<20)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		spans, rejected := Convert(data)
		if len(spans) != 1 || rejected != 0 {
			t.Errorf("%s: got %d spans, %d rejected", name, len(spans), rejected)
			continue
		}
		got := spans[0]
		if got.TraceID != "5b8efff798038103d269b633813fc60c" || got.SpanID != "eee19b7ec3c1b174" || got.DurationMS != 2500 || got.Framework != "LangChain" {
			t.Errorf("%s: got %+v", name, got)
		}
		if got.Kind != tc.want.Kind || got.TokensIn != tc.want.TokensIn || got.TokensCached != tc.want.TokensCached || got.TokensOut != tc.want.TokensOut ||
			got.Model != tc.want.Model || got.Agent != tc.want.Agent || got.Conversation != tc.want.Conversation || got.Tool != tc.want.Tool {
			t.Errorf("%s: got %+v", name, got)
		}
		if got.Attributes.V["gen_ai.input.messages"] != nil {
			t.Errorf("%s: conversation content must not be stored", name)
		}
	}
}

func TestBadSpansAreCountedNotFatal(t *testing.T) {
	data, err := Decode(jsonHeader, strings.NewReader(payload(span("eee19b7ec3c1b174", "ok", ""), span("ee", "short ID", ""))), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	spans, rejected := Convert(data)
	if len(spans) != 1 || rejected != 1 {
		t.Fatalf("got %d spans, %d rejected", len(spans), rejected)
	}
	if _, body := Answer(jsonHeader, rejected, "bad ID"); string(body) != `{"partialSuccess":{"errorMessage":"bad ID","rejectedSpans":"1"}}` && string(body) != `{"partialSuccess":{"rejectedSpans":"1","errorMessage":"bad ID"}}` {
		t.Errorf("got %s", body)
	}
}

func TestDecodeLimits(t *testing.T) {
	var zipped bytes.Buffer
	z := gzip.NewWriter(&zipped)
	if _, err := io.CopyN(z, zeros{}, 50<<20); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	h := http.Header{"Content-Encoding": {"gzip"}}
	if _, err := Decode(h, &zipped, 1<<20); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v, want a refusal to unpack 50 MB", err)
	}
	if _, err := Decode(jsonHeader, strings.NewReader("{"), 1<<20); !errors.Is(err, ErrFormat) {
		t.Errorf("got %v", err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// What the exporter writes must be readable by the receiver.
func TestExportRoundTrip(t *testing.T) {
	var got []Received
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		data, err := Decode(r.Header, r.Body, 1<<20)
		if err != nil {
			t.Error(err)
			return
		}
		got, _ = Convert(data)
	}))
	defer server.Close()
	sent := Span{TraceID: strings.Repeat("ab", 16), SpanID: strings.Repeat("cd", 8), Name: "chat", Kind: Model, Status: Error, Message: "boom",
		ModelID: "qwen/qwen3", SessionID: "ses_1", StartedAt: store.At(time.UnixMilli(1767052800123)), DurationMS: 70, TokensIn: 5, TokensOut: 6}
	e := Exporter{URL: server.URL, Client: server.Client()}
	if err := e.Export(t.Context(), []Span{sent}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Model != sent.ModelID || got[0].Conversation != "ses_1" || got[0].Status != Error || got[0].DurationMS != 70 || got[0].TokensIn != 5 || !got[0].StartedAt.Equal(sent.StartedAt.Time) {
		t.Errorf("got %+v", got)
	}
}

func TestSaveAndPrune(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		ctx := t.Context()
		old := Span{TraceID: "a", SpanID: "1", SessionID: "s", Kind: Model, StartedAt: store.At(time.Now().AddDate(0, 0, -40))}
		recent := Span{TraceID: "a", SpanID: "2", SessionID: "s", Kind: Tool, StartedAt: store.Now(), Attributes: store.JSON[map[string]any]{V: map[string]any{"x": 1.5}}}
		if err := Save(ctx, db, old, recent); err != nil {
			t.Fatal(err)
		}
		recent.Status = Error
		if err := Save(ctx, db, recent); err != nil {
			t.Fatal(err)
		}
		spans, err := OfSession(ctx, db, "s")
		if err != nil || len(spans) != 2 || spans[1].Status != Error || spans[1].Attributes.V["x"] != 1.5 {
			t.Errorf("got %+v, %v", spans, err)
		}
		if n, err := Prune(ctx, db, store.At(time.Now().AddDate(0, 0, -30))); n != 1 || err != nil {
			t.Errorf("pruned %d, %v", n, err)
		}
	})
}

func FuzzDecode(f *testing.F) {
	raw, _ := proto.Marshal(&tracepb.TracesData{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{Name: "x"}}}}}}})
	f.Add(raw, false)
	f.Add([]byte(payload(span("eee19b7ec3c1b174", "chat", text("gen_ai.operation.name", "chat")))), true)
	f.Fuzz(func(_ *testing.T, body []byte, isJSON bool) {
		h := http.Header{}
		if isJSON {
			h = jsonHeader
		}
		if data, err := Decode(h, bytes.NewReader(body), 1<<20); err == nil {
			Convert(data)
		}
	})
}
