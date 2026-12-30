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
)

// View says how the history that a client sends is presented to the model. It
// is stored with the session and applied to every later request. Because the
// rewritten part depends only on the messages before the cut, the prompt keeps
// starting with exactly the same text and the model's prompt cache stays warm.
type View struct {
	Mode string `json:"mode,omitzero"`
	Cut  int    `json:"cut,omitzero"`  // messages before this index are rewritten
	Hash string `json:"hash,omitzero"` // of those messages, to notice edited history
}

func newView(mode string, cut int, messages []llm.Message) View {
	return View{mode, cut, hashOf(messages[:cut])}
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
	if v.Mode == Masked {
		return mask(messages, v.Cut), true
	}
	return compact(messages, v.Cut), true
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

func compact(messages []llm.Message, cut int) []llm.Message {
	var out []llm.Message
	for _, m := range messages[:cut] {
		if m.Role != llm.System && m.Role != llm.Developer {
			break
		}
		out = append(out, m)
	}
	capsule := capsuleFor(messages[len(out):cut])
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
	return capsuleFor(messages[start:])
}

const (
	coverageGoal   = 0.95
	maxIdentifiers = 250
)

func capsuleFor(messages []llm.Message) string {
	text := render(Extract(messages))
	// Add the identifiers that the state does not mention yet, most important
	// first, until the goal is exceeded with some reserve.
	ids := identifiersIn(messages)
	total, covered := 0.0, 0.0
	var missing []identifier
	for _, id := range ids {
		total += id.weight
		if strings.Contains(text, id.text) {
			covered += id.weight
		} else {
			missing = append(missing, id)
		}
	}
	var add []string
	for _, id := range missing {
		if covered >= (coverageGoal+0.02)*total || len(add) == maxIdentifiers {
			break
		}
		covered += id.weight
		add = append(add, id.text)
	}
	if len(add) > 0 {
		text += "\n## Names and values used so far (exact spelling)\n" + strings.Join(add, "\n") + "\n"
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
	if section("Notes of the previous model (unverified)", len(s.Notes)) {
		b.WriteString(s.Notes + "\n")
	}
	return b.String()
}

// Target describes the model that receives a conversation.
type Target struct {
	Window int64 // context window in tokens
	Output int64 // tokens to keep free for the answer
	Size   func([]llm.Message) int64
}

// comfortable is the share of the free window that a conversation may fill
// after a hand-over, so that the session can go on for a while.
const comfortable = 0.7

// Prepare finds the presentation that keeps the most context and still fits
// the target. Fresh asks for the task state with only the last steps, which
// helps a stronger model that takes over from one that got stuck: it should
// not copy the failed attempts. Recent is the number of steps to keep.
func Prepare(messages []llm.Message, target Target, recent int, fresh bool) (View, Report, error) {
	limit := int64(comfortable * float64(target.Window-target.Output))
	if !fresh {
		if size := target.Size(messages); size <= limit {
			return View{Mode: Full}, Report{Mode: Full, Coverage: 1, Tokens: size, Fits: true}, nil
		}
	}
	facts := factsOf(messages)
	if fresh {
		recent = min(recent, 2)
	} else if cut := cutBefore(messages, recent); cut > 0 {
		if r := facts.check(mask(messages, cut), Masked, target, limit); r.OK() {
			return newView(Masked, cut, messages), r, nil
		}
	}
	var last Report
	for keep := recent; keep >= 1; keep /= 2 {
		cut := cutBefore(messages, keep)
		if cut == 0 {
			continue
		}
		out := compact(messages, cut)
		if last = facts.check(out, Compact, target, limit); last.OK() {
			return newView(Compact, cut, messages), last, nil
		}
	}
	if fresh {
		return Prepare(messages, target, recent, false)
	}
	return View{}, last, ErrNoFit
}

// ErrNoFit means that no presentation keeps the context and fits the model.
var ErrNoFit = errors.New("the conversation cannot be moved to this model without losing context")

// Report is the result of checking a hand-over. It is stored with the routing
// decision.
type Report struct {
	Mode     string   `json:"mode"`
	Coverage float64  `json:"coverage"` // share of names and values that arrived, by importance
	Missing  []string `json:"missing,omitzero"`
	Tokens   int64    `json:"tokens"`
	Fits     bool     `json:"fits"`
}

// OK reports whether the hand-over may go ahead.
func (r Report) OK() bool { return r.Fits && len(r.Missing) == 0 && r.Coverage >= coverageGoal }

// facts are the parts of a conversation that a hand-over must not lose.
type facts struct {
	state State
	ids   []identifier
}

func factsOf(messages []llm.Message) facts {
	return facts{Extract(messages), identifiersIn(messages)}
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
