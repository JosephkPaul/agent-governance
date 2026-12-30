package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agentgov.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadMergesFileAndEnvironment(t *testing.T) {
	t.Setenv("AGENTGOV_DATABASE", "postgres://db/agentgov")
	c, err := Load(write(t, `
routing: {explore: 0.1}
catalog: {interval: 2h}
backends:
  - {name: ollama, kind: ollama, url: "http://localhost:11434"}
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Routing.Explore != 0.1 || c.Routing.CostWeight != 0.3 || c.Catalog.Interval != 2*time.Hour {
		t.Errorf("file values must be merged with the defaults, got %+v", c.Routing)
	}
	if c.Database != "postgres://db/agentgov" {
		t.Errorf("the environment must win, got %q", c.Database)
	}
}

func TestLoadAcceptsMissingAndEmptyFile(t *testing.T) {
	for _, path := range []string{filepath.Join(t.TempDir(), "none.yaml"), write(t, "")} {
		if _, err := Load(path); err != nil {
			t.Errorf("Load(%s): %v", path, err)
		}
	}
}

func TestLoadRejectsMistakes(t *testing.T) {
	for body, want := range map[string]string{
		"guard: {redact_secret: false}":                           "redact_secret",
		"routing: {explore: 2}":                                   "routing.explore",
		"backends: [{name: A, kind: ollama, url: 'http://x'}]":    "lower-case",
		"backends: [{name: a, kind: ollama, url: 'file:///x'}]":   "http(s)",
		"mcp_servers: [{name: a, url: 'http://x', command: [y]}]": "either url or command",
	} {
		if _, err := Load(write(t, body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Load(%s) = %v, want an error about %q", body, err, want)
		}
	}
}
