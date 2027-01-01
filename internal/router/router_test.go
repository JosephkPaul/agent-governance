package router

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

func TestClassify(t *testing.T) {
	coder := []string{"read_file", "edit_file", "bash"}
	for name, tc := range map[string]struct {
		in   Opening
		want string
	}{
		"declared":  {Opening{Declared: Writing, User: "fix the bug"}, Writing},
		"bug":       {Opening{User: "Fix the failing test in parser.go, here is the error:\nTraceback (most recent call last):", Tools: coder}, CodeDebug},
		"feature":   {Opening{User: "Add a function that validates email addresses and refactor the form", Tools: coder}, CodeEdit},
		"research":  {Opening{User: "Research the latest news on battery makers and find sources", Tools: []string{"web_search", "fetch_url"}}, WebResearch},
		"sql":       {Opening{User: "Which region had the highest average revenue?", Tools: []string{"run_sql_query"}}, DataAnalysis},
		"summary":   {Opening{User: "Summarise this meeting transcript in five bullet points"}, Writing},
		"extract":   {Opening{User: "Extract the invoice number and total", JSON: true}, Documents},
		"question":  {Opening{User: "What is the capital of Kenya?"}, Question},
		"plan":      {Opening{User: "Design the architecture and roadmap for a payments platform"}, Planning},
		"crm":       {Opening{User: "Create a ticket for this customer and send a message to the owner", Tools: []string{"create_ticket", "send_message"}}, ToolAction},
		"no signal": {Opening{User: "hmm"}, Unknown},
	} {
		if got := Classify(tc.in); got.Task != tc.want {
			t.Errorf("%s: got %s, want %s", name, got.Task, tc.want)
		}
	}
	if got := Classify(Opening{User: "What is 2+2?"}).Complexity; got != Low {
		t.Errorf("a short question must be easy, got %s", got)
	}
	if got := Classify(Opening{User: "Migrate the entire codebase to the new distributed queue", Tools: coder}).Complexity; got == Low {
		t.Errorf("a migration must not be easy, got %s", got)
	}
}

// The requests in the file were written by hand, so the share of right answers
// says that a change did no harm, not how good the classifier is in practice.
func TestClassifyKnownRequests(t *testing.T) {
	raw, err := os.ReadFile("testdata/requests.tsv")
	if err != nil {
		t.Fatal(err)
	}
	right, total := 0, 0
	for line := range strings.Lines(string(raw)) {
		fields := strings.Split(strings.TrimRight(line, "\n"), "\t")
		if len(fields) != 3 {
			continue
		}
		o := Opening{User: fields[1]}
		if fields[2] != "" {
			o.Tools = strings.Split(fields[2], ",")
		}
		total++
		if got := Classify(o).Task; got == fields[0] {
			right++
		} else {
			t.Logf("got %s, want %s: %s", got, fields[0], fields[1])
		}
	}
	if total < 100 || float64(right) < 0.95*float64(total) {
		t.Errorf("%d of %d requests were classified correctly", right, total)
	}
}

func candidate(id string, quality, price float64) Candidate {
	return Candidate{
		DeploymentID: "d-" + id, ModelID: id, Loaded: true, Price: catalog.Price{In: price, Cached: price / 10, Out: price * 4},
		Prior: catalog.Prior{Weight: 20, Skill: map[string]float64{catalog.Coding: quality, catalog.General: quality, catalog.Agentic: quality, catalog.Reasoning: quality}},
	}
}

func settings() config.Routing { return config.Default().Routing }

func TestChooseWeighsQualityAndCost(t *testing.T) {
	r := New(NewArms(nil), settings())
	strong, cheap, weak := candidate("strong", 0.84, 3), candidate("cheap", 0.80, 0.2), candidate("weak", 0.40, 0.05)
	all := []Candidate{weak, strong, cheap}
	load := Load{In: 20_000, Out: 1000}
	for name, tc := range map[string]struct {
		q    Query
		want string
	}{
		"balanced takes the good cheap one":     {Query{Task: CodeEdit, Complexity: Medium, Tokens: load}, "cheap"},
		"quality mode takes the strongest":      {Query{Task: CodeEdit, Complexity: High, Mode: PreferSkill, Tokens: load}, "strong"},
		"cost mode accepts what is good enough": {Query{Task: CodeEdit, Complexity: Low, Mode: PreferCost, Tokens: load}, "weak"},
		"cost mode still needs quality":         {Query{Task: CodeEdit, Complexity: High, Mode: PreferCost, Tokens: load}, "cheap"},
	} {
		got := r.Choose(tc.q, all)
		if got.Candidate.ModelID != tc.want || got.Propensity != 1 || len(got.Scores) != 3 {
			t.Errorf("%s: got %s (%s, p=%v)", name, got.Candidate.ModelID, got.Reason, got.Propensity)
		}
	}
	// Nobody knows what this one costs, which must not make it look free.
	secret := candidate("secret", 0.81, 0)
	secret.Unpriced = true
	for _, mode := range []string{"", PreferCost} {
		if got := r.Choose(Query{Task: CodeEdit, Mode: mode, Tokens: load}, []Candidate{secret, cheap}); got.Candidate.ModelID != "cheap" {
			t.Errorf("mode %q: an unknown price must count as expensive, got %s", mode, got.Candidate.ModelID)
		}
	}
	// A near-equal model keeps the session it already knows.
	rival := candidate("rival", 0.80, 0.19)
	if got := r.Choose(Query{Task: CodeEdit, Incumbent: "cheap", Tokens: load}, []Candidate{rival, cheap}); got.Candidate.ModelID != "cheap" {
		t.Errorf("the incumbent must win a tie, got %s", got.Candidate.ModelID)
	}
}

func TestTrialModelsGetASmallShare(t *testing.T) {
	r := New(NewArms(nil), settings())
	fresh := candidate("fresh", 0.9, 0.1)
	fresh.Trial = true
	all := []Candidate{candidate("known", 0.8, 0.2), fresh}
	count := func(q Query) int {
		n := 0
		for range 4000 {
			c := r.Choose(q, all)
			if c.Candidate.ModelID == "fresh" {
				n++
				if c.Reason != ReasonTrial || c.Propensity != 0.05 {
					t.Fatalf("got %s, p=%v", c.Reason, c.Propensity)
				}
			}
		}
		return n
	}
	if n := count(Query{Task: Question, Trial: true}); n < 120 || n > 280 {
		t.Errorf("a trial model must get about 5%% of low-risk sessions, got %d of 4000", n)
	}
	if n := count(Query{Task: Question}); n != 0 {
		t.Errorf("a trial model must not get other sessions, got %d", n)
	}
	if got := r.Choose(Query{Task: Question}, []Candidate{fresh}); got.Reason != ReasonTrial {
		t.Errorf("a trial model must serve when there is nothing else, got %s", got.Reason)
	}
}

func TestSwitchSaves(t *testing.T) {
	dear := catalog.Price{In: 3, Cached: 0.3, Out: 15}
	cheap := catalog.Price{In: 0.15, Cached: 0.003, Out: 0.6}
	if !SwitchSaves(dear, cheap, 60_000, 700, 300, 5) {
		t.Error("moving to a much cheaper model must pay off within a few steps")
	}
	if SwitchSaves(cheap, dear, 60_000, 700, 300, 1000) {
		t.Error("moving to a dearer model never saves money")
	}
	similar := catalog.Price{In: 0.14, Cached: 0.03, Out: 0.6}
	if SwitchSaves(cheap, similar, 60_000, 700, 300, 1000) {
		t.Error("a higher cached price must count on long sessions")
	}
}

// TestLearnsAndAdapts runs the router in a synthetic world where the published
// benchmarks mislead, and where the best model silently degrades half way.
func TestLearnsAndAdapts(t *testing.T) {
	db := storetest.Open(t)
	arms := NewArms(db)
	r := New(arms, settings())
	rng := rand.New(rand.NewPCG(1, 2))
	truth := map[string]float64{"overrated": 0.45, "solid": 0.75, "hidden": 0.88}
	models := []Candidate{candidate("overrated", 0.82, 0.2), candidate("solid", 0.70, 0.2), candidate("hidden", 0.68, 0.2)}
	const sessions = 3000
	share := func(from, to int, picks []string, model string) float64 {
		n := 0
		for _, p := range picks[from:to] {
			if p == model {
				n++
			}
		}
		return float64(n) / float64(to-from)
	}
	picks := make([]string, sessions)
	for i := 0; i < sessions; i += 20 { // feedback arrives in batches
		if i == sessions/2 {
			truth["hidden"] = 0.35
		}
		err := db.Tx(t.Context(), func(tx *store.Tx) error {
			for j := i; j < i+20; j++ {
				picks[j] = r.Choose(Query{Task: CodeEdit, Complexity: Medium, Explore: true, Tokens: Load{In: 10_000, Out: 500}}, models).Candidate.ModelID
				outcome := 0.0
				if rng.Float64() < truth[picks[j]] {
					outcome = 1
				}
				if err := Observe(t.Context(), tx, Evidence{CodeEdit, picks[j], Medium, outcome, 1}); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := arms.Load(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	summary := fmt.Sprintf("overrated %.2f, hidden %.2f before the change; hidden %.2f, solid %.2f after it",
		share(1000, 1500, picks, "overrated"), share(1000, 1500, picks, "hidden"), share(2500, 3000, picks, "hidden"), share(2500, 3000, picks, "solid"))
	if share(1000, 1500, picks, "overrated") > 0.1 {
		t.Error("own outcomes must overrule published benchmarks:", summary)
	}
	if share(1000, 1500, picks, "hidden")+share(1000, 1500, picks, "solid") < 0.9 || share(2500, 3000, picks, "hidden") > 0.15 {
		t.Error("the router must notice when a model gets worse:", summary)
	}
	t.Log(summary)
}

// Models that get easy work and models that get hard work must end up with the
// success rate that they would have on typical work.
func TestEvidenceIsComparable(t *testing.T) {
	db := storetest.Open(t)
	arms := NewArms(db)
	rates := []float64{0.3, 0.6, 0.9}
	name := func(rate float64, complexity string) string { return fmt.Sprintf("%v on %s tasks", rate, complexity) }
	err := db.Tx(t.Context(), func(tx *store.Tx) error {
		for _, rate := range rates {
			for _, complexity := range []string{Low, Medium, High} {
				solved := math.Pow(rate, levelOf(complexity).exponent)
				for range 400 {
					if err := Observe(t.Context(), tx, Evidence{CodeEdit, name(rate, complexity), complexity, solved, 1}); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := arms.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, rate := range rates {
		for _, complexity := range []string{Low, Medium, High} {
			// The prior says the same as the truth, so that only the evidence can move the belief.
			if b := arms.Belief(CodeEdit, name(rate, complexity), candidate("m", rate, 1).Prior); math.Abs(b.Mean-rate) > 0.02 {
				t.Errorf("%s: got %.3f", name(rate, complexity), b.Mean)
			}
		}
	}
}

func TestBeliefPoolsAcrossTasks(t *testing.T) {
	db := storetest.Open(t)
	arms := NewArms(db)
	prior := candidate("m", 0.8, 1).Prior
	before := arms.Belief(CodeDebug, "m", prior)
	err := db.Tx(t.Context(), func(tx *store.Tx) error {
		for range 40 {
			if err := Observe(t.Context(), tx, Evidence{CodeEdit, "m", Medium, 0, 1}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := arms.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	after := arms.Belief(CodeDebug, "m", prior)
	if after.Mean > before.Mean-0.2 || after.Evidence != 0 {
		t.Errorf("failures on one task type must lower the expectation on another: %+v to %+v", before, after)
	}
	if math.Abs(before.Mean-0.8) > 1e-9 {
		t.Errorf("without evidence the belief is the prior, got %v", before.Mean)
	}
}

func BenchmarkChoose(b *testing.B) {
	r := New(NewArms(nil), settings())
	var models []Candidate
	for i := range 20 {
		models = append(models, candidate(strconv.Itoa(i), 0.5+float64(i)/50, 0.1*float64(i+1)))
	}
	for b.Loop() {
		r.Choose(Query{Task: CodeEdit, Explore: true, Tokens: Load{In: 1000, Out: 100}}, models)
	}
}
