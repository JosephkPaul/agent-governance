package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/app"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/demo"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/web"
)

func runServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	file := configFlag(fs)
	if err := parse(fs, args, "serve [flags]", 0); err != nil {
		return err
	}
	cfg, err := load(*file)
	if err != nil {
		return err
	}
	a, err := app.Open(ctx, cfg, version, web.Files(), newLogger(cfg.LogLevel))
	if err != nil {
		return err
	}
	defer a.Close()
	return a.Run(ctx)
}

func runDemo(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	file := configFlag(fs)
	if err := parse(fs, args, "demo [flags]", 0); err != nil {
		return err
	}
	cfg, err := load(*file)
	if err != nil {
		return err
	}
	return demo.Run(ctx, cfg, version, web.Files(), os.Stdout, newLogger(cfg.LogLevel))
}

// runHealth is for containers, which have no other program to check with.
func runHealth(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	file := configFlag(fs)
	if err := parse(fs, args, "health [flags]", 0); err != nil {
		return err
	}
	cfg, err := load(*file)
	if err != nil {
		return err
	}
	host, port, err := net.SplitHostPort(cfg.Admin.Listen)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = "localhost"
	}
	scheme := "http"
	if cfg.Admin.TLS.Cert != "" {
		scheme = "https"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+net.JoinHostPort(host, port)+"/readyz", http.NoBody)
	if err != nil {
		return err
	}
	client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // nothing secret is sent, and the certificate is for another name
	}}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the platform is not ready: %s", resp.Status)
	}
	fmt.Println("ready")
	return nil
}

// open connects to the database of a platform without starting it.
func open(ctx context.Context, file string, create bool) (*store.DB, *secrets.Keyring, error) {
	cfg, err := load(file)
	if err != nil {
		return nil, nil, err
	}
	if path, ok := strings.CutPrefix(cfg.Database, "sqlite:"); ok && !create {
		if _, err := os.Stat(path); err != nil {
			return nil, nil, fmt.Errorf("there is no platform here: %w", err)
		}
	}
	keys, created, err := secrets.Load(os.Getenv(app.MasterKey), cfg.KeyFile)
	if err != nil {
		return nil, nil, err
	}
	db, err := store.Open(ctx, cfg.Database)
	if err != nil {
		return nil, nil, err
	}
	if err := app.Bind(ctx, db, keys); err != nil {
		if created {
			_ = os.Remove(cfg.KeyFile) // it was made a moment ago and is the wrong one
		}
		return nil, nil, errors.Join(err, db.Close())
	}
	return db, keys, nil
}

func runUser(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("user", flag.ContinueOnError)
	file := configFlag(fs)
	email := fs.String("email", "", "email `address` of the person")
	name := fs.String("name", "", "name of the person")
	role := fs.String("role", string(identity.Viewer), "viewer, operator, approver, or admin")
	const usage = "user add|reset -email <address> [flags]"
	if len(args) == 0 || args[0] != "add" && args[0] != "reset" {
		return errors.New("usage: agentgov " + usage)
	}
	if err := parse(fs, args[1:], usage, 0); err != nil {
		return err
	}
	db, keys, err := open(ctx, *file, args[0] == "add")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	people, password := identity.NewPeople(db, keys), rand.Text()
	if args[0] == "add" {
		if _, err := people.Create(ctx, "system:command", *email, *name, password, identity.Role(*role)); err != nil {
			return err
		}
	} else {
		all, err := people.List(ctx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(all, func(u identity.User) bool { return strings.EqualFold(u.Email, *email) })
		if i < 0 {
			return fmt.Errorf("there is no account for %s", *email)
		}
		if err := people.SetPassword(ctx, "system:command", all[i].ID, password); err != nil {
			return err
		}
	}
	fmt.Printf("The password of %s is: %s\nIt is shown only now. Change it after signing in.\n", *email, password)
	return nil
}

func runAudit(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	file := configFlag(fs)
	anchor := fs.String("checkpoints", "", "`file` with checkpoints that were kept outside the database")
	key := fs.String("key", "", "public `key` to check signatures with, if it was noted earlier")
	const usage = "audit verify|key|export [flags]"
	if len(args) == 0 || !slices.Contains([]string{"verify", "key", "export"}, args[0]) {
		return errors.New("usage: agentgov " + usage)
	}
	if err := parse(fs, args[1:], usage, 0); err != nil {
		return err
	}
	db, keys, err := open(ctx, *file, false)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if *key == "" {
		signer, err := audit.NewSigner(keys.AuditKey())
		if err != nil {
			return err
		}
		*key = signer.VerifierKey
	}
	switch args[0] {
	case "key":
		fmt.Println(*key)
		return nil
	case "export":
		return audit.Export(ctx, db, os.Stdout, store.Time{})
	}
	var anchored []string
	if *anchor != "" {
		raw, err := os.ReadFile(*anchor)
		if err != nil {
			return err
		}
		anchored = audit.SplitNotes(string(raw))
	}
	r, err := audit.Verify(ctx, db, *key, anchored)
	if err != nil {
		return err
	}
	fmt.Printf("%d events, %d of them stored in full, %d signed checkpoints\n", r.Events, r.Checked, r.Checkpoints)
	for _, p := range r.Problems {
		fmt.Println("PROBLEM:", p)
	}
	if !r.OK() {
		return errors.New("the audit log was changed")
	}
	fmt.Println("The audit log is intact.")
	return nil
}
