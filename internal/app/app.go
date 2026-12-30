// Package app puts the parts of the platform together and runs them.
package app

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/api"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/gateway"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/ids"
	"github.com/JosephkPaul/agent-governance/internal/mcpgw"
	"github.com/JosephkPaul/agent-governance/internal/metrics"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tokens"
	"github.com/JosephkPaul/agent-governance/internal/tools"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

// MasterKey is the variable that holds the master key where no file can.
const MasterKey = "AGENTGOV_MASTER_KEY"

// App is the platform in one process.
type App struct {
	Config   config.Config
	DB       *store.DB
	Keys     *secrets.Keyring
	Registry *registry.Registry
	Catalog  *catalog.Catalog
	Backends *backend.Manager
	Servers  *tools.Manager
	People   *identity.People
	Rules    *control.Watcher
	Signer   *audit.Signer
	Log      *slog.Logger

	audit     *audit.Log
	gate      *access.Gate
	arms      *router.Arms
	estimator *tokens.Estimator
	spans     chan []trace.Span // to be forwarded to another collector
	id        string            // names this process in the table of jobs
	agents    http.Handler
	people    http.Handler
}

// Open connects to the database and prepares everything. The version is shown
// to people, and the dashboard may be nil.
func Open(ctx context.Context, cfg config.Config, version string, dashboard fs.FS, log *slog.Logger) (_ *App, err error) {
	a := &App{Config: cfg, Log: log, id: ids.New("proc")}
	defer func() {
		if err != nil {
			a.Close()
		}
	}()
	keys, created, err := secrets.Load(os.Getenv(MasterKey), cfg.KeyFile)
	if err != nil {
		return nil, err
	}
	a.Keys = keys
	if a.DB, err = store.Open(ctx, cfg.Database); err != nil {
		return nil, err
	}
	if err := Bind(ctx, a.DB, keys); err != nil {
		return nil, err
	}
	if created {
		log.Warn("a new master key was created. Keep a copy in a safe place: without it, stored credentials cannot be read", "file", cfg.KeyFile)
	}

	a.Registry = registry.New(a.DB, keys, registry.Rules{
		KeyLifetime: days(cfg.Lifecycle.KeyDays), ReviewInterval: days(cfg.Lifecycle.ReviewDays), SecondPerson: cfg.Lifecycle.SecondPerson,
	})
	a.Catalog = catalog.New(a.DB)
	a.Backends = backend.NewManager(a.DB, keys, log)
	a.Servers = tools.NewManager(a.DB, keys, log)
	a.People = identity.NewPeople(a.DB, keys)
	a.arms, a.estimator = router.NewArms(a.DB), tokens.NewEstimator()
	for _, step := range []func(context.Context) error{
		func(ctx context.Context) error { return policy.EnsureDefault(ctx, a.DB) },
		a.Catalog.EnsureSeed,
		func(ctx context.Context) error { return a.Backends.SyncConfig(ctx, cfg.Backends) },
		func(ctx context.Context) error { return a.Servers.SyncConfig(ctx, cfg.Servers) },
		a.arms.Load,
		func(ctx context.Context) error { return a.estimator.Load(ctx, a.DB) },
	} {
		if err := step(ctx); err != nil {
			return nil, err
		}
	}
	if a.Signer, err = audit.NewSigner(keys.AuditKey()); err != nil {
		return nil, err
	}
	a.audit = audit.Start(a.DB, log)
	if a.Rules, err = control.NewWatcher(ctx, control.Sources{
		DB: a.DB, Registry: a.Registry, Catalog: a.Catalog, Backends: a.Backends, Tools: a.Servers, Log: log,
	}); err != nil {
		return nil, err
	}
	return a, a.handlers(version, dashboard)
}

// Bind makes sure that a database and a master key belong together.
func Bind(ctx context.Context, db *store.DB, keys *secrets.Keyring) error {
	if err := db.BindKey(ctx, keys.Digest([]byte("database"))); err != nil {
		return fmt.Errorf("%w. Restore the key file, or set the variable %s", err, MasterKey)
	}
	return nil
}

func days(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }

// handlers builds the two interfaces: one for agents and one for people.
func (a *App) handlers(version string, dashboard fs.FS) error {
	issued := identity.NewTokens(a.Keys.TokenKey(), a.Config.Gateway.PublicURL)
	counters, pool := metrics.New(), backend.NewPool()
	halted := func(s *control.Snapshot) {
		if s.Halted || s.Lost {
			counters.Halted.Set(1)
		} else {
			counters.Halted.Set(0)
		}
	}
	halted(a.Rules.Now())
	a.Rules.OnChange(halted)
	a.gate = access.New(a.Rules, a.Keys, issued, a.Config.Limits, a.audit, a.Log)

	var export func([]trace.Span)
	if a.Config.Gateway.OTLPExport != "" {
		a.spans = make(chan []trace.Span, 1024)
		export = a.forward
	}
	models := gateway.New(gateway.Services{
		Config: a.Config, DB: a.DB, Keys: a.Keys, Rules: a.Rules, Gate: a.gate, Audit: a.audit, Pool: pool, Arms: a.arms,
		Estimator: a.estimator, Tokens: issued, People: a.People, Metrics: counters, Log: a.Log, Export: export,
	})
	toolset, err := mcpgw.New(mcpgw.Services{
		Config: a.Config, DB: a.DB, Keys: a.Keys, Rules: a.Rules, Gate: a.gate, Audit: a.audit, Tools: a.Servers,
		Metrics: counters, Log: a.Log, Export: export,
	})
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	a.health(mux)
	models.Register(mux)
	toolset.Register(mux)
	a.agents = cors(mux, a.Config.Gateway.Origins)

	mux = http.NewServeMux()
	a.health(mux)
	mux.Handle("/", api.New(api.Services{
		Config: a.Config, Version: version, DB: a.DB, Keys: a.Keys, Registry: a.Registry, Catalog: a.Catalog,
		Backends: a.Backends, Servers: a.Servers, People: a.People, Rules: a.Rules, Gate: a.gate, Arms: a.arms,
		Signer: a.Signer, Metrics: counters, Log: a.Log, Dashboard: dashboard, CheckSprawl: a.CheckSprawl, SyncModels: a.syncModels,
	}).Handler())
	a.people = mux
	return nil
}

// Close stores what is only in memory and ends all connections. Call it after
// the last request has ended.
func (a *App) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if a.gate != nil {
		if err := a.touch(ctx); err != nil {
			a.Log.Warn("cannot store when agents were last seen", "error", err)
		}
		if err := a.estimator.Save(ctx, a.DB); err != nil {
			a.Log.Warn("cannot store the token estimates", "error", err)
		}
	}
	if a.Servers != nil {
		a.Servers.Close()
	}
	if a.audit != nil {
		a.audit.Close()
	}
	if a.DB != nil {
		if err := a.DB.Close(); err != nil {
			a.Log.Warn("cannot close the database", "error", err)
		}
	}
}
