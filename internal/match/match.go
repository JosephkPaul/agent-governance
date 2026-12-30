// Package match compares short texts, such as the descriptions of tools and
// agents, by the words they use.
package match

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"unicode"
)

// common words say nothing about a subject.
var common = map[string]bool{}

func init() {
	for w := range strings.FieldsSeq(`a an and any are as at be by can do does for from has have if in into is it its of on or our so that the their them then
		these they this to use used uses using via was we when which will with you your`) {
		common[w] = true
	}
}

// Terms returns the words of a text in lower case and singular, without common
// ones. "getUserInvoices" and "get_user_invoice" give the same words.
func Terms(text string) []string {
	var out []string
	var word []rune
	flush := func() {
		if w := singular(strings.ToLower(string(word))); len(w) > 1 && !common[w] {
			out = append(out, w)
		}
		word = word[:0]
	}
	runes := []rune(text)
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if unicode.IsUpper(r) && i > 0 {
			// A new word begins in userID after the r, and in HTTPServer
			// before the last capital.
			next := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if !unicode.IsUpper(runes[i-1]) || next {
				flush()
			}
		}
		word = append(word, r)
	}
	flush()
	return out
}

func singular(w string) string {
	if len(w) < 4 {
		return w
	}
	if stem, ok := strings.CutSuffix(w, "ies"); ok {
		return stem + "y"
	}
	for _, end := range []string{"ches", "shes", "sses", "xes"} {
		if strings.HasSuffix(w, end) {
			return w[:len(w)-2]
		}
	}
	for _, end := range []string{"ss", "us", "is"} {
		if strings.HasSuffix(w, end) {
			return w
		}
	}
	return strings.TrimSuffix(w, "s")
}

// Index holds texts that are searched or compared with each other.
type Index struct {
	docs    []map[string]float64 // how often each word occurs
	lengths []float64
	average float64
	rarity  map[string]float64 // inverse document frequency
}

// NewIndex returns an index of texts, given as their words.
func NewIndex(texts [][]string) *Index {
	x := &Index{rarity: make(map[string]float64)}
	for _, words := range texts {
		doc := make(map[string]float64)
		for _, w := range words {
			doc[w]++
		}
		for w := range doc {
			x.rarity[w]++
		}
		x.docs, x.lengths = append(x.docs, doc), append(x.lengths, float64(len(words)))
		x.average += float64(len(words)) / float64(len(texts))
	}
	n := float64(len(texts))
	for w, found := range x.rarity {
		x.rarity[w] = math.Log(1 + (n-found+0.5)/(found+0.5))
	}
	return x
}

// Hit is a text that matches a query.
type Hit struct {
	Doc   int
	Score float64
}

// Search returns the best matches for a query, using the BM25 formula.
func (x *Index) Search(query []string, limit int) []Hit {
	const saturation, lengthWeight = 1.2, 0.75
	var hits []Hit
	for i, doc := range x.docs {
		score := 0.0
		for _, w := range query {
			if n := doc[w]; n > 0 {
				score += x.rarity[w] * n * (saturation + 1) / (n + saturation*(1-lengthWeight+lengthWeight*x.lengths[i]/x.average))
			}
		}
		if score > 0 {
			hits = append(hits, Hit{i, score})
		}
	}
	slices.SortStableFunc(hits, func(a, b Hit) int { return cmp.Compare(b.Score, a.Score) })
	return hits[:min(len(hits), limit)]
}

// Similarity returns how much two texts have in common, from 0 to 1. Rare words
// count more than frequent ones.
func (x *Index) Similarity(a, b int) float64 {
	dot, lengthA, lengthB := 0.0, 0.0, 0.0
	for w, n := range x.docs[a] {
		v := n * x.rarity[w]
		lengthA += v * v
		dot += v * x.docs[b][w] * x.rarity[w]
	}
	for w, n := range x.docs[b] {
		v := n * x.rarity[w]
		lengthB += v * v
	}
	if lengthA == 0 || lengthB == 0 {
		return 0
	}
	return dot / math.Sqrt(lengthA*lengthB)
}
