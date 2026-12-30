// Package control keeps everything that the gateway enforces in memory. A
// request is checked against one consistent snapshot, without asking the
// database. A change reaches every other gateway process within milliseconds,
// or within a second if the database cannot announce it.
package control

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/budget"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tools"
)

// Deployment is a model on a server with everything that routing needs.
type Deployment struct {
	backend.Deployment
	Backend *backend.Backend
	APIKey  string
	Model   *catalog.Model
	Prior   catalog.Prior
}

// Policy returns the attributes that rules can test.
func (d *Deployment) Policy() policy.Model {
	return policy.Model{
		ID: d.ModelID, License: string(d.Model.Card.V.Class()), Lifecycle: d.Model.Lifecycle,
		Backend: d.Backend.Name, SelfHosted: d.Backend.SelfHosted,
	}
}

// Tool is a tool that agents may be able to call: reviewed, present, and on
// an enabled server.
type Tool struct {
	tools.Tool
	Public string // "<server>__<tool>"
	Server *tools.Server
	Rules  *policy.Tool
	Input  *jsonschema.Resolved
}

// Snapshot is the state at one version. It is never changed after it was made.
type Snapshot struct {
	store.Control
	Agents      map[string]*registry.Agent
	Keys        map[string]*registry.Key
	Policy      *policy.Set
	Cards       *catalog.Index
	Models      map[string]*catalog.Model
	Priors      map[string]catalog.Prior
	Deployments map[string]*Deployment
	Tools       map[string]*Tool // by public name
	Budgets     []budget.Budget
	catalogue   string // identifies the model list that the priors belong to
}

// Subject returns the attributes of an agent that rules can test.
func Subject(a *registry.Agent) policy.Agent {
	s := &a.Spec.V
	return policy.Agent{ID: a.ID, Team: s.Team, Environment: s.Environment, Risk: s.RiskTier, Data: s.DataClasses}
}

// Blocked returns why an agent may not call anything, or "".
func (s *Snapshot) Blocked(agentID string) string {
	a := s.Agents[agentID]
	switch {
	case a == nil:
		return "the agent is not registered"
	case s.Halted:
		return "all agents have been stopped: " + s.HaltedReason
	}
	return a.Blocked()
}

// PolicyTools returns the tools in the form that policy checks need.
func (s *Snapshot) PolicyTools() []*policy.Tool {
	out := make([]*policy.Tool, 0, len(s.Tools))
	for _, t := range s.Tools {
		out = append(out, t.Rules)
	}
	slices.SortFunc(out, func(a, b *policy.Tool) int {
		if a.Name < b.Name {
			return -1
		}
		return 1
	})
	return out
}

// Sources are the packages that the snapshot is made from.
type Sources struct {
	DB       *store.DB
	Registry *registry.Registry
	Catalog  *catalog.Catalog
	Backends *backend.Manager
	Tools    *tools.Manager
	Log      *slog.Logger
}

// Watcher keeps the current snapshot.
type Watcher struct {
	src     Sources
	mu      sync.Mutex // one reload at a time
	current atomic.Pointer[Snapshot]
	changed []func(*Snapshot)
}

// NewWatcher loads the first snapshot. The functions are called with every
// later one.
func NewWatcher(ctx context.Context, src Sources, changed ...func(*Snapshot)) (*Watcher, error) {
	w := &Watcher{src: src, changed: changed}
	return w, w.Refresh(ctx)
}

// Now returns the current snapshot.
func (w *Watcher) Now() *Snapshot { return w.current.Load() }

// OnChange adds a function that is called with every new snapshot. Add all of
// them before Run starts.
func (w *Watcher) OnChange(fn func(*Snapshot)) { w.changed = append(w.changed, fn) }

// Run looks for changes until the context ends: when the database announces
// one, and every second in case it cannot.
func (w *Watcher) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	wake := make(chan struct{}, 1)
	var listener sync.WaitGroup
	defer listener.Wait()
	listener.Go(func() {
		for ctx.Err() == nil {
			err := w.src.DB.Follow(ctx, wake)
			w.src.Log.Debug("changes are not announced for some time", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	})
	broken := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-wake:
		}
		err := w.Refresh(ctx)
		if err != nil && !broken && ctx.Err() == nil {
			w.src.Log.Error("cannot load the current rules, the last known ones stay in force", "error", err)
		}
		broken = err != nil
	}
}

// Refresh loads a new snapshot if anything has changed.
func (w *Watcher) Refresh(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// The version is read first. A change that arrives while the rest is read
	// has a higher version, so the next call picks it up.
	control, err := store.GetControl(ctx, w.src.DB)
	if err != nil {
		return err
	}
	old := w.current.Load()
	if old != nil && old.Version == control.Version {
		return nil
	}
	next, err := w.load(ctx, control, old)
	if err != nil {
		return err
	}
	w.current.Store(next)
	for _, fn := range w.changed {
		fn(next)
	}
	return nil
}

func (w *Watcher) load(ctx context.Context, control store.Control, old *Snapshot) (*Snapshot, error) {
	s := &Snapshot{
		Control: control, Agents: make(map[string]*registry.Agent), Keys: make(map[string]*registry.Key), Models: make(map[string]*catalog.Model),
		Deployments: make(map[string]*Deployment), Tools: make(map[string]*Tool),
	}
	agents, err := w.src.Registry.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("load agents: %w", err)
	}
	for i := range agents {
		s.Agents[agents[i].ID] = &agents[i]
	}
	keys, err := w.src.Registry.ValidKeys(ctx)
	if err != nil {
		return nil, fmt.Errorf("load agent keys: %w", err)
	}
	for i := range keys {
		s.Keys[keys[i].ID] = &keys[i]
	}
	if s.Policy, err = policy.Active(ctx, w.src.DB); err != nil {
		return nil, fmt.Errorf("load policy: %w", err)
	}
	if s.Budgets, err = budget.List(ctx, w.src.DB); err != nil {
		return nil, fmt.Errorf("load budgets: %w", err)
	}
	if err := w.loadModels(ctx, s, old); err != nil {
		return nil, fmt.Errorf("load models: %w", err)
	}
	if err := w.loadTools(ctx, s, old); err != nil {
		return nil, fmt.Errorf("load tools: %w", err)
	}
	return s, nil
}

func (w *Watcher) loadModels(ctx context.Context, s, old *Snapshot) error {
	models, err := w.src.Catalog.List(ctx)
	if err != nil {
		return err
	}
	cards := make([]catalog.Card, len(models))
	var latest store.Time
	for i := range models {
		s.Models[models[i].ID], cards[i] = &models[i], models[i].Card.V
		if models[i].UpdatedAt.After(latest.Time) {
			latest = models[i].UpdatedAt
		}
	}
	s.catalogue = fmt.Sprint(len(models), latest.UnixMilli())
	if old != nil && old.catalogue == s.catalogue {
		s.Cards, s.Priors = old.Cards, old.Priors
	} else {
		s.Cards, s.Priors = catalog.NewIndex(cards), catalog.Priors(cards)
	}
	list, err := w.src.Backends.List(ctx)
	if err != nil {
		return err
	}
	backends, keys := make(map[string]*backend.Backend), make(map[string]string)
	for i := range list {
		b := &list[i]
		key, err := w.src.Backends.APIKey(b)
		if err != nil {
			// One unreadable credential must not stop the whole gateway.
			w.src.Log.Error("cannot read the key of a model server", "backend", b.Name, "error", err)
			continue
		}
		backends[b.ID], keys[b.ID] = b, key
	}
	deployments, err := w.src.Backends.Deployments(ctx)
	if err != nil {
		return err
	}
	for _, d := range deployments {
		b, m := backends[d.BackendID], s.Models[d.ModelID]
		if b != nil && m != nil && b.Enabled && d.Present {
			s.Deployments[d.ID] = &Deployment{Deployment: d, Backend: b, APIKey: keys[b.ID], Model: m, Prior: s.Priors[m.ID]}
		}
	}
	return nil
}

func (w *Watcher) loadTools(ctx context.Context, s, old *Snapshot) error {
	servers, err := w.src.Tools.List(ctx)
	if err != nil {
		return err
	}
	byID := make(map[string]*tools.Server)
	for i := range servers {
		byID[servers[i].ID] = &servers[i]
	}
	list, err := w.src.Tools.Tools(ctx)
	if err != nil {
		return err
	}
	for _, t := range list {
		server := byID[t.ServerID]
		if server == nil || !server.Enabled || t.Status != tools.Approved || !t.Present {
			continue
		}
		c := &Tool{Tool: t, Public: tools.PublicName(server.Name, t.Name), Server: server}
		if old != nil {
			if o := old.Tools[c.Public]; o != nil && o.Hash == t.Hash && o.Effect == t.Effect && o.OpenWorld == t.OpenWorld && o.Sensitive == t.Sensitive {
				c.Rules, c.Input = o.Rules, o.Input
			}
		}
		if c.Input == nil {
			schema, resolved, err := t.Definition.V.Compile()
			if err != nil {
				w.src.Log.Error("a reviewed tool has an unusable schema and stays off", "tool", c.Public, "error", err)
				continue
			}
			c.Input = resolved
			c.Rules = policy.NewTool(policy.Tool{Name: c.Public, Server: server.Name, Effect: t.Effect, OpenWorld: t.OpenWorld, Sensitive: t.Sensitive}, schema)
		}
		s.Tools[c.Public] = c
	}
	return nil
}
