package catalog

import (
	"math"
	"regexp"
	"strconv"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/stats"
)

// Skill groups that benchmarks measure. The router maps task types to them.
const (
	Coding    = "coding"
	Agentic   = "agentic"
	Reasoning = "reasoning"
	General   = "general"
)

var skills = []string{Coding, Agentic, Reasoning, General}

// Prior is what published results say about a model before the platform has
// its own evidence: an expected success rate per skill, and how many
// observations that expectation is worth.
type Prior struct {
	Skill  map[string]float64 `json:"skill"`
	Weight float64            `json:"weight"`
}

// Weights of a prior, in observations. A guess from release date and price
// gives way to real outcomes sooner than benchmark results do.
const (
	benchmarkWeight = 20
	guessWeight     = 5
)

var skillPatterns = []struct {
	skill   string
	pattern *regexp.Regexp
}{
	{Coding, regexp.MustCompile(`(?i)swe|terminal|\bcod(e|ing)\b|coder|scicode|aider|livecode|nl2repo|program|gamedev`)},
	{Agentic, regexp.MustCompile(`(?i)tool|mcp|browse|search|automation|osworld|claw|job|tau|τ|agent|android|webarena|cowork|gym|marathon`)},
	{Reasoning, regexp.MustCompile(`(?i)gpqa|humanity|hle|aime|math|imo|usamo|science|phy|critpt|chem`)},
}

func skillOf(benchmark string) string {
	for _, g := range skillPatterns {
		if g.pattern.MatchString(benchmark) {
			return g.skill
		}
	}
	return General
}

// Priors estimates a prior for every card. Published scores cannot be compared
// directly: each model reports a different set of benchmarks, and hard ones
// have low scores for everybody. The estimate therefore separates the level of
// each benchmark from the ability of each model with an additive model. Models
// with few or no results are pulled toward what their release date and price
// suggest. In the end each skill moves the ability up or down.
func Priors(cards []Card) map[string]Prior {
	const shrink = 2.0 // how many results the suggestion is worth
	type result struct {
		model, bench int
		score        float64
	}
	var results []result
	var benchSkill []string
	benches := make(map[string]int)
	for i := range cards {
		for _, b := range cards[i].Benchmarks {
			if b.Score <= 0 || b.Score > 100 {
				continue // ratings and counts are on other scales
			}
			id, seen := benches[b.Name]
			if !seen {
				id = len(benchSkill)
				benches[b.Name], benchSkill = id, append(benchSkill, skillOf(b.Name))
			}
			results = append(results, result{i, id, b.Score / 100})
		}
	}
	level, ability, suggested := make([]float64, len(benchSkill)), make([]float64, len(cards)), make([]float64, len(cards))
	count := make([]float64, len(cards)) // results per model
	for _, r := range results {
		count[r.model]++
	}
	for range 100 {
		sum, n := make([]float64, len(level)), make([]float64, len(level))
		for _, r := range results {
			sum[r.bench] += r.score - ability[r.model]
			n[r.bench]++
		}
		for b := range level {
			level[b] = sum[b] / n[b]
		}
		sum = make([]float64, len(cards))
		for _, r := range results {
			sum[r.model] += r.score - level[r.bench]
		}
		fit := stats.NewRidge(3)
		for m := range cards {
			ability[m] = (sum[m] + shrink*suggested[m]) / (count[m] + shrink)
			if count[m] > 0 {
				fit.Add(traits(&cards[m]), ability[m], 1)
			}
		}
		weights := fit.Fit(make([]float64, 3), 1)
		for m := range cards {
			suggested[m] = 0
			for j, x := range traits(&cards[m]) {
				suggested[m] += weights[j] * x
			}
		}
	}

	// What the ability does not explain shows relative strengths per skill.
	type residual struct{ sum, n float64 }
	strength := make([]map[string]residual, len(cards))
	for i := range strength {
		strength[i] = make(map[string]residual)
	}
	for _, r := range results {
		s := strength[r.model][benchSkill[r.bench]]
		strength[r.model][benchSkill[r.bench]] = residual{s.sum + r.score - level[r.bench] - ability[r.model], s.n + 1}
	}
	mean, sd := stats.MeanSD(ability)
	sd = max(sd, 1e-6)
	priors := make(map[string]Prior, len(cards))
	for i := range cards {
		p := Prior{Skill: make(map[string]float64, len(skills)), Weight: benchmarkWeight}
		if count[i] == 0 {
			p.Weight = guessWeight
		}
		for _, skill := range skills {
			s := strength[i][skill]
			z := (ability[i]+s.sum/(s.n+shrink)-mean)/sd - tiny(&cards[i])*shrink/(count[i]+shrink)
			// Map the ranking to success rates: about a third of the tasks for
			// the weakest models and most of them for the strongest.
			p.Skill[skill] = 0.35 + 0.5*stats.NormalCDF(z)
		}
		priors[cards[i].ID] = p
	}
	return priors
}

// tiny returns by how many standard deviations a model is weaker than release
// date and price suggest because it is very small. Hardly any results are
// published for models under four billion parameters, so this cannot be learned
// from the catalogue. The step comes from the only family that was measured at
// every size: Qwen3.5 with 4, 2, and 0.8 billion parameters scores 27, 16, and
// 9 on the Artificial Analysis Intelligence Index (March 2026).
func tiny(c *Card) float64 {
	const threshold, perHalving = 4, 0.9
	m := sizeRE.FindStringSubmatch(c.ID)
	if m == nil {
		return 0
	}
	size, _ := strconv.ParseFloat(m[1], 64)
	if m[2] == "m" {
		size /= 1000
	}
	return perHalving * max(math.Log2(threshold/size), 0)
}

// sizeRE finds the number of parameters that many names state, in millions or
// billions.
var sizeRE = regexp.MustCompile(`[-_]e?(\d+(?:\.\d+)?)([mb])(?:$|[-_:])`)

// traits are the features behind a guess: a constant, the release date in
// years, and the logarithm of the price, which grows with the model's size.
func traits(c *Card) []float64 {
	years := 1.0
	if t, err := time.Parse(time.DateOnly, c.Released); err == nil {
		years = t.Sub(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)).Hours() / (24 * 365)
	}
	price := c.Price.Out
	if price <= 0 {
		price = 0.1 // nobody sells it, so it is most likely small
	}
	return []float64{1, years, math.Log(price)}
}
