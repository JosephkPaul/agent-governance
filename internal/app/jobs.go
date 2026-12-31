package app

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/approval"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/budget"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/learn"
	"github.com/JosephkPaul/agent-governance/internal/sprawl"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/trace"
)

// job is work that is done at regular intervals.
type job struct {
	name   string
	every  time.Duration
	shared bool // one process does it for all processes that use the database
	run    func(context.Context) error
}

// jobTime bounds one run. Another process may take over a shared job after it.
const jobTime = 5 * time.Minute

func (a *App) jobs() []job {
	return []job{
		{"last seen", 30 * time.Second, false, a.touch},
		{"learned results", time.Minute, false, a.arms.Load},
		{"token estimates", 5 * time.Minute, false, func(ctx context.Context) error { return a.estimator.Save(ctx, a.DB) }},
		{"model servers", 30 * time.Second, true, func(ctx context.Context) error {
			_, err := a.Backends.Refresh(ctx)
			return err
		}},
		{"tool servers", time.Minute, true, func(ctx context.Context) error {
			_, err := a.Servers.Refresh(ctx)
			return err
		}},
		{"model catalogue", a.Config.Catalog.Interval, true, a.syncModels},
		{"budgets", time.Minute, true, func(ctx context.Context) error {
			_, err := budget.Sweep(ctx, a.DB)
			return err
		}},
		{"approvals", time.Minute, true, func(ctx context.Context) error { return approval.Sweep(ctx, a.DB) }},
		{"outcomes", time.Minute, true, func(ctx context.Context) error {
			_, err := learn.JudgeByBehaviour(ctx, a.DB)
			return err
		}},
		{"sprawl", 5 * time.Minute, true, a.CheckSprawl},
		{"idle agents", time.Hour, true, func(ctx context.Context) error {
			in, err := a.inventory(ctx)
			if err != nil {
				return err
			}
			_, err = sprawl.SuspendIdle(ctx, a.Registry, in)
			return err
		}},
		{"audit checkpoint", 5 * time.Minute, true, func(ctx context.Context) error {
			return a.Signer.Checkpoint(ctx, a.DB, a.Config.Retain.CheckpointFile)
		}},
		{"retention", 24 * time.Hour, true, a.prune},
	}
}

// work runs a job until the context ends.
func (a *App) work(ctx context.Context, j job) {
	if j.every == 0 {
		return // switched off
	}
	// A shared job is offered more often than it is due, so that another
	// process takes over soon when the one that did it so far is gone.
	tick := time.NewTicker(min(j.every, jobTime))
	defer tick.Stop()
	for {
		if err := a.once(ctx, j); err != nil && ctx.Err() == nil {
			a.Log.Error("a regular job failed", "job", j.name, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (a *App) once(ctx context.Context, j job) error {
	limited, cancel := context.WithTimeout(ctx, jobTime)
	defer cancel()
	if !j.shared {
		return j.run(limited)
	}
	// The interval is counted from the end of the last run. Without some slack
	// every second tick would come just too early.
	mine, err := a.DB.Lease(ctx, j.name, a.id, j.every*9/10, jobTime)
	if err != nil || !mine {
		return err
	}
	err = j.run(limited)
	return errors.Join(err, a.DB.EndLease(context.WithoutCancel(ctx), j.name, a.id, err))
}

func (a *App) touch(ctx context.Context) error {
	agents, keys := a.gate.Seen()
	return a.Registry.Touch(ctx, agents, keys)
}

// syncModels loads the current catalogue of open models.
func (a *App) syncModels(ctx context.Context) error {
	cards, err := catalog.Fetch(ctx, &http.Client{Timeout: time.Minute}, a.Config.Catalog.URL)
	if err != nil {
		return err
	}
	added, err := a.Catalog.Sync(ctx, a.Config.Catalog.URL, cards)
	if len(added) > 0 {
		a.Log.Info("new open models were released", "models", added)
	}
	return err
}

// inventory collects what the sprawl checks look at.
func (a *App) inventory(ctx context.Context) (sprawl.Inputs, error) {
	in := sprawl.Inputs{Rules: a.Rules.Now(), Lifecycle: a.Config.Lifecycle, Now: time.Now()}
	var errs [3]error
	in.People, errs[0] = a.People.List(ctx)
	in.Servers, errs[1] = a.Servers.List(ctx)
	in.Tools, errs[2] = a.Servers.Tools(ctx)
	return in, errors.Join(errs[:]...)
}

func (a *App) CheckSprawl(ctx context.Context) error {
	in, err := a.inventory(ctx)
	if err != nil {
		return err
	}
	found, err := sprawl.Check(ctx, a.DB, in)
	if err != nil {
		return err
	}
	return sprawl.Update(ctx, a.DB, found)
}

// prune removes records that are older than the configuration wants to keep.
func (a *App) prune(ctx context.Context) error {
	cutoff := func(n int) store.Time { return store.At(time.Now().Add(-days(n))) }
	_, err := trace.Prune(ctx, a.DB, cutoff(a.Config.Retain.TraceDays))
	if err == nil {
		err = budget.Prune(ctx, a.DB)
	}
	if n := a.Config.Retain.AuditDays; n > 0 && err == nil {
		_, err = audit.Prune(ctx, a.DB, cutoff(n))
	}
	return err
}

// forward queues spans for another collector. When that one is too slow, spans
// are dropped: an agent must never wait for monitoring.
func (a *App) forward(spans []trace.Span) {
	select {
	case a.spans <- spans:
	default:
	}
}

// export sends the queued spans in batches.
func (a *App) export(ctx context.Context) {
	out := &trace.Exporter{URL: a.Config.Gateway.OTLPExport, Client: &http.Client{Timeout: 10 * time.Second}}
	var batch []trace.Span
	var failed sync.Once
	send := func(ctx context.Context) {
		if len(batch) == 0 {
			return
		}
		if err := out.Export(ctx, batch); err != nil {
			failed.Do(func() { a.Log.Warn("cannot forward traces; this is reported once", "error", err) })
		}
		batch = nil
	}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case spans := <-a.spans:
			if batch = append(batch, spans...); len(batch) >= 256 {
				send(ctx)
			}
		case <-tick.C:
			send(ctx)
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			send(last)
			cancel()
			return
		}
	}
}
