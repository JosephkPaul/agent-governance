package backend

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// ollamaDefaultContext is what Ollama gives a model on most machines unless
// OLLAMA_CONTEXT_LENGTH says otherwise. Ollama silently drops the start of a
// longer prompt, so assuming more would lose context without an error.
const ollamaDefaultContext = 4096

// offer is a model that a server lists.
type offer struct {
	name      string
	context   int64
	embedding bool
	loaded    bool
	images    bool
	noTools   bool // the server says that the model cannot call tools
}

// probe is the result of asking one server.
type probe struct {
	backend Backend
	offers  []offer
	err     error
}

// Refresh asks every enabled server for its models and stores what changed.
// It reports whether anything did.
func (m *Manager) Refresh(ctx context.Context) (bool, error) {
	backends, err := m.List(ctx)
	if err != nil {
		return false, err
	}
	probes := make([]probe, len(backends))
	var wg sync.WaitGroup
	for i, b := range backends {
		probes[i].backend = b
		if b.Enabled {
			wg.Go(func() { probes[i].offers, probes[i].err = m.ask(ctx, &b) })
		}
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	changed := false
	err = m.db.Tx(ctx, func(tx *store.Tx) error {
		s, err := newSync(ctx, tx)
		if err != nil {
			return err
		}
		for _, p := range probes {
			if p.backend.Enabled {
				if err := s.apply(ctx, p); err != nil {
					return err
				}
			}
		}
		changed = s.changed
		if changed {
			return store.Bump(ctx, tx)
		}
		return nil
	})
	return changed, err
}

func (m *Manager) ask(ctx context.Context, b *Backend) ([]offer, error) {
	key, err := m.APIKey(b)
	if err != nil {
		return nil, err
	}
	if b.Kind == Ollama {
		return m.askOllama(ctx, b, key)
	}
	var list struct {
		Data []struct {
			ID            string `json:"id"`
			MaxModelLen   int64  `json:"max_model_len"`  // vLLM, SGLang
			ContextLength int64  `json:"context_length"` // OpenRouter and others
			Meta          struct {
				Context int64 `json:"n_ctx"` // llama.cpp
			} `json:"meta"`
		} `json:"data"`
	}
	if err := m.call(ctx, b, key, http.MethodGet, "/v1/models", nil, &list); err != nil {
		return nil, err
	}
	offers := make([]offer, 0, len(list.Data))
	for _, d := range list.Data {
		offers = append(offers, offer{name: d.ID, context: max(d.MaxModelLen, d.ContextLength, d.Meta.Context), loaded: true})
	}
	return offers, nil
}

func (m *Manager) askOllama(ctx context.Context, b *Backend, key string) ([]offer, error) {
	var tags struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := m.call(ctx, b, key, http.MethodGet, "/api/tags", nil, &tags); err != nil {
		return nil, err
	}
	var running struct {
		Models []struct {
			Name    string `json:"name"`
			Context int64  `json:"context_length"`
		} `json:"models"`
	}
	if err := m.call(ctx, b, key, http.MethodGet, "/api/ps", nil, &running); err != nil {
		return nil, err
	}
	offers := make([]offer, 0, len(tags.Models))
	for _, t := range tags.Models {
		o := offer{name: t.Name, context: ollamaDefaultContext}
		for _, r := range running.Models {
			if r.Name == t.Name {
				o.loaded, o.context = true, max(r.Context, o.context)
			}
		}
		var show struct {
			Capabilities []string `json:"capabilities"`
		}
		if err := m.call(ctx, b, key, http.MethodPost, "/api/show", map[string]string{"model": t.Name}, &show); err != nil {
			return nil, err
		}
		can := func(what string) bool { return slices.Contains(show.Capabilities, what) }
		o.embedding, o.images = can("embedding") && !can("completion"), can("vision")
		o.noTools = len(show.Capabilities) > 0 && !can("tools")
		offers = append(offers, o)
	}
	return offers, nil
}

func (m *Manager) call(ctx context.Context, b *Backend, key, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.BaseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := m.outside
	if b.inside() {
		client = m.inside
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck // read errors surface below
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the server answered %s", resp.Status)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errors.New("the server did not answer with a model list")
	}
	return nil
}

// synchroniser writes probe results. It works on data read inside the
// transaction, so replicas that probe at the same time do not collide.
type synchroniser struct {
	tx          *store.Tx
	models      map[string]*catalog.Model
	index       *catalog.Index
	deployments map[string]Deployment // by backend ID and upstream name
	first       map[string]bool       // kinds of model that nobody has decided about yet
	changed     bool
}

func newSync(ctx context.Context, tx *store.Tx) (*synchroniser, error) {
	models, err := store.Select[catalog.Model](ctx, tx, `SELECT `+store.Columns[catalog.Model]()+` FROM models`)
	if err != nil {
		return nil, err
	}
	s := &synchroniser{
		tx: tx, models: make(map[string]*catalog.Model, len(models)), deployments: make(map[string]Deployment),
		first: map[string]bool{catalog.Chat: true, catalog.Embedding: true},
	}
	cards := make([]catalog.Card, len(models))
	for i := range models {
		s.models[models[i].ID], cards[i] = &models[i], models[i].Card.V
		if models[i].Lifecycle != catalog.Available {
			s.first[models[i].Card.V.Kind] = false
		}
	}
	s.index = catalog.NewIndex(cards)
	deployments, err := store.Select[Deployment](ctx, tx, `SELECT `+store.Columns[Deployment]()+` FROM deployments`)
	if err != nil {
		return nil, err
	}
	for _, d := range deployments {
		s.deployments[d.BackendID+" "+d.UpstreamName] = d
	}
	return s, nil
}

func (s *synchroniser) apply(ctx context.Context, p probe) error {
	b, now := p.backend, store.Now()
	healthy, detail := p.err == nil, ""
	if p.err != nil {
		detail = p.err.Error()
	}
	if _, err := s.tx.Exec(ctx, `UPDATE backends SET healthy = ?, status_detail = ?, checked_at = ? WHERE id = ?`, healthy, detail, now, b.ID); err != nil {
		return err
	}
	s.changed = s.changed || healthy != b.Healthy
	if !healthy {
		return nil // keep the last known models of a server that is down
	}
	seen := make(map[string]bool)
	for _, o := range p.offers {
		override, listed := b.Overrides.V[o.name]
		card := s.index.Match(o.name)
		if listed && override.Catalog != "" {
			card = s.index.Get(override.Catalog)
		}
		// A remote provider lists far more than this organisation wants: take
		// the models named in the configuration or, without such a list, the
		// ones known to be open.
		if !b.SelfHosted && ((len(b.Overrides.V) > 0 && !listed) || (len(b.Overrides.V) == 0 && card == nil)) {
			continue
		}
		modelID, err := s.ensureModel(ctx, o, card)
		if err != nil {
			return err
		}
		key := b.ID + " " + o.name
		d, known := s.deployments[key]
		before := d
		if !known {
			d = Deployment{ID: ids.New("dep"), BackendID: b.ID, UpstreamName: o.name, CreatedAt: now}
		}
		d.ModelID, d.Present, d.Loaded = modelID, true, o.loaded
		d.ContextWindow = o.context
		var limit int64
		var reference catalog.Price
		if card != nil {
			limit, reference = card.Context, card.Price
		}
		if limit > 0 && (d.ContextWindow == 0 || d.ContextWindow > limit) {
			d.ContextWindow = limit
		}
		if override.Context > 0 {
			d.ContextWindow = override.Context
		}
		d.Price.V, d.PriceSource = price(override, reference)
		seen[key] = true
		if known && before == d {
			continue
		}
		d.UpdatedAt, s.changed = now, true
		if err := store.Upsert(ctx, s.tx, "deployments", "id", d); err != nil {
			return err
		}
	}
	for key, d := range s.deployments {
		if d.BackendID == b.ID && d.Present && !seen[key] {
			s.changed = true
			if _, err := s.tx.Exec(ctx, `UPDATE deployments SET present = FALSE, loaded = FALSE, updated_at = ? WHERE id = ?`, now, d.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func price(o config.Model, reference catalog.Price) (catalog.Price, string) {
	if o.PriceIn != nil || o.PriceOut != nil {
		var p catalog.Price
		if o.PriceIn != nil {
			p.In, p.Cached = *o.PriceIn, *o.PriceIn
		}
		if o.PriceCached != nil {
			p.Cached = *o.PriceCached
		}
		if o.PriceOut != nil {
			p.Out = *o.PriceOut
		}
		return p, PriceConfigured
	}
	if reference != (catalog.Price{}) {
		return reference, PriceReference
	}
	return catalog.Price{}, PriceNone
}

// ensureModel returns the catalogue ID for an offer. A model that starts to be
// served goes on trial, except on a new installation: there the first models
// are approved, so that the gateway works at once. Models that the catalogue
// does not know are added without a licence, which keeps them blocked until
// someone looks at them.
func (s *synchroniser) ensureModel(ctx context.Context, o offer, card *catalog.Card) (string, error) {
	if card == nil {
		id := "local/" + strings.ToLower(strings.ReplaceAll(o.name, "/", "-"))
		if s.models[id] != nil {
			return id, nil
		}
		kind := catalog.Chat
		if o.embedding {
			kind = catalog.Embedding
		}
		inputs := []string{"text"}
		if o.images {
			inputs = append(inputs, "image")
		}
		m := catalog.Model{
			ID: id, Lifecycle: catalog.Available, Note: "Found on a model server. Set its licence to use it.",
			Card: store.JSON[catalog.Card]{V: catalog.Card{
				ID: id, Name: o.name, Kind: kind, Context: o.context, Inputs: inputs, Tools: !o.noTools && !o.embedding, Custom: true,
			}},
			AddedAt: store.Now(), UpdatedAt: store.Now(),
		}
		s.models[id], s.changed = &m, true
		return id, store.Insert(ctx, s.tx, "models", m)
	}
	m := s.models[card.ID]
	if m.Lifecycle != catalog.Available || m.DecidedBy != "" || m.Card.V.Custom {
		return m.ID, nil // someone has decided, or has to
	}
	if class := m.Card.V.Class(); class != catalog.OpenSource && class != catalog.Permissive {
		return m.ID, nil // the licence limits the use, so a person has to decide
	}
	state, note := catalog.Trial, "New on a model server. It gets a small share of low-risk work until there is evidence."
	if s.first[m.Card.V.Kind] {
		state, note = catalog.Approved, "Approved as one of the first models of this installation."
	}
	m.Lifecycle, m.DecidedBy, s.changed = state, "system", true
	return m.ID, catalog.Decide(ctx, s.tx, "system", m.ID, state, note)
}
