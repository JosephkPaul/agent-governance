package learn

import (
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/store/storetest"
)

func start(t *testing.T, db *store.DB, model, signal string) *session.Session {
	t.Helper()
	s := session.New("agt_1", "x")
	s.Task, s.Complexity, s.ModelID, s.State.V.Signal = router.CodeEdit, router.Medium, model, signal
	err := db.Tx(t.Context(), func(tx *store.Tx) error {
		return session.Record(t.Context(), tx, s, session.Delta{Steps: 4, CostUSD: 0.2, Tokens: llm.Tokens{In: 10}})
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := session.Get(t.Context(), db, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	return &stored
}

func report(t *testing.T, db *store.DB, s *session.Session, tier, source string, value float64) error {
	t.Helper()
	err := db.Tx(t.Context(), func(tx *store.Tx) error { return Report(t.Context(), tx, s, tier, source, value, "") })
	if err == nil {
		if *s, err = session.Get(t.Context(), db, s.ID); err != nil {
			t.Fatal(err)
		}
	}
	return err
}

func evidence(t *testing.T, db *store.DB, model string) router.Belief {
	t.Helper()
	arms := router.NewArms(db)
	if err := arms.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	return arms.Belief(router.CodeEdit, model, catalog.Prior{})
}

func TestReportsTeachTheRouter(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		s := start(t, db, "a/good", "")
		if err := report(t, db, s, Behaviour, "session", 0); err != nil {
			t.Fatal(err)
		}
		if err := report(t, db, s, Verified, "ci", 1); err != nil {
			t.Fatal(err)
		}
		if s.Outcome != 1 || s.OutcomeTier != Verified {
			t.Errorf("got outcome %v from %q, want the verified one", s.Outcome, s.OutcomeTier)
		}
		if err := report(t, db, s, Human, "jo", 0); err != nil {
			t.Fatal(err)
		}
		if s.Outcome != 1 {
			t.Error("a weaker source must not replace a verified outcome")
		}
		before := evidence(t, db, "a/good")
		if err := report(t, db, s, Verified, "ci", 0); err != nil {
			t.Fatal(err)
		}
		after := evidence(t, db, "a/good")
		if after.Mean >= before.Mean || math.Abs(after.Evidence-before.Evidence) > 0.02 {
			t.Errorf("a corrected report must replace the first: %+v, then %+v", before, after)
		}
		for _, bad := range []struct {
			tier, source string
			value        float64
		}{{"guess", "x", 1}, {Human, "", 1}, {Human, "x", 1.5}, {Human, "x", math.NaN()}} {
			if err := report(t, db, s, bad.tier, bad.source, bad.value); !errors.Is(err, ErrInvalid) {
				t.Errorf("%+v: got %v", bad, err)
			}
		}
	})
}

// A model must not look good because its hard work is taken away from it, and
// the one that takes over must not look bad because it gets nothing else.
func TestStuckModelHasFailed(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		untouched := evidence(t, db, "a/strong")
		for _, solved := range []float64{1, 0, 1, 0} {
			s := start(t, db, "a/weak", "")
			err := db.Tx(t.Context(), func(tx *store.Tx) error {
				if err := Abandoned(t.Context(), tx, s, "a/weak", "stuck"); err != nil {
					return err
				}
				s.ModelID, s.State.V.Stuck = "a/strong", "a/weak"
				return session.Record(t.Context(), tx, s, session.Delta{Steps: 1, Switches: 1})
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, tier := range []string{Human, Verified, Verified, Judge} {
				if err := report(t, db, s, tier, "from "+tier, solved); err != nil {
					t.Fatal(err)
				}
			}
			if s.Outcome != solved || s.OutcomeTier != Verified {
				t.Errorf("the session has the outcome %v from %q", s.Outcome, s.OutcomeTier)
			}
		}
		if weak := evidence(t, db, "a/weak"); weak.Evidence < 3.9 || weak.Evidence > 4 || weak.Mean >= untouched.Mean {
			t.Errorf("four failures count as %+v", weak)
		}
		if strong := evidence(t, db, "a/strong"); strong != untouched {
			t.Errorf("work that was taken over changed the belief from %+v to %+v", untouched, strong)
		}
		a, err := Analyse(t.Context(), db, router.NewArms(db), nil, 30)
		if err != nil || len(a.Cells) != 1 || a.Cells[0].ModelID != "a/weak" || a.Cells[0].Sessions != 4 || a.Cells[0].Success != 0 {
			t.Errorf("got %+v, %v", a.Cells, err)
		}
	})
}

func TestBehaviour(t *testing.T) {
	db := storetest.Open(t)
	passed, failed, unknown := start(t, db, "a/m", session.Passed), start(t, db, "a/m", session.Failed), start(t, db, "a/m", "")
	if n, err := JudgeByBehaviour(t.Context(), db); n != 0 || err != nil {
		t.Errorf("judged %d running sessions, %v", n, err)
	}
	if _, err := db.Exec(t.Context(), `UPDATE sessions SET last_at = ?`, store.At(time.Now().Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if n, err := JudgeByBehaviour(t.Context(), db); n != 2 || err != nil {
		t.Errorf("judged %d sessions, %v, want 2", n, err)
	}
	for s, want := range map[*session.Session]string{passed: "1 behaviour", failed: "0 behaviour", unknown: "0 "} {
		got, _ := session.Get(t.Context(), db, s.ID)
		if fmt.Sprintf("%v %s", got.Outcome, got.OutcomeTier) != want {
			t.Errorf("got %v from %q, want %q", got.Outcome, got.OutcomeTier, want)
		}
	}
}

// outcomes stores n outcomes of which the given share is a success.
func outcomes(t *testing.T, db *store.DB, model, complexity string, n int, success, cost float64) {
	t.Helper()
	rows := make([]Outcome, n)
	for i := range rows {
		value := 0.0
		if float64(i) < success*float64(n) {
			value = 1
		}
		id := fmt.Sprintf("%s %s %d", model, complexity, i)
		rows[i] = Outcome{ID: id, At: store.Now(), SessionID: id, Task: router.CodeEdit, Complexity: complexity, ModelID: model, Tier: Verified, Source: "ci", Value: value, CostUSD: cost, Steps: 3}
	}
	if err := store.Insert(t.Context(), db, "outcomes", rows...); err != nil {
		t.Fatal(err)
	}
}

// The small model looks far better on the raw numbers, because it gets the
// easy work. At the same mix of difficulty the large one is better.
func TestAnalysisAdjustsForDifficulty(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.DB) {
		outcomes(t, db, "x/small", router.Low, 1810, 0.90, 0.01)
		outcomes(t, db, "x/small", router.High, 200, 0.40, 0.01)
		outcomes(t, db, "x/large", router.Low, 200, 0.94, 0.05)
		outcomes(t, db, "x/large", router.High, 1800, 0.55, 0.05)
		a, err := Analyse(t.Context(), db, router.NewArms(db), nil, 30)
		if err != nil {
			t.Fatal(err)
		}
		if len(a.Cells) != 2 || a.Cells[0].Success < 0.8 || a.Cells[1].Success > 0.6 {
			t.Fatalf("got %+v", a.Cells)
		}
		if len(a.Advice) != 1 || a.Advice[0].Kind != "better" || a.Advice[0].ModelID != "x/large" || a.Advice[0].Instead != "x/small" {
			t.Errorf("got %+v", a.Advice)
		}
	})
}

func TestAnalysisFindsCheaperModelsAndWaits(t *testing.T) {
	db := storetest.Open(t)
	outcomes(t, db, "x/dear", router.Medium, 1500, 0.8, 0.10)
	outcomes(t, db, "x/cheap", router.Medium, 1400, 0.82, 0.02)
	outcomes(t, db, "x/new", router.Medium, 12, 1, 0.01)
	a, err := Analyse(t.Context(), db, router.NewArms(db), nil, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Advice) != 1 || a.Advice[0].Kind != "cheaper" || a.Advice[0].ModelID != "x/cheap" || a.Advice[0].Saving < 0.75 {
		t.Errorf("got %+v", a.Advice)
	}
	other := storetest.Open(t)
	outcomes(t, other, "x/new", router.Medium, 12, 1, 0.01)
	if a, _ = Analyse(t.Context(), other, router.NewArms(other), nil, 30); len(a.Advice) != 1 || a.Advice[0].Kind != "wait" {
		t.Errorf("got %+v", a.Advice)
	}
}

// Failures are cheap. A model that solved nothing is not a saving.
func TestAModelWithoutSuccessSavesNothing(t *testing.T) {
	for _, a := range advise([]Cell{
		{Task: "writing", ModelID: "x/weak", Sessions: 900, Success: 0.02, Adjusted: 0.02, CostPerSolved: 5, Enough: true},
		{Task: "writing", ModelID: "x/hopeless", Sessions: 800, Enough: true},
	}) {
		t.Errorf("got the advice %+v", a)
	}
}

func TestASessionCountsOnce(t *testing.T) {
	db := storetest.Open(t)
	s := start(t, db, "a/m", "")
	for tier, value := range map[string]float64{Verified: 1, Human: 0, Behaviour: 0} {
		if err := report(t, db, s, tier, "from "+tier, value); err != nil {
			t.Fatal(err)
		}
	}
	a, err := Analyse(t.Context(), db, router.NewArms(db), nil, 30)
	if err != nil || len(a.Cells) != 1 || a.Cells[0].Sessions != 1 || a.Cells[0].Success != 1 || a.Cells[0].Signals != 0 {
		t.Errorf("got %+v, %v", a.Cells, err)
	}
}
