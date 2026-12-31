package learn

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/stats"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Cell is what is known about one model on one task type.
type Cell struct {
	Task    string `json:"task"`
	ModelID string `json:"model_id"`
	// Expected is the success rate that the router works with: published
	// benchmarks, corrected by the outcomes seen here.
	Expected float64 `json:"expected"`
	// The observed figures rest on outcomes that were checked, not on the ones
	// derived from behaviour.
	Sessions int64   `json:"sessions"`
	Success  float64 `json:"success"`
	Low      float64 `json:"low"` // 95 % interval of the success rate
	High     float64 `json:"high"`
	// Adjusted is the success rate if every model had received the same mix of
	// easy and hard tasks. Without it, a model that gets only the hard work
	// looks worse than it is.
	Adjusted      float64 `json:"adjusted"`
	CostPerTask   float64 `json:"cost_per_task"`
	CostPerSolved float64 `json:"cost_per_solved"` // what failures cost included
	Steps         float64 `json:"steps"`
	Minutes       float64 `json:"minutes"`
	// Signals counts the sessions that were judged by their behaviour only.
	Signals int64 `json:"signals"`
	Enough  bool  `json:"enough"` // whether there are enough outcomes to compare
}

// Advice is a conclusion that a person can act on.
type Advice struct {
	Task       string  `json:"task"`
	Kind       string  `json:"kind"` // better, cheaper, promising, or wait
	ModelID    string  `json:"model_id"`
	Instead    string  `json:"instead_of,omitzero"`
	Difference float64 `json:"difference"` // in success rate
	Margin     float64 `json:"margin"`     // half width of the interval around it
	Saving     float64 `json:"saving"`     // share of the cost per solved task
	Text       string  `json:"text"`
}

// Analysis is the comparison of all models over some days.
type Analysis struct {
	Days   int      `json:"days"`
	Cells  []Cell   `json:"cells"`
	Advice []Advice `json:"advice"`
}

const (
	enough    = 30   // checked outcomes that a model needs for a comparison
	shrink    = 5    // outcomes at which a difficulty level gets half its own weight
	tolerance = 0.05 // loss in success rate that a much cheaper model may have
	cheaper   = 0.2  // saving that makes a switch worthwhile
)

type group struct {
	Task       string  `db:"task"`
	ModelID    string  `db:"model_id"`
	Complexity string  `db:"complexity"`
	Behaviour  bool    `db:"behaviour"`
	N          int64   `db:"n"`
	Solved     float64 `db:"solved"`
	Cost       float64 `db:"cost"`
	Steps      int64   `db:"steps"`
	Duration   int64   `db:"duration"`
}

// Analyse compares the models per task type over the last days.
func Analyse(ctx context.Context, db *store.DB, arms *router.Arms, priors map[string]catalog.Prior, days int) (Analysis, error) {
	// A session can have several outcomes. The best checked one counts, so
	// that a session is not counted twice.
	rows, err := store.Select[group](ctx, db, `
		SELECT task, model_id, complexity, tier = 'behaviour' AS behaviour, COUNT(*) AS n, SUM(value) AS solved, SUM(cost_usd) AS cost, SUM(steps) AS steps, SUM(duration_ms) AS duration
		FROM outcomes o WHERE at > ? AND NOT taken_over AND NOT EXISTS (
			SELECT 1 FROM outcomes b WHERE b.session_id = o.session_id AND b.model_id = o.model_id AND b.id <> o.id
			AND (`+rankSQL("b")+` > `+rankSQL("o")+` OR (`+rankSQL("b")+` = `+rankSQL("o")+` AND b.id > o.id)))
		GROUP BY task, model_id, complexity, tier = 'behaviour'`, store.At(time.Now().AddDate(0, 0, -days)))
	if err != nil {
		return Analysis{}, err
	}
	a := Analysis{Days: days, Cells: []Cell{}, Advice: []Advice{}}
	type key struct{ task, model string }
	byCell := make(map[key][]group)
	mix := make(map[string]map[string]float64) // share of each difficulty per task type
	for _, g := range rows {
		byCell[key{g.Task, g.ModelID}] = append(byCell[key{g.Task, g.ModelID}], g)
		if !g.Behaviour {
			if mix[g.Task] == nil {
				mix[g.Task] = make(map[string]float64)
			}
			mix[g.Task][g.Complexity] += float64(g.N)
		}
	}
	for k, groups := range byCell {
		a.Cells = append(a.Cells, cellOf(k.task, k.model, groups, mix[k.task], arms.Belief(k.task, k.model, priors[k.model]).Mean))
	}
	slices.SortFunc(a.Cells, func(x, y Cell) int {
		return cmp.Or(cmp.Compare(slices.Index(router.Tasks, x.Task), slices.Index(router.Tasks, y.Task)), cmp.Compare(y.Sessions, x.Sessions), cmp.Compare(x.ModelID, y.ModelID))
	})
	for _, task := range router.Tasks {
		a.Advice = append(a.Advice, advise(slices.DeleteFunc(slices.Clone(a.Cells), func(c Cell) bool { return c.Task != task }))...)
	}
	return a, nil
}

func rankSQL(table string) string {
	return `CASE ` + table + `.tier WHEN 'verified' THEN 5 WHEN 'delayed' THEN 4 WHEN 'human' THEN 3 WHEN 'judge' THEN 2 ELSE 1 END`
}

func cellOf(task, model string, groups []group, mix map[string]float64, expected float64) Cell {
	c := Cell{Task: task, ModelID: model, Expected: expected}
	var solved, cost float64
	var steps, duration int64
	for _, g := range groups {
		if g.Behaviour {
			c.Signals += g.N
			continue
		}
		c.Sessions += g.N
		solved, cost, steps, duration = solved+g.Solved, cost+g.Cost, steps+g.Steps, duration+g.Duration
	}
	if c.Sessions == 0 {
		return c
	}
	n := float64(c.Sessions)
	c.Success, c.CostPerTask = solved/n, cost/n
	c.Low, c.High = stats.Wilson(solved, n)
	c.Steps, c.Minutes = float64(steps)/n, float64(duration)/n/60_000
	c.Enough = c.Sessions >= enough
	if solved > 0 {
		c.CostPerSolved = cost / solved
	}
	total := 0.0
	for complexity, share := range mix {
		rate, seen := c.Success*shrink, float64(shrink)
		for _, g := range groups {
			if !g.Behaviour && g.Complexity == complexity {
				rate, seen = rate+g.Solved, seen+float64(g.N)
			}
		}
		c.Adjusted += share * rate / seen
		total += share
	}
	c.Adjusted /= total
	return c
}

// advise compares the model that did most of the work with the others.
func advise(cells []Cell) []Advice {
	if len(cells) == 0 {
		return nil
	}
	incumbent := cells[0]
	for _, c := range cells {
		if c.Sessions > incumbent.Sessions {
			incumbent = c
		}
	}
	if incumbent.Sessions == 0 {
		return nil
	}
	if !incumbent.Enough {
		return []Advice{{Task: incumbent.Task, Kind: "wait", ModelID: incumbent.ModelID, Text: fmt.Sprintf("%d of %d checked outcomes are there. Report more outcomes to compare models on this task type.", incumbent.Sessions, enough)}}
	}
	var out []Advice
	var hint *Advice // the cheapest model that may be good enough, but is not proven to be
	for _, c := range cells {
		if c.ModelID == incumbent.ModelID || !c.Enough {
			continue
		}
		sd := math.Sqrt(c.Adjusted*(1-c.Adjusted) + incumbent.Adjusted*(1-incumbent.Adjusted))
		a := Advice{
			Task: c.Task, ModelID: c.ModelID, Instead: incumbent.ModelID,
			Difference: c.Adjusted - incumbent.Adjusted, Margin: stats.AnyTime(sd, float64(min(c.Sessions, incumbent.Sessions))),
		}
		if incumbent.CostPerSolved > 0 && c.Success > 0 {
			a.Saving = 1 - c.CostPerSolved/incumbent.CostPerSolved
		}
		switch {
		case a.Difference-a.Margin > 0:
			a.Kind = "better"
			a.Text = fmt.Sprintf("%s solves %.0f%% of these tasks and %s %.0f%%, at the same mix of difficulty.", c.ModelID, 100*c.Adjusted, incumbent.ModelID, 100*incumbent.Adjusted)
		case a.Difference-a.Margin > -tolerance && a.Saving >= cheaper:
			a.Kind = "cheaper"
			a.Text = fmt.Sprintf("%s does as well as %s and costs %.0f%% less per solved task.", c.ModelID, incumbent.ModelID, 100*a.Saving)
		case a.Difference > -tolerance && a.Saving >= cheaper:
			a.Kind = "promising"
			a.Text = fmt.Sprintf("%s solves %.0f%% of these tasks and %s %.0f%%, for %.0f%% less per solved task. The difference is still uncertain by %.0f points.",
				c.ModelID, 100*c.Adjusted, incumbent.ModelID, 100*incumbent.Adjusted, 100*a.Saving, 100*a.Margin)
			if hint == nil || a.Saving > hint.Saving {
				hint = &a
			}
			continue
		default:
			continue
		}
		out = append(out, a)
	}
	if len(out) == 0 && hint != nil {
		out = append(out, *hint)
	}
	slices.SortFunc(out, func(x, y Advice) int { return cmp.Compare(y.Difference, x.Difference) })
	return out
}
