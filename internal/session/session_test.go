package session

import (
	"strings"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

func record(t *testing.T, db *store.DB, s *Session, d Delta, spans ...trace.Span) {
	t.Helper()
	if err := db.Tx(t.Context(), func(tx *store.Tx) error { return Record(t.Context(), tx, s, d, spans...) }); err != nil {
		t.Fatal(err)
	}
}

func TestRecordAddsUp(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		s := New("agt_1", "ext")
		s.Task, s.ModelID = "writing", "a/m"
		d := Delta{Steps: 1, Errors: 1, Tokens: llm.Tokens{In: 100, Cached: 40, Out: 10}, TokensSaved: 5, CostUSD: 0.5, SavedUSD: 0.1}
		record(t, db, s, d, trace.Span{TraceID: "t", SpanID: "1", SessionID: s.ID})
		s.Untrusted = true
		record(t, db, s, d)
		s.Untrusted = false
		record(t, db, s, d)
		got, err := Get(t.Context(), db, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Steps != 3 || got.TokensIn != 300 || got.TokensCached != 120 || got.CostUSD != 1.5 || got.Errors != 3 || !got.Untrusted {
			t.Errorf("got %+v", got)
		}
		type usage struct {
			Calls int64   `db:"calls"`
			Cost  float64 `db:"cost_usd"`
		}
		u, err := store.Get[usage](t.Context(), db, `SELECT calls, cost_usd FROM usage_daily`)
		if err != nil || u.Calls != 3 || u.Cost != 1.5 {
			t.Errorf("got %+v, %v", u, err)
		}
	})
}

func TestFindTellsParallelSessionsApart(t *testing.T) {
	db := storetest.Open(t)
	first, second := New("agt_1", "same opening"), New("agt_1", "same opening")
	first.State.V.Last, second.State.V.Last = "answer 1", "answer 2"
	record(t, db, first, Delta{})
	time.Sleep(2 * time.Millisecond)
	record(t, db, second, Delta{})
	for last, want := range map[string]string{"answer 1": first.ID, "answer 2": second.ID, "": second.ID, "other": second.ID} {
		got, err := Find(t.Context(), db, "agt_1", "same opening", last)
		if err != nil || got == nil || got.ID != want {
			t.Errorf("%q: got %v, %v", last, got, err)
		}
	}
	if got, err := Find(t.Context(), db, "agt_2", "same opening", ""); got != nil || err != nil {
		t.Errorf("sessions belong to one agent, got %v, %v", got, err)
	}
}

func TestFindByAnyName(t *testing.T) {
	db := storetest.Open(t)
	long := strings.Repeat("x", 5000)
	s, odd := New("agt_1", long), New("agt_1", "ses_named_like_an_id")
	record(t, db, s, Delta{})
	record(t, db, odd, Delta{})
	for name, want := range map[string]string{long: s.ID, s.ID: s.ID, odd.ExternalID: odd.ID, odd.ID: odd.ID} {
		if got, err := Find(t.Context(), db, "agt_1", name, ""); err != nil || got == nil || got.ID != want {
			t.Errorf("%.30s: got %v, %v", name, got, err)
		}
		if got, err := Find(t.Context(), db, "agt_2", name, ""); got != nil || err != nil {
			t.Errorf("%.30s: another agent got %v, %v", name, got, err)
		}
	}
}

func TestAnswerIsRecognisedAfterReformatting(t *testing.T) {
	answer := func(text, arguments string) *llm.Message {
		return &llm.Message{Role: llm.Assistant, Content: llm.TextContent(text), ToolCalls: []llm.ToolCall{{ID: "c", Function: llm.FunctionCall{Name: "f", Arguments: arguments}}}}
	}
	first := AnswerDigest(answer("Let me look.\n", `{"b":1,"a":"x"}`))
	if first != AnswerDigest(answer("Let me look.", `{"a": "x", "b": 1}`)) {
		t.Error("the same answer in another format must be recognised")
	}
	if first == AnswerDigest(answer("Let me look.", `{"a": "y", "b": 1}`)) {
		t.Error("another answer must not be mistaken for it")
	}
}

func TestToolCallsFindTheirSession(t *testing.T) {
	db := storetest.Open(t)
	a, b := New("agt_1", "a"), New("agt_1", "b")
	a.State.V.Calls = []string{CallDigest("crm__get", `{"id": 7, "full": true}`)}
	record(t, db, a, Delta{})
	time.Sleep(2 * time.Millisecond)
	record(t, db, b, Delta{})
	got, err := OfCall(t.Context(), db, "agt_1", CallDigest("crm__get", `{"full":true,"id":7}`))
	if err != nil || got == nil || got.ID != a.ID {
		t.Errorf("got %v, %v, want the session whose model asked for the call", got, err)
	}
	if got, _ := OfCall(t.Context(), db, "agt_1", "unknown"); got == nil || got.ID != b.ID {
		t.Errorf("got %v, want the latest session", got)
	}
	if got, _ := OfCall(t.Context(), db, "agt_9", "unknown"); got != nil {
		t.Errorf("got %v for an agent without sessions", got)
	}
}

func TestListByModel(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		for _, id := range []string{"alibaba/qwen3.6-27b", "Acme/Own_Model"} {
			s := New("agt_1", id)
			s.ModelID = id
			record(t, db, s, Delta{})
		}
		for part, want := range map[string]int{"": 2, "qwen3.6": 1, "QWEN": 1, "own_model": 1, "w_n": 0, "%": 0, `\`: 0} {
			if got, err := List(t.Context(), db, Filter{Model: part}); err != nil || len(got) != want {
				t.Errorf("%q finds %d sessions, want %d (%v)", part, len(got), want, err)
			}
		}
	})
}

func TestIngest(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		resolve := Resolver{
			Agent: func(name string) (string, string) { return "agt_" + name, "writing" },
			Model: func(name string) (string, func(llm.Tokens) float64) {
				return "lab/" + name, func(u llm.Tokens) float64 { return float64(u.In) / 1000 }
			},
		}
		span := func(trace_, id, kind string) trace.Received {
			return trace.Received{Span: trace.Span{TraceID: trace_, SpanID: id, Kind: kind, Source: trace.OTLP, Status: trace.OK, StartedAt: store.Now(), TokensIn: 1000}, Agent: "bot", Conversation: "c", Model: "m"}
		}
		batch := []trace.Received{span("t1", "1", trace.Model), span("t1", "2", trace.Tool), span("t2", "3", trace.Model)}
		for range 2 { // exporters repeat a batch when a connection breaks
			if err := Ingest(t.Context(), db, batch, resolve); err != nil {
				t.Fatal(err)
			}
		}
		sessions, err := List(t.Context(), db, Filter{AgentID: "agt_bot"})
		if err != nil || len(sessions) != 1 || sessions[0].Steps != 2 || sessions[0].CostUSD != 2 || sessions[0].ModelID != "lab/m" || sessions[0].Task != "writing" {
			t.Fatalf("got %+v, %v", sessions, err)
		}
		// A trace that also went through the gateway is not counted again.
		s := New("agt_bot", "gateway session")
		record(t, db, s, Delta{Steps: 1}, trace.Span{TraceID: "t3", SpanID: "g", SessionID: s.ID, Source: trace.Gateway, StartedAt: store.Now()})
		if err := Ingest(t.Context(), db, []trace.Received{span("t3", "4", trace.Model)}, resolve); err != nil {
			t.Fatal(err)
		}
		if got, _ := Get(t.Context(), db, s.ID); got.Steps != 1 || got.TokensIn != 0 {
			t.Errorf("got %+v", got)
		}
		if spans, _ := trace.OfSession(t.Context(), db, s.ID); len(spans) != 2 {
			t.Errorf("got %d spans, want the gateway's and the agent's", len(spans))
		}
	})
}
