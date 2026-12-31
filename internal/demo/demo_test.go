package demo

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/approval"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/freeport"
	"github.com/JosephkPaul/agent-governance/internal/session"
	"github.com/JosephkPaul/agent-governance/internal/sprawl"
)

// TestDemo checks that the demo shows what it is meant to show and that its
// agents get their work done through the gateway.
func TestDemo(t *testing.T) {
	cfg := config.Default()
	cfg.Gateway.Listen, cfg.Admin.Listen = freeport.Address(t), freeport.Address(t)
	cfg.Gateway.PublicURL, cfg.Admin.PublicURL = "http://"+cfg.Gateway.Listen, "http://"+cfg.Admin.Listen
	cfg.Routing.Explore, cfg.Routing.TrialShare = 0, 0 // chance could begin with the best model, which never gets stuck
	ctx, cancel := context.WithCancel(t.Context())
	a, w, err := Open(ctx, cfg, t.TempDir(), "test", "a password for the demo", nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- a.Run(ctx)
		cancel() // nothing below may wait for a platform that has failed
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		a.Close()
		w.close()
	}()

	found, err := sprawl.Findings(ctx, a.DB, sprawl.Open)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{
		"ownerless", "unregistered", "tool_changed", "idle", "key_expiring", "overlap", "unused_permissions", "tool_review", "model_review", "model_update",
	} {
		if !slices.ContainsFunc(found, func(f sprawl.Finding) bool { return f.Kind == kind }) {
			t.Errorf("the demo has no finding of the kind %s", kind)
		}
	}

	w.await(ctx)
	pending := func() ([]approval.Request, error) { return approval.List(ctx, a.DB, approval.Pending, 10) }
	// Every job runs to its end, except the one that waits for a person.
	var all sync.WaitGroup
	for i := range jobs {
		all.Go(func() {
			j := &jobs[i]
			limit, stop := context.WithTimeout(ctx, 30*time.Second)
			defer stop()
			waits := j.agent == "Invoice reader"
			if waits {
				go func() {
					for list, err := pending(); err == nil && len(list) == 0 && limit.Err() == nil; list, err = pending() {
						time.Sleep(100 * time.Millisecond)
					}
					stop()
				}()
			}
			if err := w.work(limit, j, hard); err != nil && !waits {
				t.Errorf("%s: %v", j.agent, err)
				return
			}
			list, err := session.List(ctx, a.DB, session.Filter{AgentID: w.slugs[j.agent], Task: j.task, Limit: 1})
			if err != nil || len(list) == 0 || time.Since(list[0].LastAt.Time) > time.Minute {
				t.Errorf("%s: the work was not recognised as %s: %+v, %v", j.agent, j.task, list, err)
				return
			}
			if s := list[0]; j.broken && (s.Switches == 0 || s.Outcome != 1) {
				t.Errorf("%s: no other model took over and solved the task: %+v", j.agent, s)
			}
		})
	}
	all.Wait()
	waiting, err := pending()
	if err != nil || len(waiting) != 1 || waiting[0].Subject != "ledger__post_entry" {
		t.Errorf("got approvals %+v, %v", waiting, err)
	}
	if v, err := audit.Verify(ctx, a.DB, a.Signer.VerifierKey, nil); err != nil || !v.OK() {
		t.Errorf("the audit log of the demo is not intact: %+v, %v", v, err)
	}
}
