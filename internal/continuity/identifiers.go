package continuity

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"github.com/JosephkPaul/agent-governance/internal/llm"
)

// identifierRE matches names that must be copied exactly: a model that has to
// guess a path, a ticket, or an amount makes mistakes.
var identifierRE = regexp.MustCompile(strings.Join([]string{
	`https?://[^\s"'<>)\]}\\]+`, // URLs
	`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`, // UUIDs
	`\b[\w.+-]+@[\w-]+\.[\w.-]+\b`,                        // email addresses
	`(?:[A-Za-z]:\\|\.{0,2}/)?(?:[\w.@-]+[/\\])+[\w.@-]+`, // paths
	`\b[\w-]+\.(?:go|py|js|ts|tsx|jsx|rs|java|c|h|cpp|cs|rb|php|sql|md|json|ya?ml|toml|html|css|sh|txt|csv|pdf|xlsx?|docx?)\b`, // file names
	`\b[A-Z][A-Z0-9]+-\d+\b`,              // ticket numbers
	`\b[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+\b`,   // environment variables and constants
	`\b(?:[a-f0-9]{40}|[a-f0-9]{7,12})\b`, // commit hashes
	`\b[a-zA-Z_]\w*(?:\.\w+|::\w+)*\(\)`,  // functions
	`\bv?\d+\.\d+(?:\.\d+)+\b`,            // versions and IP addresses
	`(?:[$€£₹]\s?\d[\d,.]*\d|\b\d[\d,.]*\s?(?:%|USD|EUR|GBP|INR|ms|GB|MB|TB|kg|km)\b)`, // amounts
}, "|"))

// finder finds the identifiers in texts. Running the expression over a whole
// conversation takes long, so it only sees words that contain a character that
// every identifier has, and each different word only once.
type finder map[string][]string

func (f finder) in(text string, add func(string)) {
	for start := 0; start < len(text); start++ {
		end, telling := start, false
		for ; end < len(text) && !separates(text, end); end++ {
			switch c := text[end]; c {
			case '/', '\\', '_', '.', '@', '(':
				telling = true
			default:
				telling = telling || c >= '0' && c <= '9'
			}
		}
		if telling {
			if c := text[end-1]; c >= '0' && c <= '9' && end < len(text) && text[end] == ' ' {
				// An amount and its unit are two words: 300 ms.
				for next := end + 1; next <= len(text) && next <= end+4; next++ {
					if next == len(text) || separates(text, next) {
						end = next
						break
					}
				}
			}
			word := text[start:end]
			ids, known := f[word]
			if !known {
				for _, id := range identifierRE.FindAllString(word, 50) {
					id = strings.TrimRight(id, ".,;:")
					// Short words made of the letters a to f look like hashes.
					if len(id) >= 4 && len(id) <= 300 && (strings.Trim(id, "abcdef") != "" || len(id) > 12) {
						ids = append(ids, id)
					}
				}
				f[word] = ids
			}
			for _, id := range ids {
				add(id)
			}
		}
		start = end
	}
}

func separates(text string, i int) bool {
	switch c := text[i]; c {
	case '"', '\'', '`', '<', '>', '{', '}', '[', ']', ';', '|':
		return true
	case ',':
		return i+1 == len(text) || text[i+1] < '0' || text[i+1] > '9' // not in 1,250.00
	default:
		return c <= ' '
	}
}

type identifier struct {
	text   string
	weight float64
}

// background is the most that an identifier weighs that only tools mentioned.
// A single listing or log can hold thousands of them. They are carried when
// there is room, but losing them is no loss: the tool can be called again.
const background = 0.2

func (id identifier) used() bool { return id.weight > background }

// identifiersIn returns the identifiers of a conversation, most important
// first. What the user wrote matters more than what the agent wrote, which
// matters more than tool output, and recent mentions matter more than old. In
// a message of which only some characters are kept, the rest counts no more
// than tool output.
func identifiersIn(messages []llm.Message, keep int) []identifier {
	recent := cutBefore(messages, 10)
	find := make(finder)
	weights := make(map[string]float64)
	var order []string
	weight := 0.0
	add := func(id string) {
		known, seen := weights[id]
		if !seen {
			order = append(order, id)
		}
		if weight > known {
			weights[id] = weight
		}
	}
	for i, m := range messages {
		age := 0.5
		if i >= recent {
			age = 1
		}
		switch m.Role {
		case llm.User:
			text := m.Content.Text()
			if keep < maxRequest {
				weight = background * age
				find.in(text, add)
				text = clip(text, keep)
			}
			weight = 3 * age
			find.in(text, add)
		case llm.Assistant:
			weight = 0.6 * age
			find.in(m.Content.Text(), add)
			for _, c := range m.ToolCalls {
				weight = age
				if writeToolRE.MatchString(c.Function.Name) {
					weight = 2 * age
				}
				find.in(c.Function.Arguments, add)
			}
		case llm.ToolRole:
			weight = background * age
			if text := m.Content.Text(); len(text) < 20_000 {
				find.in(text, add)
			}
		}
	}
	ids := make([]identifier, len(order))
	for i, text := range order {
		ids[i] = identifier{text, weights[text]}
	}
	slices.SortStableFunc(ids, func(a, b identifier) int { return cmp.Compare(b.weight, a.weight) })
	return ids[:min(len(ids), 1000)]
}
