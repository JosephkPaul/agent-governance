// Package optimize makes requests smaller without losing information that the
// model needs.
//
// Every rule looks at one message at a time and always gives the same result.
// A message that was sent before is therefore sent again with the same bytes,
// and the model server can reuse its prompt cache. That is worth more than any
// compression: a cached token costs a fraction of a new one.
package optimize

import (
	"cmp"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/tokens"
)

// Saving is what the rules removed. New text would have been billed at the
// full input price, and text of earlier turns at the price for cached input.
type Saving struct{ New, Old tokens.Counts }

// Request applies the rules to a chat request. It replaces what it changes,
// so the message slices of the caller keep their content.
func Request(r *llm.Request, cfg config.Tokens) Saving {
	// Clients often build the tool list from a map. A list whose order changes
	// voids the prompt cache on every request.
	r.Tools = slices.Clone(r.Tools)
	slices.SortStableFunc(r.Tools, func(a, b llm.Tool) int { return cmp.Compare(a.Function.Name, b.Function.Name) })

	var saved Saving
	fresh := len(r.Messages) // index where the messages begin that no model has seen
	for fresh > 0 && r.Messages[fresh-1].Role != llm.Assistant {
		fresh--
	}
	calls := make(map[string]llm.FunctionCall)
	messages := slices.Clone(r.Messages)
	for i := range messages {
		m := &messages[i]
		for _, c := range m.ToolCalls {
			calls[c.ID] = c.Function
		}
		if m.Role != llm.ToolRole {
			continue
		}
		m.Content.MapText(func(text string) string {
			short := shape(calls[m.ToolCallID], text, cfg)
			if len(short) != len(text) {
				removed := tokens.Count(text).Sub(tokens.Count(short))
				if i >= fresh {
					saved.New = saved.New.Add(removed)
				} else {
					saved.Old = saved.Old.Add(removed)
				}
			}
			return short
		})
	}
	r.Messages = messages
	return saved
}

// source describes where a tool result came from.
type source struct{ file, shell bool }

var readerRE = regexp.MustCompile(`(?i)read|view|open|cat|show|get_?file|file_?content`)

func sourceOf(call llm.FunctionCall) source {
	var args map[string]jsontext.Value
	_ = json.Unmarshal([]byte(call.Arguments), &args)
	has := func(names ...string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return args[n].Kind() == '"' || args[n].Kind() == '[' })
	}
	return source{
		file:  readerRE.MatchString(call.Name) && has("path", "file_path", "filepath", "filename", "file", "target_file", "uri"),
		shell: has("command", "cmd", "script"),
	}
}

func shape(call llm.FunctionCall, text string, cfg config.Tokens) string {
	if len(text) < 200 {
		return text
	}
	// Edit tools look for the exact text of a file, so files stay untouched.
	if from := sourceOf(call); !from.file {
		short, isJSON := text, false
		if cfg.CompactJSON {
			short, isJSON = compactJSON(text)
		}
		if cfg.CollapseLogs && !isJSON {
			short = cleanOutput(short, from.shell)
		}
		text = short
	}
	if cfg.MaxToolResult > 0 {
		text = limit(text, int64(cfg.MaxToolResult))
	}
	return text
}

// compactJSON removes the white space between the values of a JSON text,
// which is a quarter of the tokens of an indented one.
func compactJSON(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed[:min(1, len(trimmed))] != "{" && trimmed[:min(1, len(trimmed))] != "[" {
		return text, false
	}
	v := jsontext.Value(trimmed)
	if v.Compact(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)) != nil {
		return text, false
	}
	return string(v), true
}

var (
	ansiRE = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)
	// routineRE matches progress lines of installers, compilers, and test
	// runners. They say that nothing went wrong.
	routineRE = regexp.MustCompile(`^\s*(?:\[\s*\d+(?:%|\s*/\s*\d+)\]|(?:Compiling|Checking|Downloading|Downloaded|Fetching|Fetched|Collecting|Installing|Unpacking|Preparing|Extracting|Pulling|Building|Linking|Resolving|Setting up|Selecting|Using cached|Requirement already satisfied|Receiving objects|Counting objects|Compressing objects|Get:\d+|Hit:\d+)\b|ok\s+\S|PASS(?:ED)?\b|--- PASS|=== (?:RUN|CONT|PAUSE|NAME)|[✓✔√]|\S+ PASSED\b|\.+$)`)
	troubleRE = regexp.MustCompile(`(?i)err|fail|warn|fatal|panic|denied|missing|not found|deprecat|vulnerab`)
)

const (
	repeats     = 3 // equal lines in a row worth collapsing
	routineRuns = 6 // routine lines in a row worth collapsing
)

// cleanOutput removes control sequences, overwritten progress bars, and runs
// of repeated lines. In the output of a shell command it also shortens runs of
// routine progress lines. Lines that mention trouble always stay.
func cleanOutput(text string, shell bool) string {
	if strings.IndexByte(text, 0x1b) >= 0 {
		text = ansiRE.ReplaceAllString(text, "")
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		// A terminal shows only what follows the last carriage return.
		line = strings.TrimSuffix(line, "\r")
		lines[i] = line[strings.LastIndexByte(line, '\r')+1:]
	}
	out := lines[:0:0]
	for i := 0; i < len(lines); {
		n := 1
		for i+n < len(lines) && lines[i+n] == lines[i] {
			n++
		}
		if n >= repeats && strings.TrimSpace(lines[i]) != "" {
			out = append(out, lines[i], fmt.Sprintf("[the line above repeats %d more times]", n-1))
			i += n
			continue
		}
		if shell {
			n = 0
			for i+n < len(lines) && routineRE.MatchString(lines[i+n]) && !troubleRE.MatchString(lines[i+n]) {
				n++
			}
			if n >= routineRuns {
				out = append(out, lines[i], fmt.Sprintf("[%d routine lines removed]", n-2), lines[i+n-1])
				i += n
				continue
			}
		}
		out = append(out, lines[i])
		i++
	}
	return strings.Join(out, "\n")
}

var static = tokens.NewEstimator()

// limit cuts the middle out of a very long result and tells the model how to
// get the rest. Without that advice models tend to repeat the same call.
func limit(text string, most int64) string {
	if int64(len(text)) <= most {
		return text // a token is at least one byte
	}
	size := static.Estimate("", tokens.Count(text), 0)
	if size <= most {
		return text
	}
	keep := int(int64(len(text)) * most / size)
	head, tail := text[:keep*3/5], text[len(text)-keep*2/5:]
	if i := strings.LastIndexByte(head, '\n'); i > len(head)/2 {
		head = head[:i]
	}
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i < len(tail)/2 {
		tail = tail[i+1:]
	}
	head, tail = strings.ToValidUTF8(head, ""), strings.ToValidUTF8(tail, "")
	return fmt.Sprintf("%s\n[%d of %d characters were left out here because the result is very long. Ask for less at once: filter it, select fields, or read a range of lines.]\n%s",
		head, len(text)-len(head)-len(tail), len(text), tail)
}
