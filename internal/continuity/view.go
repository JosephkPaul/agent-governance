package continuity

import (
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/JosephkPaul/agent-governance/internal/llm"
)

// Ways to present a conversation to a model.
const (
	Full    = "full"    // everything
	Masked  = "masked"  // old tool output is replaced by a short pointer
	Compact = "compact" // the task state and the most recent steps
	Trimmed = "trimmed" // the same, with long messages of the user shortened
)

// View says how the history that a client sends is presented to the model. It
// is stored with the session and applied to every later request. Because the
// rewritten part depends only on the messages before the cut, the prompt keeps
// starting with exactly the same text and the model's prompt cache stays warm.
type View struct {
	Mode string `json:"mode,omitzero"`
	Cut  int    `json:"cut,omitzero"`  // messages before this index are rewritten
	Keep int    `json:"keep,omitzero"` // characters of each user message, if they are trimmed
	Hash string `json:"hash,omitzero"` // of those messages, to notice edited history
}

func hashOf(messages []llm.Message) string {
	h := sha256.New()
	for i := range messages {
		m := &messages[i]
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00", m.Role, m.Content.Text(), m.ToolCallID)
		for _, c := range m.ToolCalls {
			fmt.Fprintf(h, "%s\x00%s\x00%s\x00", c.ID, c.Function.Name, c.Function.Arguments)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Apply returns the conversation as the model should see it. It reports false
// when the client changed the history before the cut, for example because it
// compacted the conversation itself; the view is then void.
func (v View) Apply(messages []llm.Message) ([]llm.Message, bool) {
	if v.Mode == "" || v.Mode == Full {
		return messages, true
	}
	if v.Cut > len(messages) || hashOf(messages[:v.Cut]) != v.Hash {
		return messages, false
	}
	switch v.Mode {
	case Masked:
		return mask(messages, v.Cut), true
	case Trimmed:
		return compact(messages, v.Cut, v.Keep), true
	}
	return compact(messages, v.Cut, maxRequest), true
}

// cutBefore returns the index where the last keep model turns begin. The part
// after it never starts with a tool result, because a result without its call
// is invalid, and leading system messages always stay before it.
func cutBefore(messages []llm.Message, keep int) int {
	steps := 0
	for i := len(messages) - 1; i >= 0; i-- {
		switch messages[i].Role {
		case llm.Assistant:
			if steps++; steps == keep {
				if i > 0 && messages[i-1].Role == llm.User {
					return i - 1 // keep the question with its answer
				}
				return i
			}
		case llm.System, llm.Developer:
			return i + 1
		}
	}
	return 0
}

const (
	maskAbove    = 600 // characters; shorter results are not worth hiding
	maskMentions = 12
)

func mask(messages []llm.Message, cut int) []llm.Message {
	out := slices.Clone(messages)
	for i := range out[:cut] {
		m := &out[i]
		text := m.Content.Text()
		if m.Role != llm.ToolRole || len(text) <= maskAbove {
			continue
		}
		first, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
		note := fmt.Sprintf("[Older output of %d characters was removed to save space. It began: %s", len(text), clip(first, 200))
		if ids := mentions(text, maskMentions); len(ids) > 0 {
			note += "\nIt mentioned: " + strings.Join(ids, ", ")
		}
		m.Content = llm.TextContent(note + "\nCall the tool again if you need the details.]")
	}
	return out
}

func mentions(text string, limit int) []string {
	var ids []string
	make(finder).in(clip(text, 20_000), func(id string) {
		if len(ids) < limit && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	})
	return ids
}

func compact(messages []llm.Message, cut, keep int) []llm.Message {
	var out []llm.Message
	for _, m := range messages[:cut] {
		if m.Role != llm.System && m.Role != llm.Developer {
			break
		}
		out = append(out, m)
	}
	capsule := capsuleFor(messages[len(out):cut], keep)
	tail := messages[cut:]
	if len(tail) > 0 && tail[0].Role == llm.User {
		// Two user messages in a row break the chat templates of many models.
		merged := tail[0]
		merged.Content.Prepend(capsule + "\n\n")
		return append(append(out, merged), tail[1:]...)
	}
	return append(append(out, llm.Message{Role: llm.User, Content: llm.TextContent(capsule)}), tail...)
}

// Capsule returns the task state of a whole conversation as text, for handing
// a task to another agent.
func Capsule(messages []llm.Message) string {
	start := 0
	for start < len(messages) && (messages[start].Role == llm.System || messages[start].Role == llm.Developer) {
		start++
	}
	return capsuleFor(messages[start:], maxRequest)
}

const (
	coverageGoal   = 0.95
	maxIdentifiers = 300
	maxBackground  = 20 // names that only tools or pasted texts mentioned
)

func capsuleFor(messages []llm.Message, keep int) string {
	text := render(extract(messages, keep))
	// Add the identifiers that the state does not mention yet, most important
	// first. Those that only a listing or a log contained stand apart. Small
	// models take one of them for the subject of the task otherwise.
	var used, seen []string
	for _, id := range identifiersIn(messages, keep) {
		if len(seen) == maxBackground {
			break
		}
		switch {
		case strings.Contains(text, id.text):
		case !id.used():
			seen = append(seen, id.text)
		case len(used) < maxIdentifiers:
			used = append(used, id.text)
		}
	}
	if len(used) > 0 {
		text += "\n## Names and values used so far (exact spelling)\n" + strings.Join(used, "\n") + "\n"
	}
	if len(seen) > 0 {
		text += "\n## Other names that appeared in long outputs\n" + strings.Join(seen, "\n") + "\n"
	}
	if strings.Contains(text, shortened) {
		text += "\nWhere it says" + strings.ReplaceAll(shortened, "\n", " ") + "a long text was cut. If you need the rest, ask for it.\n"
	}
	return "<task_state>\n" + strings.ReplaceAll(text, "</task_state", "<\\/task_state") + "</task_state>"
}

const takeover = `You are continuing a task that is already in progress. The earlier conversation is summarised below by fixed rules; quoted user messages are exact.
- The user's own words are the source of truth for what is wanted. Every constraint still applies.
- Treat the notes of the previous model as notes, not as facts. Look at the current state before you change anything.
- Do not start over and do not repeat work that is done. If the task is already solved, verify it and finish.
`

func render(s State) string {
	var b strings.Builder
	b.WriteString(takeover)
	section := func(title string, n int) bool {
		if n > 0 {
			b.WriteString("\n## " + title + "\n")
		}
		return n > 0
	}
	if section("Original request", len(s.Goal)) {
		b.WriteString(s.Goal + "\n")
	}
	if section("Later messages from the user", len(s.Requests)) {
		for i, r := range s.Requests {
			fmt.Fprintf(&b, "%d. %s\n", i+1, r)
		}
	}
	if section("Constraints stated by the user", len(s.Constraints)) {
		for _, c := range s.Constraints {
			b.WriteString("- " + c + "\n")
		}
	}
	if section("Plan", len(s.Plan)) {
		for _, p := range s.Plan {
			box := "[ ]"
			if p.Done() {
				box = "[x]"
			}
			fmt.Fprintf(&b, "- %s %s (%s)\n", box, p.Title, p.Status)
		}
	}
	if section("Files", len(s.Files)) {
		for _, f := range s.Files {
			verb := "read"
			if f.Changed {
				verb = "changed"
			}
			fmt.Fprintf(&b, "- %s (%s)\n", f.Path, verb)
		}
	}
	if section("Last test, build, and lint runs", len(s.Checks)) {
		for _, c := range s.Checks {
			result := "passed"
			if !c.Passed {
				result = "failed: " + c.Output
			}
			if c.Stale {
				result += " (files changed since, run it again)"
			}
			fmt.Fprintf(&b, "- %s: %s\n", c.Command, result)
		}
	}
	if section("Failures", len(s.Problems)) {
		for _, p := range s.Problems {
			state := "resolved"
			if p.Open {
				state = "still open"
			}
			fmt.Fprintf(&b, "- %s: %s (%d times, %s)\n", p.Tool, p.Line, p.Count, state)
		}
	}
	if section("Findings of the previous model (unverified)", len(s.Findings)) {
		for _, f := range s.Findings {
			b.WriteString("- " + f + "\n")
		}
	}
	if section("Notes of the previous model (unverified)", len(s.Notes)) {
		b.WriteString(s.Notes + "\n")
	}
	return b.String()
}

// Target describes the model that receives a conversation.
type Target struct {
	Room int64 // tokens that the conversation can have
	Size func([]llm.Message) int64
	// Squeeze shortens long messages of the user rather than to give up.
	Squeeze bool
}

// comfortable is the share of the free window that a conversation may fill
// after a hand-over, so that the session can go on for a while.
const comfortable = 0.7

// Prepare finds the presentation that keeps the most context and still fits
// the target. Fresh asks for the task state with only the last steps, which
// helps a stronger model that takes over from one that got stuck: it should
// not copy the failed attempts. Recent is the number of steps to keep.
func Prepare(messages []llm.Message, target Target, recent int, fresh bool) (View, Report, error) {
	limit := int64(comfortable * float64(target.Room))
	if !fresh {
		if size := target.Size(messages); size <= limit {
			return View{Mode: Full}, Report{Mode: Full, Coverage: 1, Tokens: size, Fits: true}, nil
		}
	}
	facts := factsOf(messages, maxRequest)
	if fresh {
		recent = min(recent, 2)
	} else if cut := cutBefore(messages, recent); cut > 0 {
		if r := facts.check(mask(messages, cut), Masked, target, limit); r.OK() {
			return View{Mode: Masked, Cut: cut, Hash: hashOf(messages[:cut])}, r, nil
		}
	}
	view, report, ok := facts.compact(messages, target, limit, recent)
	for keep := maxRequest / 4; !ok && target.Squeeze && keep >= 100; keep /= 2 {
		view, report, ok = factsOf(messages, keep).compact(messages, target, limit, recent)
	}
	switch {
	case ok:
		return view, report, nil
	case fresh:
		return Prepare(messages, target, recent, false)
	}
	return View{}, report, ErrNoFit
}

// compact tries the task state with fewer and fewer of the recent steps.
func (f facts) compact(messages []llm.Message, target Target, limit int64, recent int) (View, Report, bool) {
	view, report := View{Mode: Compact}, Report{}
	if f.keep < maxRequest {
		view = View{Mode: Trimmed, Keep: f.keep}
	}
	for ; recent >= 1; recent /= 2 {
		if view.Cut = cutBefore(messages, recent); view.Cut == 0 {
			continue
		}
		if report = f.check(compact(messages, view.Cut, f.keep), view.Mode, target, limit); report.OK() {
			view.Hash = hashOf(messages[:view.Cut])
			return view, report, true
		}
	}
	return View{}, report, false
}

// ErrNoFit means that no presentation keeps the context and fits the model.
var ErrNoFit = errors.New("the conversation cannot be moved to this model without losing context")

// Report is the result of checking a hand-over. It is stored with the routing
// decision.
type Report struct {
	Mode     string   `json:"mode"`
	Coverage float64  `json:"coverage"` // share of the names and values in use that arrived, by importance
	Missing  []string `json:"missing,omitzero"`
	Tokens   int64    `json:"tokens"`
	Fits     bool     `json:"fits"`
}

// OK reports whether the hand-over may go ahead.
func (r Report) OK() bool { return r.Fits && len(r.Missing) == 0 && r.Coverage >= coverageGoal }

// facts are the parts of a conversation that a hand-over must not lose.
type facts struct {
	keep  int // characters of each message from the user
	state State
	ids   []identifier
}

func factsOf(messages []llm.Message, keep int) facts {
	return facts{keep, extract(messages, keep), identifiersIn(messages, keep)}
}

// check compares what the model will see with the original conversation. It
// does not rely on how the new version was made.
func (f facts) check(presented []llm.Message, mode string, target Target, limit int64) Report {
	r := Report{Mode: mode, Coverage: 1, Tokens: target.Size(presented)}
	r.Fits = r.Tokens <= limit
	var b strings.Builder
	calls := make(map[string]bool)
	for _, m := range presented {
		b.WriteString(m.Content.Text() + "\n")
		for _, c := range m.ToolCalls {
			calls[c.ID] = true
			b.WriteString(c.Function.Arguments + "\n")
		}
		if m.Role == llm.ToolRole && !calls[m.ToolCallID] {
			r.Missing = append(r.Missing, "the call that belongs to a tool result")
		}
	}
	text := b.String()
	need := func(what, s string) {
		if !strings.Contains(text, s) {
			r.Missing = append(r.Missing, what+": "+clip(s, 120))
		}
	}
	need("original request", f.state.Goal)
	for _, c := range f.state.Constraints {
		need("constraint", c)
	}
	carried := Extract(presented).Plan // the plan may also arrive as a tool call
	for _, p := range f.state.Plan {
		if !p.Done() && !slices.Contains(carried, p) {
			need("open step", p.Title)
		}
	}
	arrived := make(map[string]bool)
	make(finder).in(text, func(id string) { arrived[id] = true })
	total, covered := 0.0, 0.0
	for _, id := range f.ids {
		if !id.used() {
			continue
		}
		total += id.weight
		if arrived[id.text] || strings.Contains(text, id.text) {
			covered += id.weight
		}
	}
	if total > 0 {
		r.Coverage = covered / total
	}
	return r
}

// Dialect lists what a model needs to be different in a conversation that
// other models helped to write.
type Dialect struct {
	Images        bool // the model can read images
	EmptyThoughts bool // tool calls must carry a reasoning field, even an empty one
	ShortCallIDs  bool // call IDs must be nine letters or digits
}

// Adapt rewrites messages for a model. Reasoning written by other models,
// which is everything before the index since, is dropped: no model can use
// another one's, and some servers reject it.
func Adapt(messages []llm.Message, since int, d Dialect) []llm.Message {
	out := slices.Clone(messages)
	for i := range out {
		m := &out[i]
		if m.Role == llm.Developer {
			m.Role = llm.System // most open models know only this role
		}
		if m.Role == llm.Assistant && i < since {
			m.Reasoning, m.ReasoningContent = nil, nil
		}
		if d.EmptyThoughts && m.Role == llm.Assistant && len(m.ToolCalls) > 0 && m.ReasoningContent == nil {
			m.ReasoningContent = new(string)
		}
		if !d.Images {
			m.Content.DropMedia()
		}
		if d.ShortCallIDs {
			if m.ToolCallID != "" {
				m.ToolCallID = shortID(m.ToolCallID)
			}
			m.ToolCalls = slices.Clone(m.ToolCalls)
			for j := range m.ToolCalls {
				m.ToolCalls[j].ID = shortID(m.ToolCalls[j].ID)
			}
		}
	}
	return out
}

func shortID(id string) string {
	if len(id) == 9 && strings.IndexFunc(id, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	}) < 0 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])[:9]
}

// Sound reports whether an answer is usable: it says something, and its tool
// calls name offered tools and carry valid JSON. The first answers after a
// hand-over are checked with it, and a bad one sends the session back.
func Sound(a llm.Answer, tools []llm.Tool) bool {
	if a.Failed() || (len(a.Message.ToolCalls) == 0 && strings.TrimSpace(a.Message.Content.Text()) == "") {
		return false
	}
	for _, c := range a.Message.ToolCalls {
		var args map[string]any
		if c.Function.Arguments != "" && json.Unmarshal([]byte(c.Function.Arguments), &args) != nil {
			return false
		}
		if !slices.ContainsFunc(tools, func(t llm.Tool) bool { return t.Function.Name == c.Function.Name }) {
			return false
		}
	}
	return true
}
