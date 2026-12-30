package sprawl

import (
	"cmp"
	"slices"

	"github.com/JosephkPaul/agent-governance/internal/match"
	"github.com/JosephkPaul/agent-governance/internal/registry"
)

const (
	// alike is the score from which two agents are reported as duplicates.
	alike = 0.5
	// related is the score from which an agent is shown to somebody who is
	// about to register a new one. A needless hint costs little there.
	related = 0.3
	// tellingWords is the length that a purpose needs before it is compared.
	// Two agents that only say "helper bot" have nothing in common yet.
	tellingWords = 5
	neighbours   = 8
)

// Similar is an agent that does much the same as another one.
type Similar struct {
	Agent *registry.Agent `json:"agent"`
	Score float64         `json:"score"` // from 0 to 1
}

// SimilarTo returns the agents that resemble a description, best first. It is
// shown before a new agent is registered, when reusing one is still easy.
func SimilarTo(spec registry.Spec, agents []*registry.Agent) []Similar {
	texts := [][]string{wordsOf(&spec)}
	for _, a := range agents {
		texts = append(texts, wordsOf(&a.Spec.V))
	}
	out := []Similar{}
	if len(texts[0]) < tellingWords {
		return out
	}
	x := match.NewIndex(texts)
	for i, a := range agents {
		if score := resemblance(x, 0, i+1, &spec, &a.Spec.V); score >= related && a.Containment != registry.Retired {
			out = append(out, Similar{a, score})
		}
	}
	slices.SortStableFunc(out, func(a, b Similar) int { return cmp.Compare(b.Score, a.Score) })
	return out[:min(len(out), neighbours)]
}

type pair struct {
	a, b  *registry.Agent
	score float64
}

// overlaps returns the pairs of agents that do much the same.
func overlaps(agents []*registry.Agent) []pair {
	texts := make([][]string, len(agents))
	for i, a := range agents {
		if texts[i] = wordsOf(&a.Spec.V); len(texts[i]) < tellingWords {
			texts[i] = nil
		}
	}
	x := match.NewIndex(texts)
	var out []pair
	for i, a := range agents {
		for _, hit := range x.Search(texts[i], neighbours) {
			if hit.Doc <= i {
				continue // itself, or already compared
			}
			b := agents[hit.Doc]
			if score := resemblance(x, i, hit.Doc, &a.Spec.V, &b.Spec.V); score >= alike {
				out = append(out, pair{a, b, score})
			}
		}
	}
	return out
}

func wordsOf(s *registry.Spec) []string { return match.Terms(s.Name + " " + s.Purpose) }

// resemblance combines what the agents say about themselves with the tools
// that they may use.
func resemblance(x *match.Index, i, j int, a, b *registry.Spec) float64 {
	text := x.Similarity(i, j)
	if len(a.Tools) == 0 && len(b.Tools) == 0 {
		return text
	}
	shared := 0
	for _, t := range a.Tools {
		if slices.Contains(b.Tools, t) {
			shared++
		}
	}
	return 0.75*text + 0.25*float64(shared)/float64(len(a.Tools)+len(b.Tools)-shared)
}
