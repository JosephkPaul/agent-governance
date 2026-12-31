package config

import (
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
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
admin: {trusted_proxies: [10.0.0.0/8, "fd00::/8"]}
backends:
  - {name: ollama, kind: ollama, url: "http://localhost:11434"}
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Routing.Explore != 0.1 || c.Routing.CostWeight != 0.3 || c.Catalog.Interval != 2*time.Hour {
		t.Errorf("file values must be merged with the defaults, got %+v", c.Routing)
	}
	if len(c.Admin.Proxies) != 2 || c.Admin.Proxies[1].String() != "fd00::/8" {
		t.Errorf("got the proxies %v", c.Admin.Proxies)
	}
	if c.Database != "postgres://db/agentgov" {
		t.Errorf("the environment must win, got %q", c.Database)
	}
}

func TestPublicURLFollowsTheListener(t *testing.T) {
	for body, want := range map[string]string{
		"":                                    "http://localhost:8080",
		"gateway: {listen: '127.0.0.1:9000'}": "http://localhost:9000",
		"gateway: {listen: ':443', tls: {cert_file: a, key_file: b}}":            "https://localhost:443",
		"gateway: {listen: '192.168.1.5:8080'}":                                  "http://192.168.1.5:8080",
		"gateway: {listen: ':8080', public_url: 'https://gateway.example.com/'}": "https://gateway.example.com",
	} {
		if c, err := Load(write(t, body)); err != nil || c.Gateway.PublicURL != want {
			t.Errorf("Load(%s) gave the URL %q, %v, want %q", body, c.Gateway.PublicURL, err, want)
		}
	}
}

func TestLoadAcceptsMissingAndEmptyFile(t *testing.T) {
	for _, path := range []string{filepath.Join(t.TempDir(), "none.yaml"), write(t, "")} {
		if _, err := Load(path); err != nil {
			t.Errorf("Load(%s): %v", path, err)
		}
	}
}

// The example must name every setting with its default value, so that it can
// serve as the reference.
func TestExampleShowsTheDefaults(t *testing.T) {
	got, err := Load(write(t, Example))
	if err != nil || len(got.Backends) != 1 {
		t.Fatalf("the example does not load: %+v, %v", got.Backends, err)
	}
	all := regexp.MustCompile(`(?m)^( *)#(\S)`).ReplaceAllString(Example, "$1$2")
	if got, err = Load(write(t, all)); err != nil {
		t.Fatal(err)
	}
	got.Backends, got.Servers = nil, nil
	want := Default()
	want.Gateway.Origins, want.Admin.Proxies, want.Routing.Aliases = []string{}, []netip.Prefix{}, map[string]string{}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the example differs from the defaults:\n%+v\n%+v", got, want)
	}
	raw, err := yaml.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range regexp.MustCompile(`(?m)^ *([a-z_]+):`).FindAllStringSubmatch(string(raw), -1) {
		if !strings.Contains(all, name[1]+":") {
			t.Errorf("the example does not mention %s", name[1])
		}
	}
}

func TestLoadRejectsMistakes(t *testing.T) {
	for body, want := range map[string]string{
		"guard: {redact_secret: false}":                                                           "redact_secret",
		"gateway: {listen: 8080}":                                                                 "gateway.listen",
		"routing: {explore: 2}":                                                                   "routing.explore",
		"backends: [{name: A, kind: ollama, url: 'http://x'}]":                                    "lower-case",
		"backends: [{name: a, kind: ollama, url: 'file:///x'}]":                                   "http(s)",
		"mcp_servers: [{name: a, url: 'http://x', command: [y]}]":                                 "either url or command",
		"mcp_servers: [{name: a, url: 'https://x/?key=abc'}]":                                     "contains a key",
		"lifecycle: {key_days: 0}":                                                                "key_days must be at least 1",
		"limits: {steps_per_session: -1}":                                                         "steps_per_session must not be negative",
		"catalog: {url: models.dev}":                                                              "catalog.url",
		"backends: [{name: a, kind: ollama, url: 'http://x', models: [{name: m, price_in: -1}]}]": "price of \"m\"",
	} {
		if _, err := Load(write(t, body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Load(%s) = %v, want an error about %q", body, err, want)
		}
	}
}

func TestServerURL(t *testing.T) {
	for address, want := range map[string]string{
		"https://tools.example/mcp":                        "",
		"https://tools.example/mcp?team=sales&monkeys=2":   "",
		"https://tools.example/mcp?apiKey={token}":         "",
		"https://tools.example/s/{token}/mcp":              "",
		"ftp://tools.example":                              "http(s)",
		"https://ana:secret@tools.example/mcp":             "without credentials",
		"https://tools.example/mcp?shopApiKey=sk-1234":     "write shopApiKey={token}",
		"https://tools.example/mcp?a=1&access_token=x&b=2": "write access_token={token}",
	} {
		if _, err := ServerURL(address, true); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", address, err, want)
		}
	}
	if _, err := ServerURL("https://tools.example/mcp?key={token}", false); err == nil {
		t.Error("an address with a place for a token needs one")
	}
}
