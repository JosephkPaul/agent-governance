package backend

import (
	"bytes"
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/netguard"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// ollamaDefaultContext is the window that Ollama gives a model on a machine
// with less than 24 GB of graphics memory, unless OLLAMA_CONTEXT_LENGTH says
// otherwise.
const ollamaDefaultContext = 4096

// Limits for a question to a server, and for loading a model.
const (
	askTime  = 15 * time.Second
	loadTime = 2 * time.Minute
)

// offer is a model that a server lists.
type offer struct {
	name      string
	context   int64
	loaded    bool
	abilities []string // in the words of Ollama, or nothing if the server does not say
}

func (o *offer) can(what string) bool { return slices.Contains(o.abilities, what) }

func (o *offer) embedding() bool { return o.can("embedding") && !o.can("completion") }

// lacks reports whether the server says that a chat model cannot do something.
func (o *offer) lacks(what string) bool {
	return len(o.abilities) > 0 && !o.embedding() && !o.can(what)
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
	err = m.db.Change(ctx, func(tx *store.Tx) error {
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
			Architecture struct {
				Inputs []string `json:"input_modalities"` // llama.cpp, OpenRouter
			} `json:"architecture"`
		} `json:"data"`
	}
	if err := m.call(ctx, askTime, b, key, http.MethodGet, "/v1/models", nil, &list); err != nil {
		return nil, err
	}
	offers := make([]offer, 0, len(list.Data))
	for _, d := range list.Data {
		o := offer{name: d.ID, context: max(d.MaxModelLen, d.ContextLength, d.Meta.Context), loaded: true}
		if inputs := d.Architecture.Inputs; len(inputs) > 0 {
			o.abilities = []string{"completion", "tools"}
			if slices.Contains(inputs, "image") {
				o.abilities = append(o.abilities, "vision")
			}
		}
		offers = append(offers, o)
	}
	return offers, nil
}

// ollamaModel is a model on an Ollama server. Windows are in tokens, and 0 when
// nothing is known.
type ollamaModel struct {
	offer
	size    int64 // bytes
	longest int64 // what the model was made for
	set     int64 // what its Modelfile asks for
}

// plain reports whether the model gets the window that the server gives by
// default. Ollama makes an exception for gpt-oss.
func (o *ollamaModel) plain() bool {
	return !o.embedding() && o.set == 0 && !strings.Contains(o.name, "gpt-oss")
}

// askOllama reads the models of an Ollama server.
func (m *Manager) askOllama(ctx context.Context, b *Backend, key string) ([]offer, error) {
	var tags struct {
		Models []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		} `json:"models"`
	}
	if err := m.call(ctx, askTime, b, key, http.MethodGet, "/api/tags", nil, &tags); err != nil {
		return nil, err
	}
	models := make([]*ollamaModel, len(tags.Models))
	for i, t := range tags.Models {
		models[i] = &ollamaModel{offer: offer{name: t.Name}, size: t.Size}
		if err := m.describe(ctx, b, key, models[i]); err != nil {
			return nil, err
		}
	}
	window, err := m.ollamaWindow(ctx, b, key, models)
	if err != nil {
		return nil, err
	}
	offers := make([]offer, len(models))
	for i, o := range models {
		if !o.loaded {
			if o.context = cmp.Or(o.set, window); o.longest > 0 {
				o.context = min(o.context, o.longest)
			}
		}
		offers[i] = o.offer
	}
	return offers, nil
}

// describe adds what the server says about a model.
func (m *Manager) describe(ctx context.Context, b *Backend, key string, o *ollamaModel) error {
	var show struct {
		Capabilities []string       `json:"capabilities"`
		Parameters   string         `json:"parameters"`
		Info         map[string]any `json:"model_info"`
	}
	if err := m.call(ctx, askTime, b, key, http.MethodPost, "/api/show", map[string]string{"model": o.name}, &show); err != nil {
		return err
	}
	o.abilities = show.Capabilities
	for name, v := range show.Info {
		if n, ok := v.(float64); ok && strings.HasSuffix(name, ".context_length") {
			o.longest = int64(n)
		}
	}
	for line := range strings.Lines(show.Parameters) {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "num_ctx" {
			o.set, _ = strconv.ParseInt(f[1], 10, 64)
		}
	}
	return nil
}

// ollamaWindow returns the context window that the server gives a model by
// default, and notes which models are loaded. Ollama tells the window only of
// loaded models, and silently drops the beginning of a longer prompt. So the
// loaded models show the default. Without any, the smallest one is loaded, once.
func (m *Manager) ollamaWindow(ctx context.Context, b *Backend, key string, models []*ollamaModel) (int64, error) {
	look := func() (int64, error) {
		var running struct {
			Models []struct {
				Name    string `json:"name"`
				Context int64  `json:"context_length"`
			} `json:"models"`
		}
		if err := m.call(ctx, askTime, b, key, http.MethodGet, "/api/ps", nil, &running); err != nil {
			return 0, err
		}
		var window int64
		for _, r := range running.Models {
			i := slices.IndexFunc(models, func(o *ollamaModel) bool { return o.name == r.Name })
			if i < 0 {
				continue
			}
			o := models[i]
			o.loaded, o.context = true, cmp.Or(r.Context, ollamaDefaultContext)
			if o.plain() && o.context != o.longest && (window == 0 || o.context < window) {
				window = o.context
			}
		}
		return window, nil
	}
	window, err := look()
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	known := m.windows[b.ID]
	m.mu.Unlock()
	if window == 0 && known == 0 {
		var smallest *ollamaModel
		for _, o := range models {
			if o.plain() && (smallest == nil || o.size < smallest.size) {
				smallest = o
			}
		}
		if smallest != nil {
			// A request without a prompt only loads the model.
			if err := m.call(ctx, loadTime, b, key, http.MethodPost, "/api/generate", map[string]string{"model": smallest.name}, new(map[string]any)); err != nil {
				m.log.Warn("cannot find out how long prompts may be, so a short window is assumed", "server", b.Name, "model", smallest.name, "error", err)
			}
			if window, err = look(); err != nil {
				return 0, err
			}
			window = cmp.Or(window, smallest.context, ollamaDefaultContext)
		}
	}
	window = cmp.Or(window, known, ollamaDefaultContext)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.windows[b.ID] = window
	return window, nil
}

func (m *Manager) call(ctx context.Context, limit time.Duration, b *Backend, key, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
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
		return netguard.Cause(err)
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
			d.NoTools = card.Tools && o.lacks("tools")
			d.NoImages = slices.Contains(card.Inputs, "image") && o.lacks("vision")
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
		if o.embedding() {
			kind = catalog.Embedding
		}
		inputs := []string{"text"}
		if o.can("vision") {
			inputs = append(inputs, "image")
		}
		m := catalog.Model{
			ID: id, Lifecycle: catalog.Available, Note: "Found on a model server. Set its licence to use it.",
			Card: store.JSON[catalog.Card]{V: catalog.Card{
				ID: id, Name: o.name, Kind: kind, Context: o.context, Inputs: inputs, Tools: !o.lacks("tools") && !o.embedding(), Custom: true,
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
