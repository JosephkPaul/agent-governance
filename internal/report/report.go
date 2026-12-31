// Package report adds up what agents have used and what the platform has saved.
package report

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Totals are sums of the daily counters.
type Totals struct {
	Calls        int64   `db:"calls" json:"calls"`
	Errors       int64   `db:"errors" json:"errors"`
	Denied       int64   `db:"denied" json:"denied"`
	ToolCalls    int64   `db:"tool_calls" json:"tool_calls"`
	TokensIn     int64   `db:"tokens_in" json:"tokens_in"`
	TokensCached int64   `db:"tokens_cached" json:"tokens_cached"`
	TokensOut    int64   `db:"tokens_out" json:"tokens_out"`
	TokensSaved  int64   `db:"tokens_saved" json:"tokens_saved"`
	CostUSD      float64 `db:"cost_usd" json:"cost_usd"`
	SavedUSD     float64 `db:"saved_usd" json:"saved_usd"`
}

func (t *Totals) add(o Totals) {
	t.Calls, t.Errors, t.Denied, t.ToolCalls = t.Calls+o.Calls, t.Errors+o.Errors, t.Denied+o.Denied, t.ToolCalls+o.ToolCalls
	t.TokensIn, t.TokensCached = t.TokensIn+o.TokensIn, t.TokensCached+o.TokensCached
	t.TokensOut, t.TokensSaved = t.TokensOut+o.TokensOut, t.TokensSaved+o.TokensSaved
	t.CostUSD, t.SavedUSD = t.CostUSD+o.CostUSD, t.SavedUSD+o.SavedUSD
}

// Group is the usage of one agent, model, task, or day.
type Group struct {
	Key  string `json:"key"`
	Name string `json:"name,omitzero"`
	Totals
}

// Usage is a report over some days.
type Usage struct {
	Days     int     `json:"days"`
	Total    Totals  `json:"total"`
	Previous Totals  `json:"previous"` // the same number of days before
	Daily    []Group `json:"daily"`    // one entry for each day, also for quiet ones
	Agents   []Group `json:"agents"`
	Models   []Group `json:"models"`
	Tasks    []Group `json:"tasks"`
	Savings  Savings `json:"savings"`
}

// Savings says what the platform's measures were worth. Shortening and caching
// are measured. Routing is a comparison with something that did not happen.
type Savings struct {
	ShortenedUSD float64 `json:"shortened_usd"` // tokens that were never sent
	CachedUSD    float64 `json:"cached_usd"`    // tokens that servers read from their prompt cache
	RoutedUSD    float64 `json:"routed_usd"`    // compared with sending everything to Reference
	Reference    string  `json:"reference"`     // the approved model in use that does best on this work
	Without      float64 `json:"without_usd"`   // what Reference would have cost
}

type row struct {
	Day     string `db:"day"`
	AgentID string `db:"agent_id"`
	ModelID string `db:"model_id"`
	Task    string `db:"task"`
	Totals
}

const maxDays = 366

// Of reports the usage of the last days, of one agent or of all. The arms say
// which model does best, for the comparison of costs.
func Of(ctx context.Context, q store.Queryer, rules *control.Snapshot, arms *router.Arms, days int, agentID string) (Usage, error) {
	days = min(max(days, 1), maxDays)
	today := time.Now().UTC()
	day := func(ago int) string { return today.AddDate(0, 0, -ago).Format(time.DateOnly) }
	where, args := "day >= ?", []any{day(2*days - 1)}
	if agentID != "" {
		where, args = where+" AND agent_id = ?", append(args, agentID)
	}
	rows, err := store.Select[row](ctx, q, `SELECT `+store.Columns[row]()+` FROM usage_daily WHERE `+where, args...)
	if err != nil {
		return Usage{}, err
	}
	u := Usage{Days: days, Daily: make([]Group, days)}
	index := make(map[string]int)
	for i := range u.Daily {
		u.Daily[i].Key = day(days - 1 - i)
		index[u.Daily[i].Key] = i
	}
	agents, models, tasks := make(map[string]*Totals), make(map[string]*Totals), make(map[string]*Totals)
	collect := func(m map[string]*Totals, key string, t Totals) {
		if m[key] == nil {
			m[key] = new(Totals)
		}
		m[key].add(t)
	}
	for _, r := range rows {
		i, recent := index[r.Day]
		if !recent {
			u.Previous.add(r.Totals)
			continue
		}
		u.Total.add(r.Totals)
		u.Daily[i].add(r.Totals)
		collect(agents, r.AgentID, r.Totals)
		if r.ModelID != "" {
			collect(models, r.ModelID, r.Totals)
		}
		if r.Task != "" {
			collect(tasks, r.Task, r.Totals)
		}
	}
	u.Agents = ranked(agents, func(id string) string {
		if a := rules.Agents[id]; a != nil {
			return a.Spec.V.Name
		}
		return ""
	})
	u.Models = ranked(models, func(id string) string {
		if m := rules.Models[id]; m != nil {
			return m.Card.V.Name
		}
		return ""
	})
	u.Tasks = ranked(tasks, func(string) string { return "" })
	u.Savings = savings(rules, arms, u)
	return u, nil
}

// ranked sorts groups by cost and then by tokens, because local models are
// often free.
func ranked(m map[string]*Totals, name func(string) string) []Group {
	out := make([]Group, 0, len(m))
	for key, t := range m {
		out = append(out, Group{Key: key, Name: name(key), Totals: *t})
	}
	slices.SortFunc(out, func(a, b Group) int {
		return cmp.Or(cmp.Compare(b.CostUSD, a.CostUSD), cmp.Compare(b.TokensIn+b.TokensOut, a.TokensIn+a.TokensOut), cmp.Compare(a.Key, b.Key))
	})
	return out
}

func savings(rules *control.Snapshot, arms *router.Arms, u Usage) Savings {
	s := Savings{ShortenedUSD: u.Total.SavedUSD}
	prices := make(map[string]catalog.Price) // the lowest price at which a model is offered here
	for _, d := range rules.Deployments {
		if p, ok := prices[d.ModelID]; !ok || d.Price.V.In+d.Price.V.Out < p.In+p.Out {
			prices[d.ModelID] = d.Price.V
		}
	}
	best, work := -1.0, Totals{}
	for _, used := range u.Models {
		m := rules.Models[used.Key]
		if m != nil && m.Card.V.Kind != catalog.Chat {
			continue // no chat model could have done this work
		}
		work.add(used.Totals)
		if _, offered := prices[used.Key]; !offered || m == nil || m.Lifecycle != catalog.Approved {
			continue
		}
		solved := 0.0 // of the work in this period, if this model had done all of it
		for _, t := range u.Tasks {
			solved += float64(t.Calls) * arms.Belief(t.Key, m.ID, rules.Priors[m.ID]).Mean
		}
		if solved > best {
			best, s.Reference = solved, m.ID
		}
	}
	for _, m := range u.Models {
		if p, ok := prices[m.Key]; ok {
			s.CachedUSD += float64(m.TokensCached) * max(p.In-p.Cached, 0) / 1e6
		}
	}
	if s.Reference != "" {
		s.Without = router.Cost(prices[s.Reference], router.Load{In: work.TokensIn, Cached: work.TokensCached, Out: work.TokensOut})
		s.RoutedUSD = s.Without - work.CostUSD
	}
	return s
}
