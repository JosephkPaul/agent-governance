package router

import (
	"context"
	"sync"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

const (
	// discount makes old outcomes fade: after 231 newer outcomes of the same
	// task type an outcome counts half. Models change behind their names, and
	// so does the work.
	discount = 0.997
	// variance of a pass/fail outcome at its most uncertain.
	outcomeVariance = 0.25
	// poolWeight is how much evidence from other task types it takes to shift
	// the expectation for a type that has none.
	poolWeight = 20
)

// arm is the evidence for one model on one task type.
type arm struct {
	Task      string     `db:"task"`
	ModelID   string     `db:"model_id"`
	Weight    float64    `db:"weight"`
	Total     float64    `db:"total"`
	UpdatedAt store.Time `db:"updated_at"`
}

type armKey struct{ task, model string }

// Arms holds the discounted evidence for every task type and model.
type Arms struct {
	db   *store.DB
	mu   sync.RWMutex
	arms map[armKey]arm
}

// NewArms returns an empty collection; call Load to read the stored evidence.
func NewArms(db *store.DB) *Arms { return &Arms{db: db, arms: make(map[armKey]arm)} }

// Load reads the evidence from the database.
func (a *Arms) Load(ctx context.Context) error {
	rows, err := store.Select[arm](ctx, a.db, `SELECT * FROM arms`)
	if err != nil {
		return err
	}
	arms := make(map[armKey]arm, len(rows))
	for _, r := range rows {
		arms[armKey{r.Task, r.ModelID}] = r
	}
	a.mu.Lock()
	a.arms = arms
	a.mu.Unlock()
	return nil
}

// Evidence is the outcome of a session.
type Evidence struct {
	Task, ModelID, Complexity string
	Value                     float64 // how well it went, from 0 to 1
	Trust                     float64 // how far the source of the outcome can be trusted
}

// level says how the tasks of one complexity differ from typical ones. A model
// that solves typical tasks with probability m solves these with m^exponent:
// nearly every model solves an easy task, and hard ones spread the models
// further apart.
type level struct{ exponent, shift float64 }

func levelOf(complexity string) level {
	switch complexity {
	case Low:
		return level{0.4, -0.21}
	case High:
		return level{1.6, 0.15}
	}
	return level{1, 0}
}

// weigh converts an outcome into evidence about typical tasks. Without that, a
// model would look good because it gets the easy work. As evidence about m, a
// success multiplies a beta distribution by m^exponent. A failure multiplies
// it by 1-m^exponent, which is close to (1-m)*m^shift: with these shifts, the
// estimate stays within 0.02 of rates between 0.2 and 1.
func (e Evidence) weigh() (weight, total float64) {
	l := levelOf(e.Complexity)
	solved, failed := e.Trust*e.Value, e.Trust*(1-e.Value)
	total = solved*l.exponent + failed*l.shift
	return total + failed, total
}

// Observe adds an outcome.
func Observe(ctx context.Context, tx *store.Tx, e Evidence) error {
	if _, err := tx.Exec(ctx, `UPDATE arms SET weight = weight * ?, total = total * ? WHERE task = ?`, discount, discount, e.Task); err != nil {
		return err
	}
	weight, total := e.weigh()
	_, err := tx.Exec(ctx, `INSERT INTO arms (task, model_id, weight, total, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (task, model_id) DO UPDATE SET weight = arms.weight + excluded.weight, total = arms.total + excluded.total, updated_at = excluded.updated_at`,
		e.Task, e.ModelID, weight, total, store.Now())
	return err
}

// Correct changes how far an outcome counts that was added before. A negative
// trust takes it back.
func Correct(ctx context.Context, tx *store.Tx, e Evidence) error {
	weight, total := e.weigh()
	_, err := tx.Exec(ctx, `UPDATE arms SET weight = CASE WHEN weight + ? > 0 THEN weight + ? ELSE 0 END, total = CASE WHEN weight + ? > 0 THEN total + ? ELSE 0 END
		WHERE task = ? AND model_id = ?`, weight, weight, weight, total, e.Task, e.ModelID)
	return err
}

// Belief is what the platform expects of a model on a task type.
type Belief struct {
	Mean     float64 `json:"mean"`     // expected success rate on typical tasks
	Variance float64 `json:"variance"` // uncertainty of that rate
	Evidence float64 `json:"evidence"` // weight of own outcomes behind it
}

// Belief combines published results with the outcomes seen here.
func (a *Arms) Belief(task, model string, prior catalog.Prior) Belief {
	a.mu.RLock()
	defer a.mu.RUnlock()
	expected := func(task string) float64 {
		if v, ok := prior.Skill[SkillFor(task)]; ok {
			return v
		}
		return 0.5
	}
	// A model that does better or worse than its benchmarks on other tasks
	// will probably do so on this one too.
	surprise, weight := 0.0, float64(poolWeight)
	for _, t := range Tasks {
		if c, ok := a.arms[armKey{t, model}]; ok && t != task {
			surprise += c.Total - c.Weight*expected(t)
			weight += c.Weight
		}
	}
	mean := min(max(expected(task)+surprise/weight, 0.02), 0.98)
	strength := max(prior.Weight, 1)
	c := a.arms[armKey{task, model}]
	return Belief{
		Mean:     min(max((strength*mean+c.Total)/(strength+c.Weight), 0.01), 0.99),
		Variance: outcomeVariance / (strength + c.Weight),
		Evidence: c.Weight,
	}
}
