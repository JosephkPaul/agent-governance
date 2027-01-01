package tokens

import (
	"math"
	"strings"
	"testing"

	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

func TestCount(t *testing.T) {
	c := Count("Ab 12,  x\n", "日本é й")
	want := Counts{letters: 3, digits: 2, punctuation: 1, spaces: 3, whitespace: 2, cjk: 2, latinExtended: 1, other: 1}
	if c != want {
		t.Errorf("got %v, want %v", c, want)
	}
}

func TestStaticEstimateIsReasonable(t *testing.T) {
	e := NewEstimator()
	prose := strings.Repeat("The gateway checks every request against the policy before it reaches a model. ", 50)
	got := e.Estimate("m", Count(prose), 1)
	// Open tokenizers need about one token per five characters of plain prose.
	if perChar := float64(got) / float64(len(prose)); perChar < 0.15 || perChar > 0.26 {
		t.Errorf("got %.3f tokens per character", perChar)
	}
}

func TestLearnsModelSpecificCostsAndPersists(t *testing.T) {
	db, e := storetest.Open(t), NewEstimator()
	// A tokenizer that spends one token on every digit and a fifth on letters.
	truth := func(c Counts) int64 { return int64(c[digits] + c[letters]/5 + c[whitespace]) }
	samples := []string{
		strings.Repeat("2026 12 30 ERROR code 500\n", 40), strings.Repeat("plain words only here ", 40),
		strings.Repeat("id=184467 value=99\n", 40), strings.Repeat("alpha beta 7 gamma\n", 40),
	}
	for i := range 80 {
		c := Count(samples[i%len(samples)])
		e.Learn("m", c, 1, truth(c)+perMessage)
	}
	if err := e.Save(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	loaded := NewEstimator()
	if err := loaded.Load(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	for _, est := range []*Estimator{e, loaded} {
		c := Count(strings.Repeat("order 991 shipped at 10 30\n", 60))
		got, want := float64(est.Estimate("m", c, 0)), float64(truth(c))
		if math.Abs(got-want)/want > 0.1 {
			t.Errorf("got %.0f tokens, want %.0f", got, want)
		}
	}
}

// A count that is far too low would make long conversations look short, and
// the model server would cut them.
func TestIgnoresImpossibleCounts(t *testing.T) {
	e := NewEstimator()
	c := Count(strings.Repeat("The tide rises twice a day. ", 100))
	before := e.Estimate("m", c, 1)
	for range 50 {
		e.Learn("m", c, 1, 30)
		e.Learn("m", c, 1, 100_000)
	}
	if got := e.Estimate("m", c, 1); got != before {
		t.Errorf("got %d tokens, want %d as before", got, before)
	}
}

func TestPicturesCount(t *testing.T) {
	e := NewEstimator()
	if got := e.Estimate("m", Count("What is this?").Add(Pictures(2)), 1); got < 1000 || got > 3000 {
		t.Errorf("got %d tokens", got)
	}
}

func BenchmarkCount(b *testing.B) {
	s := strings.Repeat("func main() { fmt.Println(\"hello, 世界\") }\n", 2000)
	b.SetBytes(int64(len(s)))
	for b.Loop() {
		Count(s)
	}
}
