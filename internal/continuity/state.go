// Package continuity keeps a task's context intact when its session moves to
// another model or outgrows the context window.
//
// Everything here is computed from the conversation by fixed rules, without
// asking a model for a summary. Studies of summarised hand-overs find that the
// constraints a user stated once are the first thing a summary loses, so user
// messages, constraints, open steps, and identifiers are carried over
// verbatim, and Prepare checks that they arrived.
package continuity

import (
	"cmp"
	json "encoding/json/v2"
	"regexp"
	"slices"
	"strings"

	"github.com/JosephkPaul/agent-governance/internal/llm"
)

// State is what a model needs to know to continue a task.
type State struct {
	Goal        string    `json:"goal"`        // the first request, verbatim
	Requests    []string  `json:"requests"`    // later user messages, verbatim
	Constraints []string  `json:"constraints"` // sentences of the user that limit how the task may be done
	Plan        []Step    `json:"plan"`        // the agent's latest to-do list
	Files       []File    `json:"files"`       // files the agent touched
	Checks      []Check   `json:"checks"`      // the last run of each test, build, or lint command
	Problems    []Problem `json:"problems"`    // failures, with how often they occurred
	Findings    []string  `json:"findings"`    // sentences of the agent about causes, results, and decisions
	Notes       string    `json:"notes"`       // last statement of the model that worked on the task
	Steps       int       `json:"steps"`       // model turns so far
	Tools       []string  `json:"tools_used"`  // tools called so far
}

// Step is one entry of a to-do list.
type Step struct {
	Title  string `json:"title"`
	Status string `json:"status"`
}

// Done reports whether nothing is left to do for the step.
func (s Step) Done() bool {
	switch strings.ToLower(s.Status) {
	case "done", "completed", "complete", "cancelled", "canceled", "skipped", "x":
		return true
	}
	return false
}

// File is a file named in a tool call.
type File struct {
	Path    string `json:"path"`
	Changed bool   `json:"changed"`
}

// Check is a test, build, or lint command.
type Check struct {
	Command string `json:"command"`
	Passed  bool   `json:"passed"`
	Stale   bool   `json:"stale"` // files changed after it ran
	Output  string `json:"output,omitzero"`
}

// Problem is a failure reported by a tool.
type Problem struct {
	Tool  string `json:"tool"`
	Line  string `json:"line"`
	Count int    `json:"count"`
	Open  bool   `json:"open"` // the same call has not succeeded since
}

const (
	maxRequest  = 4_000 // characters; the first request keeps three times as many
	maxRequests = 40
	maxSentence = 400
	maxNotes    = 2_000 // characters, for the notes and again for the findings
	maxItems    = 40
)

// Extract computes the state of a conversation.
func Extract(messages []llm.Message) State { return extract(messages, maxRequest) }

// extract keeps the given number of characters of each message from the user.
func extract(messages []llm.Message, keep int) State {
	s := State{Requests: []string{}, Constraints: []string{}, Plan: []Step{}, Files: []File{}, Checks: []Check{}, Problems: []Problem{}, Findings: []string{}, Tools: []string{}}
	notes := min(maxNotes, 4*keep)
	calls := make(map[string]llm.FunctionCall)
	var failures []*trouble
	for _, m := range messages {
		text := m.Content.Text()
		switch m.Role {
		case llm.User:
			s.addRequest(text, keep)
		case llm.Assistant:
			s.Steps++
			if strings.TrimSpace(text) != "" {
				s.Notes = clip(text, notes)
				s.addFindings(text)
				if plan := checkboxes(text); len(plan) > 0 {
					s.Plan = plan
				}
			}
			for _, c := range m.ToolCalls {
				calls[c.ID] = c.Function
				s.addCall(c.Function)
			}
		case llm.ToolRole:
			failures = s.addResult(failures, calls[m.ToolCallID], text)
		}
	}
	for _, t := range failures {
		s.Problems = append(s.Problems, t.Problem)
	}
	if len(s.Problems) > maxItems {
		s.Problems = s.Problems[len(s.Problems)-maxItems:]
	}
	// The notes repeat the last of them, and the newest matter most.
	s.Findings = slices.DeleteFunc(s.Findings, func(f string) bool { return strings.Contains(s.Notes, f) })
	for i := len(s.Findings) - 1; i >= 0; i-- {
		if notes -= len(s.Findings[i]); notes < 0 {
			s.Findings = s.Findings[i+1:]
			break
		}
	}
	return s
}

func (s *State) addRequest(text string, keep int) {
	if strings.TrimSpace(text) == "" {
		return
	}
	for _, c := range constraints(text) {
		if !slices.Contains(s.Constraints, c) {
			s.Constraints = append(s.Constraints, c)
		}
	}
	if len(s.Constraints) > maxItems {
		s.Constraints = s.Constraints[len(s.Constraints)-maxItems:]
	}
	if s.Goal == "" {
		s.Goal = clip(text, 3*keep)
		return
	}
	s.Requests = append(s.Requests, clip(text, keep))
	if len(s.Requests) > maxRequests {
		s.Requests = s.Requests[1:]
	}
}

var (
	sentenceRE   = regexp.MustCompile(`[^\n.!?;]+(?:[.!?;](?:\S[^\n.!?;]*)?)*`)
	constraintRE = regexp.MustCompile(`(?i)\b(?:must|must not|mustn't|never|do not|don't|cannot|can't|always|only|without|avoid|required?|requires|at most|at least|no more than|not allowed|forbidden|make sure|ensure|keep|except|unless|before|by (?:monday|tuesday|wednesday|thursday|friday|saturday|sunday|tomorrow|tonight|\d))\b`)
)

// constraints returns the sentences of a user message that restrict the work.
func constraints(text string) []string {
	return slices.DeleteFunc(sentences(text), func(s string) bool { return !constraintRE.MatchString(s) })
}

// sentences returns the sentences of a text that are not too long to quote.
func sentences(text string) []string {
	var out []string
	for _, sentence := range sentenceRE.FindAllString(text, -1) {
		sentence = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(sentence), "-*#> "))
		if n := len(sentence); n >= 8 && n <= maxSentence {
			out = append(out, sentence)
		}
	}
	return out
}

var (
	codeRE    = regexp.MustCompile("(?s)```.*?(?:```|$)")
	findingRE = regexp.MustCompile(`(?i)\b(?:cause[sd]?|because|due to|reason|turns out|found|discovered|confirmed|culprit|(?:bug|problem|issue|error|fix|solution) (?:is|was|lies|comes)|fail(?:s|ed|ing)?|broken|breaks|wrong|missing|fixed|solved|works|pass(?:es|ed)?|decided|chose|instead|expects?|requires?|must)\b`)
)

// addFindings keeps what the agent has understood so far. A model that takes
// over would have to find it out again.
func (s *State) addFindings(text string) {
	for _, sentence := range sentences(codeRE.ReplaceAllString(text, "\n")) {
		if findingRE.MatchString(sentence) {
			key := normalise(sentence)
			s.Findings = slices.DeleteFunc(s.Findings, func(f string) bool { return normalise(f) == key })
			s.Findings = append(s.Findings, sentence)
		}
	}
	if len(s.Findings) > maxItems {
		s.Findings = s.Findings[len(s.Findings)-maxItems:]
	}
}

var checkboxRE = regexp.MustCompile(`(?m)^\s*(?:[-*]|\d+[.)])\s+\[([ xX~-])\]\s+(.+)$`)

func checkboxes(text string) []Step {
	var plan []Step
	for _, m := range checkboxRE.FindAllStringSubmatch(text, maxItems) {
		status := "todo"
		switch m[1] {
		case "x", "X":
			status = "done"
		case "~", "-":
			status = "in_progress"
		}
		plan = append(plan, Step{Title: clip(strings.TrimSpace(m[2]), 300), Status: status})
	}
	return plan
}

var (
	planToolRE  = regexp.MustCompile(`(?i)todo|plan|task_?list`)
	writeToolRE = regexp.MustCompile(`(?i)write|edit|patch|replace|create|delete|remove|move|rename|insert|update`)
	checkRE     = regexp.MustCompile(`(?i)\b(?:pytest|jest|vitest|mocha|tox|ruff|eslint|tsc|mypy|golangci-lint|(?:go|npm|pnpm|yarn|bun|cargo|make|mvn|gradle|dotnet|bazel|just)\s+(?:run\s+)?(?:test|build|check|lint|vet|typecheck|verify)\S*)`)
)

// addCall records what a tool call reveals about plan, files, and progress.
func (s *State) addCall(call llm.FunctionCall) {
	if call.Name != "" && !slices.Contains(s.Tools, call.Name) && len(s.Tools) < maxItems {
		s.Tools = append(s.Tools, call.Name)
	}
	var args map[string]any
	if json.Unmarshal([]byte(call.Arguments), &args) != nil {
		return
	}
	if planToolRE.MatchString(call.Name) {
		if plan := planFrom(args); len(plan) > 0 {
			s.Plan = plan
		}
	}
	for _, key := range []string{"path", "file_path", "filepath", "filename", "file", "target_file", "notebook_path"} {
		path, ok := args[key].(string)
		if !ok || path == "" || len(path) > 500 {
			continue
		}
		changed := writeToolRE.MatchString(call.Name)
		if changed {
			for i := range s.Checks {
				s.Checks[i].Stale = true
			}
		}
		if i := slices.IndexFunc(s.Files, func(f File) bool { return f.Path == path }); i >= 0 {
			changed = changed || s.Files[i].Changed
			s.Files = slices.Delete(s.Files, i, i+1) // move to the end: most recent last
		}
		s.Files = append(s.Files, File{path, changed})
		if len(s.Files) > maxItems {
			// Forget a file that was only read before one that was changed.
			i := max(slices.IndexFunc(s.Files, func(f File) bool { return !f.Changed }), 0)
			s.Files = slices.Delete(s.Files, i, i+1)
		}
		return
	}
}

// planFrom finds a list of {title, status} objects in the arguments of a
// planning tool, whatever the tool calls its fields.
func planFrom(args map[string]any) []Step {
	for _, v := range args {
		list, ok := v.([]any)
		if !ok {
			continue
		}
		var plan []Step
		for _, item := range list {
			fields, ok := item.(map[string]any)
			if !ok {
				break
			}
			var step Step
			for _, key := range []string{"content", "title", "step", "task", "description", "text", "name"} {
				if t, ok := fields[key].(string); ok && t != "" {
					step.Title = clip(t, 300)
					break
				}
			}
			step.Status, _ = fields["status"].(string)
			if step.Title != "" && len(plan) < maxItems {
				plan = append(plan, step)
			}
		}
		if len(plan) > 0 {
			return plan
		}
	}
	return nil
}

// trouble is a problem with the call that caused it and a key that is equal
// for failures that differ only in line numbers and the like.
type trouble struct {
	Problem
	call, key string
}

// addResult records whether a call worked.
func (s *State) addResult(list []*trouble, call llm.FunctionCall, result string) []*trouble {
	line, failed := failure(call.Name, result)
	command := commandOf(call)
	if checkRE.MatchString(command) {
		check := Check{Command: clip(command, 300), Passed: !failed}
		if failed {
			check.Output = clip(line, 400)
		}
		s.Checks = slices.DeleteFunc(s.Checks, func(c Check) bool { return c.Command == check.Command })
		s.Checks = append(s.Checks, check)
		if len(s.Checks) > 10 {
			s.Checks = s.Checks[1:]
		}
	}
	id := call.Name + " " + call.Arguments
	if !failed {
		for _, t := range list {
			if t.call == id {
				t.Open = false
			}
		}
		return list
	}
	key := call.Name + " " + normalise(line)
	for _, t := range list {
		if t.key == key {
			t.Count++
			t.Open, t.call = true, id
			return list
		}
	}
	return append(list, &trouble{Problem{Tool: call.Name, Line: clip(line, 400), Count: 1, Open: true}, id, key})
}

func commandOf(call llm.FunctionCall) string {
	var args map[string]any
	if json.Unmarshal([]byte(call.Arguments), &args) != nil {
		return ""
	}
	for _, key := range []string{"command", "cmd", "script"} {
		switch v := args[key].(type) {
		case string:
			return v
		case []any:
			var parts []string
			for _, p := range v {
				if t, ok := p.(string); ok {
					parts = append(parts, t)
				}
			}
			return strings.Join(parts, " ")
		}
	}
	return ""
}

var (
	exitRE    = regexp.MustCompile(`(?i)exit(?:ed)?[ _]?(?:with )?(?:code|status)["']?\s*[:=]?\s*(\d+)`)
	failureRE = regexp.MustCompile(`(?i)traceback \(most recent|(?:error|exception)\b[:!]|\b(?:fatal|panic)\b[:!]|segmentation fault|command not found|no such file|permission denied|connection refused|(?-i:\bFAIL(?:ED)?\b)|\b[1-9]\d* (?:failed|failing|errors?)\b|is_?error["']?\s*[:=]\s*true|npm ERR!`)
	lookupRE  = regexp.MustCompile(`(?i)read|get|search|list|grep|find|fetch|view|open|query`)
	// Most output contains none of these, which is quicker to find out.
	failureWords = []string{"error", "exception", "traceback", "fatal", "panic", "fault", "not found", "no such file", "denied", "refused", "fail", "npm err"}
)

// failure returns the first line that says a tool call went wrong.
func failure(tool, result string) (string, bool) {
	text := clip(result, 20_000)
	if lookupRE.MatchString(tool) {
		// What a tool looked up may well be about errors. Its own come first.
		text, _, _ = strings.Cut(strings.TrimSpace(clip(text, 1_000)), "\n")
	}
	lower := strings.ToLower(text)
	line := ""
	if slices.ContainsFunc(failureWords, func(w string) bool { return strings.Contains(lower, w) }) {
		if at := failureRE.FindStringIndex(text); at != nil {
			start := strings.LastIndexByte(text[:at[0]], '\n') + 1
			line, _, _ = strings.Cut(text[start:], "\n")
			line = strings.TrimSpace(line)
		}
	}
	if strings.Contains(lower, "exit") {
		if m := exitRE.FindStringSubmatch(text); m != nil {
			// An exit code is the best evidence there is.
			return cmp.Or(line, m[0]), m[1] != "0"
		}
	}
	return line, line != ""
}

var volatileRE = regexp.MustCompile(`0x[0-9a-fA-F]+|\d+|/[^\s:'"]+`)

// normalise removes the parts of an error line that change between runs.
func normalise(line string) string { return volatileRE.ReplaceAllString(line, "#") }

// clip shortens a text by cutting out its middle, because the start says what
// it is about and the end says how it turned out.
func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	head := limit * 2 / 3
	return strings.ToValidUTF8(s[:head], "") + shortened + strings.ToValidUTF8(s[len(s)-(limit-head):], "")
}

const shortened = "\n[... shortened ...]\n"

// Stuck reports whether the agent keeps running into the same failure: three
// times or more within its last six steps, and not solved since.
func Stuck(messages []llm.Message) (string, bool) {
	from := cutBefore(messages, 6)
	s := Extract(messages[from:])
	for i := len(s.Problems) - 1; i >= 0; i-- {
		if p := s.Problems[i]; p.Open && p.Count >= 3 {
			return p.Line, true
		}
	}
	return "", false
}

// Repeats counts how many times in a row the agent has made exactly the same
// tool calls.
func Repeats(messages []llm.Message) int {
	count, last := 0, ""
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		switch {
		case m.Role == llm.User:
			return count
		case m.Role != llm.Assistant:
			continue
		case len(m.ToolCalls) == 0:
			return count
		}
		var b strings.Builder
		for _, c := range m.ToolCalls {
			b.WriteString(c.Function.Name + "\x00" + c.Function.Arguments + "\x01")
		}
		if last != "" && b.String() != last {
			return count
		}
		last = b.String()
		count++
	}
	return count
}
