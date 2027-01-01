// Package tokens estimates token counts without a model's tokenizer.
//
// The usual rule of four characters per token is wrong by half for logs and by
// more for many languages, because the error depends on what the text is made
// of. The estimator therefore counts characters by class and learns, per
// model, how many tokens each class costs from the usage that backends report.
package tokens

import (
	"context"
	"math"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/JosephkPaul/agent-governance/internal/stats"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Character classes.
const (
	letters = iota
	digits
	punctuation
	spaces     // single spaces between words
	whitespace // runs of spaces, and line breaks
	cjk
	latinExtended
	other
	pictures // whole ones
	classes
)

// Counts holds the number of characters per class.
type Counts [classes]float64

// Pictures returns the count of a number of pictures.
func Pictures(n int) Counts { return Counts{pictures: float64(n)} }

// Count classifies the characters of the texts.
func Count(texts ...string) Counts {
	var c Counts
	for _, s := range texts {
		space := false
		for i := 0; i < len(s); {
			b := s[i]
			if b >= utf8.RuneSelf {
				r, n := utf8.DecodeRuneInString(s[i:])
				i += n
				space = false
				switch {
				case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul):
					c[cjk]++
				case unicode.Is(unicode.Latin, r):
					c[latinExtended]++
				default:
					c[other]++
				}
				continue
			}
			i++
			switch {
			case b|0x20 >= 'a' && b|0x20 <= 'z':
				c[letters]++
			case b >= '0' && b <= '9':
				c[digits]++
			case b == ' ' && !space:
				c[spaces]++
				space = true
				continue
			case b == ' ' || b == '\n' || b == '\t' || b == '\r':
				c[whitespace]++
			default:
				c[punctuation]++
			}
			space = false
		}
	}
	return c
}

// Add returns the sum of two counts.
func (c Counts) Add(d Counts) Counts {
	for i := range c {
		c[i] += d[i]
	}
	return c
}

// Sub returns the difference of two counts.
func (c Counts) Sub(d Counts) Counts {
	for i := range c {
		c[i] -= d[i]
	}
	return c
}

func (c Counts) total() float64 {
	sum := 0.0
	for _, n := range c {
		sum += n
	}
	return sum
}

func (c Counts) times(weights []float64) float64 {
	sum := 0.0
	for i, n := range c {
		sum += weights[i] * n
	}
	return sum
}

// typical is the cost in tokens per character of each class, averaged over
// the tokenizers of four open model families. For a picture, models need from
// 250 to 2,500 tokens.
var typical = []float64{1 / 4.5, 1 / 1.6, 1 / 1.6, 0.02, 0.35, 1 / 1.7, 1 / 2.2, 1 / 2.2, 1000}

const (
	perMessage   = 5 // tokens that the chat template adds around a message
	minSamples   = 10
	decay        = 0.995
	minTextChars = 200 // shorter requests are dominated by the template
)

// Estimator learns the token cost per character class of each model.
type Estimator struct {
	mu     sync.RWMutex
	models map[string]*model
}

type model struct {
	fit     *stats.Ridge
	weights []float64
	dirty   bool
}

// NewEstimator returns an estimator without any observations.
func NewEstimator() *Estimator { return &Estimator{models: make(map[string]*model)} }

// Estimate returns the expected number of prompt tokens.
func (e *Estimator) Estimate(modelID string, c Counts, messages int) int64 {
	w := typical
	e.mu.RLock()
	if m := e.models[modelID]; m != nil && m.fit.N >= minSamples {
		w = m.weights
	}
	e.mu.RUnlock()
	return int64(math.Ceil(max(c.times(w)+float64(messages*perMessage), 0)))
}

// Learn compares a request with the prompt tokens the backend counted. It
// ignores counts that no tokenizer can have made: some servers report only the
// part of a prompt that they had not cached.
func (e *Estimator) Learn(modelID string, c Counts, messages int, counted int64) {
	chars := c.total()
	billed := float64(counted - int64(messages*perMessage))
	if chars < minTextChars || billed < c.times(typical)/3 || billed > 3*chars {
		return
	}
	x := make([]float64, classes)
	for i, n := range c {
		x[i] = 100 * n / chars
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.models[modelID]
	if m == nil {
		m = &model{fit: stats.NewRidge(classes)}
		e.models[modelID] = m
	}
	m.fit.Add(x, 100*billed/chars, decay)
	m.weights = m.fit.Fit(typical, 1)
	m.dirty = true
}

type row struct {
	ModelID   string                  `db:"model_id"`
	State     store.JSON[stats.Ridge] `db:"state"`
	UpdatedAt store.Time              `db:"updated_at"`
}

// Load reads what earlier runs learned.
func (e *Estimator) Load(ctx context.Context, db *store.DB) error {
	rows, err := store.Select[row](ctx, db, `SELECT * FROM estimators`)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range rows {
		if fit := r.State.V; fit.Dim == classes && len(fit.Gram) == classes*classes && len(fit.Cross) == classes {
			e.models[r.ModelID] = &model{fit: &fit, weights: fit.Fit(typical, 1)}
		}
	}
	return nil
}

// Save stores what changed since the last call.
func (e *Estimator) Save(ctx context.Context, db *store.DB) error {
	e.mu.Lock()
	var rows []row
	for id, m := range e.models {
		if m.dirty {
			fit := *m.fit
			fit.Gram, fit.Cross = append([]float64(nil), fit.Gram...), append([]float64(nil), fit.Cross...)
			rows = append(rows, row{id, store.JSON[stats.Ridge]{V: fit}, store.Now()})
			m.dirty = false
		}
	}
	e.mu.Unlock()
	if len(rows) == 0 {
		return nil
	}
	return store.Upsert(ctx, db, "estimators", "model_id", rows...)
}
