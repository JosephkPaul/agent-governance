package report

import (
	"math"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

func TestReport(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		day := func(ago int) string { return time.Now().UTC().AddDate(0, 0, -ago).Format(time.DateOnly) }
		const million = 1_000_000
		rows := []row{
			{day(0), "a1", "strong", router.Writing, Totals{Calls: 1, TokensIn: million, TokensCached: million / 2, CostUSD: 5.5, TokensSaved: 1000, SavedUSD: 0.01}},
			{day(1), "a1", "cheap", router.Writing, Totals{Calls: 3, TokensIn: 3 * million, CostUSD: 3}},
			{day(6), "a2", "cheap", router.Question, Totals{Calls: 2, TokensIn: 2 * million, CostUSD: 2}},
			{day(3), "a1", "vectors", router.Writing, Totals{Calls: 1, TokensIn: 90 * million, CostUSD: 1}},
			{day(7), "a2", "cheap", router.Question, Totals{Calls: 9, TokensIn: million, CostUSD: 1}},
			{day(14), "a2", "cheap", router.Question, Totals{Calls: 9, CostUSD: 1}}, // before both periods
		}
		if err := store.Insert(t.Context(), db, "usage_daily", rows...); err != nil {
			t.Fatal(err)
		}
		model := func(id string, skill, in, cached float64, rules *control.Snapshot) {
			m := &catalog.Model{ID: id, Lifecycle: catalog.Approved, Card: store.JSON[catalog.Card]{V: catalog.Card{ID: id, Name: id, Kind: catalog.Chat}}}
			rules.Models[id] = m
			rules.Priors[id] = catalog.Prior{Weight: 10, Skill: map[string]float64{catalog.General: skill}}
			rules.Deployments[id] = &control.Deployment{Deployment: backend.Deployment{ModelID: id, Price: store.JSON[catalog.Price]{V: catalog.Price{In: in, Cached: cached}}}, Model: m}
		}
		rules := &control.Snapshot{
			Agents: map[string]*registry.Agent{"a1": {Spec: store.JSON[registry.Spec]{V: registry.Spec{Name: "One"}}}},
			Models: make(map[string]*catalog.Model), Priors: make(map[string]catalog.Prior), Deployments: make(map[string]*control.Deployment),
		}
		model("strong", 0.9, 10, 1, rules)
		model("cheap", 0.7, 1, 1, rules)
		model("unused", 0.99, 100, 100, rules)
		model("vectors", 0.99, 0.01, 0.01, rules)
		rules.Models["vectors"].Card.V.Kind = catalog.Embedding

		u, err := Of(t.Context(), db, rules, router.NewArms(db), 7, "")
		if err != nil {
			t.Fatal(err)
		}
		if u.Total.Calls != 7 || u.Previous.Calls != 9 || len(u.Daily) != 7 || u.Daily[6].Calls != 1 || u.Daily[0].Calls != 2 || u.Daily[4].Calls != 0 {
			t.Errorf("wrong periods: %+v", u)
		}
		if u.Agents[0].Key != "a1" || u.Agents[0].Name != "One" || u.Models[0].Key != "strong" || len(u.Tasks) != 2 {
			t.Errorf("wrong groups: %+v %+v", u.Agents, u.Models)
		}
		// Half a million cached tokens at 9 dollars less per million. The strong
		// model would have cost 55 for new and 0.5 for cached input.
		want := Savings{ShortenedUSD: 0.01, CachedUSD: 4.5, Reference: "strong", Without: 55.5, RoutedUSD: 45}
		if got := u.Savings; got.Reference != want.Reference || math.Abs(got.CachedUSD-want.CachedUSD)+math.Abs(got.Without-want.Without)+math.Abs(got.RoutedUSD-want.RoutedUSD) > 1e-9 {
			t.Errorf("got %+v, want %+v", got, want)
		}
		one, err := Of(t.Context(), db, rules, router.NewArms(db), 7, "a2")
		if err != nil || one.Total.Calls != 2 || len(one.Agents) != 1 {
			t.Errorf("wrong report of one agent: %+v, %v", one.Total, err)
		}
	})
}
