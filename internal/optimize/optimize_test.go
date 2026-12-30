package optimize

import (
	"fmt"
	"strings"
	"testing"

	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/tokens"
)

var settings = config.Default().Tokens

func exchange(name, args, output string) []llm.Message {
	return []llm.Message{
		{Role: llm.User, Content: llm.TextContent("go")},
		{Role: llm.Assistant, ToolCalls: []llm.ToolCall{{ID: "1", Function: llm.FunctionCall{Name: name, Arguments: args}}}},
		{Role: llm.ToolRole, ToolCallID: "1", Content: llm.TextContent(output)},
	}
}

func shaped(name, args, output string) string {
	r := &llm.Request{Messages: exchange(name, args, output)}
	Request(r, settings)
	return r.Messages[2].Content.Text()
}

func TestJSONResultsLoseOnlyWhiteSpace(t *testing.T) {
	pretty := "{\n" + strings.Repeat("  \"key\": \"a  b\",\n", 20) + "  \"n\": 1.50\n}"
	got := shaped("list_orders", `{}`, pretty)
	if strings.Contains(got, "\n") || !strings.Contains(got, `"a  b"`) || !strings.HasSuffix(got, `"n":1.50}`) {
		t.Errorf("got %q", got)
	}
	if got := shaped("read_file", `{"path":"package.json"}`, pretty); got != pretty {
		t.Error("the content of a file must stay exactly as it is")
	}
	if broken := "{" + strings.Repeat(" ", 300) + "oops"; shaped("x", `{}`, broken) != broken {
		t.Error("text that only looks like JSON must stay")
	}
}

func TestShellOutput(t *testing.T) {
	var b strings.Builder
	b.WriteString("\x1b[32mStarting\x1b[0m\n 10%\r 50%\r100%\n")
	for i := range 30 {
		fmt.Fprintf(&b, "   Compiling crate%d v1.0\n", i)
	}
	b.WriteString("warning: unused variable\n" + strings.Repeat("waiting for lock\n", 12) + "test result: FAILED. 1 failed\n")
	got := shaped("bash", `{"command":"cargo test"}`, b.String())
	want := "Starting\n100%\n   Compiling crate0 v1.0\n[28 routine lines removed]\n   Compiling crate29 v1.0\nwarning: unused variable\nwaiting for lock\n[the line above repeats 11 more times]\ntest result: FAILED. 1 failed\n"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	if again := shaped("bash", `{"command":"cargo test"}`, b.String()); again != got {
		t.Error("the same input must always give the same output")
	}
}

func TestVeryLongResults(t *testing.T) {
	var b strings.Builder
	for i := range 40_000 {
		fmt.Fprintf(&b, "row %d of the table\n", i)
	}
	got := shaped("query", `{}`, b.String())
	if n := tokens.NewEstimator().Estimate("", tokens.Count(got), 0); n > int64(settings.MaxToolResult)+200 {
		t.Errorf("got about %d tokens, want at most %d", n, settings.MaxToolResult)
	}
	if !strings.HasPrefix(got, "row 0 ") || !strings.HasSuffix(got, "row 39999 of the table\n") || !strings.Contains(got, "Ask for less at once") {
		t.Error("the start, the end, and the advice must be there")
	}
}

func TestSavingsAndOrder(t *testing.T) {
	pretty := "[\n" + strings.Repeat("    1,\n", 200) + "    2\n]"
	messages := append(exchange("a", `{}`, pretty), exchange("b", `{}`, pretty)[1:]...)
	r := &llm.Request{Messages: messages, Tools: []llm.Tool{{Function: llm.Function{Name: "z"}}, {Function: llm.Function{Name: "a"}}}}
	saved := Request(r, settings)
	if saved.New != saved.Old || saved.New == (tokens.Counts{}) {
		t.Errorf("got %v for the new and %v for the old message", saved.New, saved.Old)
	}
	if r.Tools[0].Function.Name != "a" {
		t.Error("tools must be in a stable order")
	}
	if messages[2].Content.Text() != pretty {
		t.Error("the caller's messages must not change")
	}
}

func BenchmarkRequest(b *testing.B) {
	pretty := "[\n" + strings.Repeat("    {\"name\": \"value\", \"n\": 1},\n", 300) + "    2\n]"
	log := strings.Repeat("2026-12-30 10:00:00 INFO request handled in 12 ms\nother line\n", 150)
	var messages []llm.Message
	for range 20 {
		messages = append(messages, exchange("list", `{}`, pretty)...)
		messages = append(messages, exchange("bash", `{"command":"x"}`, log)...)
	}
	size := 0
	for i := range messages {
		size += len(messages[i].Content.Text())
	}
	b.SetBytes(int64(size))
	for b.Loop() {
		Request(&llm.Request{Messages: messages}, settings)
	}
}
