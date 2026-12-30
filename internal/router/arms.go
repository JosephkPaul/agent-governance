package router

import (
	"context"
	"math"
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

// Observe adds an outcome between 0 and 1. The weight says how far the source
// of the outcome can be trusted.
func Observe(ctx context.Context, tx *store.Tx, task, model string, value, weight float64) error {
	if _, err := tx.Exec(ctx, `UPDATE arms SET weight = weight * ?, total = total * ? WHERE task = ?`, discount, discount, task); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO arms (task, model_id, weight, total, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (task, model_id) DO UPDATE SET weight = arms.weight + excluded.weight, total = arms.total + excluded.total, updated_at = excluded.updated_at`,
		task, model, weight, weight*value, store.Now())
	return err
}

// Correct changes the evidence without letting older outcomes fade, to take
// back an outcome that was reported by mistake.
func Correct(ctx context.Context, tx *store.Tx, task, model string, weight, total float64) error {
	_, err := tx.Exec(ctx, `UPDATE arms SET weight = CASE WHEN weight + ? > 0 THEN weight + ? ELSE 0 END, total = CASE WHEN total + ? > 0 THEN total + ? ELSE 0 END
		WHERE task = ? AND model_id = ?`, weight, weight, total, total, task, model)
	return err
}

// Belief is what the platform expects of a model on a task type.
type Belief struct {
	Mean     float64 `json:"mean"`     // expected success rate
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
		Mean:     (strength*mean + c.Total) / (strength + c.Weight),
		Variance: outcomeVariance / (strength + c.Weight),
		Evidence: c.Weight,
	}
}

// difficulty turns the success rate on typical tasks into one for easier or
// harder tasks: nearly every model solves an easy task, and hard tasks spread
// the models further apart.
func difficulty(mean float64, complexity string) float64 {
	switch complexity {
	case Low:
		return math.Pow(mean, 0.4)
	case High:
		return math.Pow(mean, 1.6)
	}
	return mean
}
