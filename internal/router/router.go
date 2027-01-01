package router

import (
	"cmp"
	"math"
	"math/rand/v2"
	"slices"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
)

// Modes that a client can ask for with "auto", "auto:cost", or "auto:quality".
const (
	Balanced    = "balanced"
	PreferCost  = "cost"
	PreferSkill = "quality"
)

// Reasons for a choice.
const (
	ReasonBest       = "best_value"
	ReasonCheapest   = "cheapest_good_enough"
	ReasonExplore    = "exploration"
	ReasonTrial      = "trial"
	ReasonRequested  = "requested"
	ReasonFailover   = "failover"
	ReasonEscalation = "escalation"
	ReasonReturn     = "return"
	ReasonOverflow   = "context_overflow"
	ReasonIdle       = "idle_session"
	ReasonBudget     = "budget_pressure"
	ReasonRollback   = "rollback"
	ReasonOnly       = "only_choice"
)

// Candidate is a deployment that policy allows for the session.
type Candidate struct {
	DeploymentID string
	ModelID      string
	Trial        bool
	Price        catalog.Price
	Unpriced     bool // the price is unknown, which counts as expensive
	Prior        catalog.Prior
	Context      int64   // tokens
	Loaded       bool    // false when the server must load the model first
	Latency      float64 // measured seconds per call; 0 when unknown
}

// Query describes the work.
type Query struct {
	Task       string
	Complexity string
	Mode       string
	Incumbent  string  // model that already knows the session, if any
	Pressure   float64 // 0 to 1, how close the budget is to its limit
	Explore    bool    // the session may be used to learn about approved models
	Trial      bool    // the session may be used to try new models
	Tokens     Load
}

// Load is the expected size of a session.
type Load struct{ In, Cached, Out int64 }

// Score is the evaluation of one candidate. It is stored with the decision.
type Score struct {
	DeploymentID string  `json:"deployment_id"`
	ModelID      string  `json:"model_id"`
	Success      float64 `json:"success"` // expected success rate on this task
	Evidence     float64 `json:"evidence"`
	CostUSD      float64 `json:"cost_usd"`
	Unpriced     bool    `json:"unpriced,omitzero"`
	Utility      float64 `json:"utility"`
	Propensity   float64 `json:"propensity"`
	Trial        bool    `json:"trial,omitzero"`
	variance     float64
}

// Choice is a routing decision.
type Choice struct {
	Candidate  Candidate
	Reason     string
	Propensity float64 // probability with which this deployment was chosen
	Scores     []Score // best first
}

const (
	tieBand      = 0.02 // utilities closer than this count as equal
	worseMargin  = 0.15 // models that are clearly this much worse are never sampled
	worseZ       = 1.64
	trialNeeds   = 20 // outcomes a trial model needs before it stops getting trial work
	draws        = 400
	targetSecs   = 30
	costSpan     = 2 // orders of magnitude of cost that count as the full cost weight
	pressureCost = 0.5
)

// Router scores candidates.
type Router struct {
	arms *Arms
	cfg  config.Routing
}

// New returns a router.
func New(arms *Arms, cfg config.Routing) *Router { return &Router{arms, cfg} }

// Cost returns the price of a load in US dollars.
func Cost(p catalog.Price, l Load) float64 {
	return (float64(l.In-l.Cached)*p.In + float64(l.Cached)*p.Cached + float64(l.Out)*p.Out) / 1e6
}

// Score evaluates the candidates, best utility first.
func (r *Router) Score(q Query, candidates []Candidate) []Score {
	floor := math.Inf(1)
	for _, c := range candidates {
		if cost := Cost(c.Price, q.Tokens); cost > 0 {
			floor = min(floor, cost)
		}
	}
	costWeight := r.cfg.CostWeight
	if q.Mode == PreferSkill {
		costWeight /= 6
	}
	costWeight += pressureCost * q.Pressure
	scores := make([]Score, len(candidates))
	for i, c := range candidates {
		b := r.arms.Belief(q.Task, c.ModelID, c.Prior)
		cost := Cost(c.Price, q.Tokens)
		relative := 0.0
		switch {
		case c.Unpriced:
			relative = 1
		case cost > 0:
			relative = min(math.Log10(cost/floor)/costSpan, 1)
		}
		wait := min(c.Latency/targetSecs, 1)
		if !c.Loaded {
			wait += 0.5
		}
		success := math.Pow(b.Mean, levelOf(q.Complexity).exponent)
		scores[i] = Score{
			DeploymentID: c.DeploymentID, ModelID: c.ModelID, Trial: c.Trial,
			Success: success, Evidence: b.Evidence, CostUSD: cost, Unpriced: c.Unpriced, variance: b.Variance,
			Utility: success - costWeight*relative - r.cfg.LatencyWeight*wait,
		}
	}
	slices.SortStableFunc(scores, func(a, b Score) int {
		if a.Trial != b.Trial {
			if a.Trial {
				return 1
			}
			return -1
		}
		return cmp.Compare(b.Utility, a.Utility)
	})
	return scores
}

// Choose picks a deployment for a session. The candidate list must not be
// empty.
func (r *Router) Choose(q Query, candidates []Candidate) Choice {
	scores := r.Score(q, candidates)
	n := 0
	for n < len(scores) && !scores[n].Trial {
		n++
	}
	established := scores[:n]
	var onTrial []int
	for i := len(established); i < len(scores); i++ {
		if scores[i].Evidence < trialNeeds {
			onTrial = append(onTrial, i)
		}
	}
	pick := func(i int, reason string) Choice {
		c := candidates[slices.IndexFunc(candidates, func(c Candidate) bool { return c.DeploymentID == scores[i].DeploymentID })]
		return Choice{Candidate: c, Reason: reason, Propensity: scores[i].Propensity, Scores: scores}
	}
	if len(established) == 0 {
		// Only new models are available, so there is nothing to protect.
		scores[0].Propensity = 1
		return pick(0, ReasonTrial)
	}

	greedy, reason := r.greedy(q, established)
	trialShare, explore := 0.0, 0.0
	if q.Trial && len(onTrial) > 0 {
		trialShare = r.cfg.TrialShare
	}
	sampled := make([]float64, len(established))
	if q.Explore && len(established) > 1 {
		explore = r.cfg.Explore
		sampled = sampleShares(established)
	}
	for i := range established {
		p := explore * sampled[i]
		if i == greedy {
			p += 1 - explore
		}
		scores[i].Propensity = (1 - trialShare) * p
	}
	for _, i := range onTrial {
		scores[i].Propensity = trialShare / float64(len(onTrial))
	}
	u := rand.Float64()
	for i := range scores {
		if u -= scores[i].Propensity; u < 0 {
			switch {
			case scores[i].Trial:
				return pick(i, ReasonTrial)
			case i != greedy:
				return pick(i, ReasonExplore)
			case len(scores) == 1:
				return pick(i, ReasonOnly)
			}
			break
		}
	}
	return pick(greedy, reason)
}

// greedy returns the best established candidate. Among near-equals it keeps
// the model that knows the session, and otherwise takes the cheapest.
func (r *Router) greedy(q Query, scores []Score) (int, string) {
	cost := func(s Score) float64 {
		if s.Unpriced {
			return math.Inf(1)
		}
		return s.CostUSD
	}
	cheapest := func(ok func(Score) bool) int {
		best := -1
		for i, s := range scores {
			if ok(s) && (best < 0 || cost(s) < cost(scores[best])) {
				best = i
			}
		}
		return best
	}
	if q.Mode == PreferCost {
		if i := cheapest(func(s Score) bool { return s.Success >= r.cfg.QualityFloor }); i >= 0 {
			return i, ReasonCheapest
		}
	}
	near := func(s Score) bool { return s.Utility >= scores[0].Utility-tieBand }
	for i, s := range scores {
		if s.ModelID == q.Incumbent && near(s) {
			return i, ReasonBest
		}
	}
	return cheapest(near), ReasonBest
}

// sampleShares estimates how often each candidate would win if its success
// rate were drawn from what is known about it (Thompson sampling). Candidates
// that are clearly worse get nothing.
func sampleShares(scores []Score) []float64 {
	best := scores[0]
	for _, s := range scores {
		if s.Success > best.Success {
			best = s
		}
	}
	shares := make([]float64, len(scores))
	for range draws {
		win, top := 0, math.Inf(-1)
		for i, s := range scores {
			if (best.Success-worseMargin-s.Success)/math.Sqrt(best.variance+s.variance) > worseZ {
				continue
			}
			if v := s.Utility + rand.NormFloat64()*math.Sqrt(s.variance); v > top {
				win, top = i, v
			}
		}
		shares[win] += 1.0 / draws
	}
	return shares
}

// SwitchSaves reports whether moving a running session from one model to
// another pays for itself. The new model has to read the whole history at its
// full input price, while the current one has it cached.
func SwitchSaves(from, to catalog.Price, history, newPerStep, outPerStep, stepsLeft float64) bool {
	surcharge := history * (to.In - to.Cached)
	perStep := history*(from.Cached-to.Cached) + newPerStep*(from.In-to.In) + outPerStep*(from.Out-to.Out)
	return perStep > 0 && stepsLeft >= 1.5*surcharge/perStep
}
