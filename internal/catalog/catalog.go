package catalog

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// Lifecycle states of a model in this organisation.
const (
	Available  = "available"  // known, but not in use
	Trial      = "trial"      // gets a small share of low-risk work until there is evidence
	Approved   = "approved"   // the router may choose it
	Deprecated = "deprecated" // sessions that use it may finish; no new ones start
	Blocked    = "blocked"    // never used
)

// Lifecycles lists every state.
var Lifecycles = []string{Available, Trial, Approved, Deprecated, Blocked}

// ErrInvalid marks input that a caller can correct.
var ErrInvalid = errors.New("invalid model")

// Model is a catalogue entry with the organisation's decision about it.
type Model struct {
	ID        string           `db:"id" json:"id"`
	Lifecycle string           `db:"lifecycle" json:"lifecycle"`
	Note      string           `db:"note" json:"note"`
	DecidedBy string           `db:"decided_by" json:"decided_by"`
	Card      store.JSON[Card] `db:"card" json:"card"`
	AddedAt   store.Time       `db:"added_at" json:"added_at"`
	UpdatedAt store.Time       `db:"updated_at" json:"updated_at"`
}

// Catalog stores the models.
type Catalog struct{ db *store.DB }

// New returns the catalogue of a database.
func New(db *store.DB) *Catalog { return &Catalog{db} }

// List returns every model, newest release first.
func (c *Catalog) List(ctx context.Context) ([]Model, error) {
	models, err := store.Select[Model](ctx, c.db, `SELECT `+store.Columns[Model]()+` FROM models`)
	slices.SortFunc(models, func(a, b Model) int {
		if n := strings.Compare(b.Card.V.Released, a.Card.V.Released); n != 0 {
			return n
		}
		return strings.Compare(a.ID, b.ID)
	})
	return models, err
}

// EnsureSeed fills an empty catalogue from the embedded seed.
func (c *Catalog) EnsureSeed(ctx context.Context) error {
	var n int
	if err := store.Scalar(ctx, c.db, &n, `SELECT COUNT(*) FROM models`); err != nil || n > 0 {
		return err
	}
	cards, err := Seed()
	if err != nil {
		return err
	}
	_, err = c.Sync(ctx, "embedded seed", cards)
	return err
}

// Sync stores new and changed cards and returns the IDs of new models. Models
// that vanished from the source are kept, because agents may still use them,
// and cards that an administrator wrote are never replaced.
func (c *Catalog) Sync(ctx context.Context, source string, cards []Card) ([]string, error) {
	added := []string{}
	err := c.db.Change(ctx, func(tx *store.Tx) error {
		existing, err := store.Select[Model](ctx, tx, `SELECT `+store.Columns[Model]()+` FROM models`)
		if err != nil {
			return err
		}
		known := make(map[string]*Model, len(existing))
		for i := range existing {
			known[existing[i].ID] = &existing[i]
		}
		now := store.Now()
		var changed []Model
		for _, card := range cards {
			old := known[card.ID]
			switch {
			case old == nil:
				added = append(added, card.ID)
				changed = append(changed, Model{ID: card.ID, Lifecycle: Available, Card: store.JSON[Card]{V: card}, AddedAt: now, UpdatedAt: now})
			case !old.Card.V.Custom && !same(old.Card.V, card):
				old.Card.V, old.UpdatedAt = card, now
				changed = append(changed, *old)
			}
		}
		if len(changed) == 0 {
			return nil
		}
		if err := store.Upsert(ctx, tx, "models", "id", changed...); err != nil {
			return err
		}
		if err := store.Bump(ctx, tx); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Event{Kind: "catalog.sync", Actor: "system", Resource: "catalog", Detail: map[string]any{
			"source": source, "models": len(cards), "added": len(added), "updated": len(changed) - len(added),
		}})
	})
	return added, err
}

func same(a, b Card) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

// Decide sets the lifecycle state of a model.
func (c *Catalog) Decide(ctx context.Context, actor, id, state, note string) error {
	if !slices.Contains(Lifecycles, state) {
		return fmt.Errorf("%w: unknown lifecycle state %q", ErrInvalid, state)
	}
	return c.db.Change(ctx, func(tx *store.Tx) error { return Decide(ctx, tx, actor, id, state, note) })
}

// Decide is the transactional form of Catalog.Decide.
func Decide(ctx context.Context, tx *store.Tx, actor, id, state, note string) error {
	n, err := tx.Exec(ctx, `UPDATE models SET lifecycle = ?, note = ?, decided_by = ?, updated_at = ? WHERE id = ?`, state, note, actor, store.Now(), id)
	if err != nil {
		return err
	}
	if n == 0 {
		return store.ErrNotFound
	}
	if err := store.Bump(ctx, tx); err != nil {
		return err
	}
	return audit.Write(ctx, tx, audit.Event{Kind: "model.lifecycle", Actor: actor, Resource: "model:" + id, Detail: map[string]any{"state": state, "note": note}})
}

// PutCustom adds or replaces a card written by an administrator, for models
// that models.dev does not list, such as fine-tuned ones.
func (c *Catalog) PutCustom(ctx context.Context, actor string, card Card) error {
	card.ID = strings.ToLower(strings.TrimSpace(card.ID))
	card.Custom = true
	switch {
	case strings.Count(card.ID, "/") != 1 || strings.HasPrefix(card.ID, "/") || strings.HasSuffix(card.ID, "/") || strings.ContainsAny(card.ID, " \t\n"):
		return fmt.Errorf("%w: the ID must look like publisher/model", ErrInvalid)
	case card.Kind != Chat && card.Kind != Embedding:
		return fmt.Errorf("%w: kind must be %q or %q", ErrInvalid, Chat, Embedding)
	case card.License == "":
		return fmt.Errorf("%w: state the licence of the weights", ErrInvalid)
	}
	if card.Name == "" {
		card.Name = card.ID
	}
	if card.Released == "" {
		card.Released = time.Now().UTC().Format(time.DateOnly)
	}
	return c.db.Change(ctx, func(tx *store.Tx) error {
		now := store.Now()
		m, err := store.Get[Model](ctx, tx, `SELECT `+store.Columns[Model]()+` FROM models WHERE id = ?`, card.ID)
		if errors.Is(err, store.ErrNotFound) {
			m = Model{ID: card.ID, Lifecycle: Available, AddedAt: now}
		} else if err != nil {
			return err
		}
		m.Card.V, m.UpdatedAt = card, now
		if err := store.Upsert(ctx, tx, "models", "id", m); err != nil {
			return err
		}
		if err := store.Bump(ctx, tx); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Event{Kind: "model.custom", Actor: actor, Resource: "model:" + card.ID, Detail: map[string]any{"card": card}})
	})
}

// Upgrade suggests a newer model of the same family.
type Upgrade struct {
	From string  `json:"from"`
	To   string  `json:"to"`
	Gain float64 `json:"gain"` // expected change in success rate
}

// Upgrades compares the models in use with newer releases from the same
// family and publisher whose licence class is allowed.
func Upgrades(cards []Card, priors map[string]Prior, inUse []string, allowed []Class) []Upgrade {
	ix := NewIndex(cards)
	out := []Upgrade{}
	for _, id := range inUse {
		current := ix.Get(id)
		if current == nil || current.Family == "" {
			continue
		}
		best := Upgrade{From: id}
		for i := range cards {
			c := &cards[i]
			if c.Family != current.Family || c.Lab() != current.Lab() || c.Kind != current.Kind || c.Released <= current.Released ||
				!slices.Contains(allowed, c.Class()) || slices.Contains(inUse, c.ID) {
				continue
			}
			if gain := priors[c.ID].Skill[General] - priors[id].Skill[General]; gain > best.Gain {
				best.To, best.Gain = c.ID, gain
			}
		}
		if best.To != "" {
			out = append(out, best)
		}
	}
	return out
}
