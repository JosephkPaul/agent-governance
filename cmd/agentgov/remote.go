package main

import (
	"bytes"
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/sprawl"
)

// remote is a running platform that a command talks to.
type remote struct{ url, token string }

func remoteFlag(fs *flag.FlagSet, fallback string) *string {
	return fs.String("server", cmp.Or(os.Getenv("AGENTGOV_SERVER"), fallback), "`URL` of the dashboard; the variable AGENTGOV_TOKEN holds the API token")
}

func (r remote) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(r.url, "/")+"/api/v1"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		var failed struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &failed)
		return fmt.Errorf("the platform answered with status %d: %s", res.StatusCode, cmp.Or(failed.Error.Message, "no reason given"))
	}
	return json.Unmarshal(raw, out)
}

func runScan(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	server := remoteFlag(fs, "")
	asJSON := fs.Bool("json", false, "print JSON")
	if err := parse(fs, args, "scan [flags] <directory>", 1); err != nil {
		return err
	}
	found, err := sprawl.Scan(fs.Arg(0))
	if err != nil {
		return err
	}
	if *asJSON {
		if err := json.MarshalWrite(os.Stdout, found, json.Deterministic(true)); err != nil {
			return err
		}
	} else {
		for _, s := range found {
			fmt.Printf("%-32s %-24s %s\n", s.Name, s.Framework, s.Location)
		}
		fmt.Printf("%d projects use models or agent tools\n", len(found))
	}
	if *server == "" || len(found) == 0 {
		return nil
	}
	var stored []sprawl.Discovery
	if err := (remote{*server, os.Getenv("AGENTGOV_TOKEN")}).post(ctx, "/discoveries", map[string]any{"sightings": found}, &stored); err != nil {
		return err
	}
	open := 0
	for _, d := range stored {
		if d.Status == sprawl.Open {
			open++
		}
	}
	fmt.Fprintf(os.Stderr, "reported to %s: %d are not registered\n", *server, open)
	return nil
}

func runPolicy(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("policy", flag.ContinueOnError)
	server := remoteFlag(fs, "http://localhost:8081")
	note := fs.String("note", "", "why the policy changes, for apply")
	const usage = "policy check|apply [flags] <file>"
	if len(args) == 0 || args[0] != "check" && args[0] != "apply" {
		return errors.New("usage: agentgov " + usage)
	}
	if err := parse(fs, args[1:], usage, 1); err != nil {
		return err
	}
	source, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return err
	}
	platform := remote{*server, os.Getenv("AGENTGOV_TOKEN")}
	var report struct {
		Errors  []string `json:"errors"`
		Changes []struct {
			Agent  string `json:"agent"`
			Name   string `json:"name"`
			Before string `json:"before"`
			After  string `json:"after"`
			Reason string `json:"reason"`
		} `json:"changes"`
		Compared int `json:"compared"`
	}
	if err := platform.post(ctx, "/policies/check", map[string]any{"source": string(source)}, &report); err != nil {
		return err
	}
	for _, e := range report.Errors {
		fmt.Println("ERROR:", e)
	}
	if len(report.Errors) > 0 {
		return errors.New("the policy cannot be used")
	}
	for _, c := range report.Changes {
		fmt.Printf("%s: %s changes from %s to %s (%s)\n", c.Agent, c.Name, c.Before, c.After, c.Reason)
	}
	fmt.Printf("%d of %d decisions change\n", len(report.Changes), report.Compared)
	if args[0] == "check" {
		return nil
	}
	var version struct {
		Version int64 `json:"version"`
	}
	if err := platform.post(ctx, "/policies", map[string]any{"source": string(source), "note": *note}, &version); err != nil {
		return err
	}
	fmt.Printf("Version %d is in force.\n", version.Version)
	return nil
}
