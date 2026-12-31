// Package config loads and validates the configuration file.
package config

import (
	"bytes"
	"cmp"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Example is a commented configuration file with all settings.
//
//go:embed example.yaml
var Example string

// Config is the complete configuration. Every field has a safe default, so an
// empty file is valid.
type Config struct {
	Gateway   Gateway   `yaml:"gateway"`
	Admin     Admin     `yaml:"admin"`
	Database  string    `yaml:"database"`
	KeyFile   string    `yaml:"key_file"`
	Catalog   Catalog   `yaml:"catalog"`
	Routing   Routing   `yaml:"routing"`
	Tokens    Tokens    `yaml:"tokens"`
	Limits    Limits    `yaml:"limits"`
	Guard     Guard     `yaml:"guard"`
	Lifecycle Lifecycle `yaml:"lifecycle"`
	Retain    Retention `yaml:"retention"`
	Backends  []Backend `yaml:"backends"`
	Servers   []Server  `yaml:"mcp_servers"`
	LogLevel  string    `yaml:"log_level"`
}

// Gateway configures the listener that agents talk to.
type Gateway struct {
	Listen    string   `yaml:"listen"`
	PublicURL string   `yaml:"public_url"`
	TLS       TLS      `yaml:"tls"`
	Origins   []string `yaml:"allowed_origins"`
	MaxBodyMB int64    `yaml:"max_body_mb"`
	// OTLPExport forwards the platform's own spans to another collector.
	OTLPExport string `yaml:"otlp_export"`
}

// Admin configures the listener for the dashboard and the admin API.
type Admin struct {
	Listen    string `yaml:"listen"`
	PublicURL string `yaml:"public_url"`
	TLS       TLS    `yaml:"tls"`
	// Proxies may name the address of a client in the X-Forwarded-For header.
	Proxies []netip.Prefix `yaml:"trusted_proxies"`
}

// TLS names the certificate and key files of a listener. Without them it
// speaks plain HTTP, for use behind a proxy that adds TLS.
type TLS struct {
	Cert string `yaml:"cert_file"`
	Key  string `yaml:"key_file"`
}

// Catalog controls where model metadata comes from.
type Catalog struct {
	URL      string        `yaml:"url"`
	Interval time.Duration `yaml:"interval"`
}

// Routing holds the weights of the model router.
type Routing struct {
	Explore       float64       `yaml:"explore"`
	CostWeight    float64       `yaml:"cost_weight"`
	LatencyWeight float64       `yaml:"latency_weight"`
	TrialShare    float64       `yaml:"trial_share"`
	CacheLifetime time.Duration `yaml:"cache_lifetime"`
	// QualityFloor is the lowest expected success rate that "auto:cost" accepts.
	QualityFloor float64 `yaml:"quality_floor"`
	// Aliases maps model names that agents have built in, such as "gpt-*", to
	// a model of the catalogue or to "auto". The longest match wins.
	Aliases map[string]string `yaml:"aliases"`
}

// Tokens switches the request optimisations.
type Tokens struct {
	CompactJSON    bool `yaml:"compact_json"`
	CollapseLogs   bool `yaml:"collapse_logs"`
	MaxToolResult  int  `yaml:"max_tool_result_tokens"`
	CompactAt      int  `yaml:"compact_at_percent"`
	KeepRecent     int  `yaml:"keep_recent_steps"`
	CacheResponses bool `yaml:"cache_identical_requests"`
}

// Limits protects against runaway agents.
type Limits struct {
	RequestsPerMinute int `yaml:"requests_per_minute"`
	StepsPerSession   int `yaml:"steps_per_session"`
	RepeatedCalls     int `yaml:"repeated_calls"`
	Concurrency       int `yaml:"concurrent_requests"`
}

// Guard configures content inspection.
type Guard struct {
	RedactSecrets  bool `yaml:"redact_secrets"`
	RedactPersonal bool `yaml:"redact_personal_data"`
	// CaptureContent stores prompts and answers with traces. Off by default,
	// because traces are read by more people than the data was meant for.
	CaptureContent bool `yaml:"capture_content"`
	// StoreTaskState keeps the goal, constraints, and open steps of every
	// session, encrypted, so that another agent of the team can take over.
	StoreTaskState bool `yaml:"store_task_state"`
}

// Lifecycle sets the thresholds of the sprawl checks, in days.
type Lifecycle struct {
	IdleDays    int `yaml:"idle_days"`
	SuspendDays int `yaml:"suspend_idle_after_days"`
	ReviewDays  int `yaml:"review_days"`
	KeyDays     int `yaml:"key_days"`
	// SecondPerson demands that somebody else approves what a person requests.
	SecondPerson bool `yaml:"require_second_person"`
}

// Retention sets how long records are kept, in days.
type Retention struct {
	AuditDays int `yaml:"audit_days"`
	TraceDays int `yaml:"trace_days"`
	// CheckpointFile receives a copy of every signed audit checkpoint. Put it
	// on storage that the database administrators cannot change.
	CheckpointFile string `yaml:"checkpoint_file"`
}

// Backend is a server that runs models.
type Backend struct {
	Name           string `yaml:"name"`
	Kind           string `yaml:"kind"`
	URL            string `yaml:"url"`
	APIKeyEnv      string `yaml:"api_key_env"`
	SelfHosted     *bool  `yaml:"self_hosted"`
	MaxConcurrency int64  `yaml:"max_concurrency"`
	// APIs limits the request formats, for servers that do not offer all of
	// chat, responses, messages, and embeddings.
	APIs   []string `yaml:"apis"`
	Models []Model  `yaml:"models"`
}

// Model maps a name on a backend to a catalogue entry and sets its price.
type Model struct {
	Name        string   `yaml:"name"`
	Catalog     string   `yaml:"catalog_id"`
	Context     int64    `yaml:"context"`
	PriceIn     *float64 `yaml:"price_in"`
	PriceCached *float64 `yaml:"price_cached"`
	PriceOut    *float64 `yaml:"price_out"`
}

// Server is an upstream MCP server. Only this file can define servers that
// start a local command: the admin API accepts URLs only, so a stolen admin
// session cannot run programs on the host.
type Server struct {
	Name     string            `yaml:"name"`
	URL      string            `yaml:"url"`
	TokenEnv string            `yaml:"token_env"`
	Command  []string          `yaml:"command"`
	Env      map[string]string `yaml:"env"`
	// Internal allows an address in a private network or on this machine.
	Internal bool `yaml:"internal"`
	// TrustTools approves the tools that the server offers at first contact.
	// Tools that appear or change later always wait for a review.
	TrustTools bool `yaml:"trust_tools"`
}

// Default returns the configuration used when nothing is set.
func Default() Config {
	return Config{
		Gateway:  Gateway{Listen: "localhost:8080", PublicURL: "http://localhost:8080", MaxBodyMB: 20},
		Admin:    Admin{Listen: "localhost:8081", PublicURL: "http://localhost:8081"},
		Database: "sqlite:./data/agentgov.db",
		KeyFile:  "./data/master.key",
		Catalog:  Catalog{URL: "https://models.dev/catalog.json", Interval: 6 * time.Hour},
		Routing: Routing{
			Explore: 0.05, CostWeight: 0.3, LatencyWeight: 0.1, TrialShare: 0.05,
			CacheLifetime: 10 * time.Minute, QualityFloor: 0.6,
		},
		Tokens:    Tokens{CompactJSON: true, CollapseLogs: true, MaxToolResult: 25_000, CompactAt: 80, KeepRecent: 10},
		Limits:    Limits{RequestsPerMinute: 240, StepsPerSession: 500, RepeatedCalls: 5, Concurrency: 16},
		Guard:     Guard{RedactSecrets: true},
		Lifecycle: Lifecycle{IdleDays: 30, SuspendDays: 90, ReviewDays: 180, KeyDays: 90},
		Retain:    Retention{AuditDays: 190, TraceDays: 30},
		LogLevel:  "info",
	}
}

// Load reads file on top of the defaults and then applies environment
// variables. A missing file is not an error, so that containers can be
// configured with variables alone.
func Load(file string) (Config, error) {
	c := Default()
	c.Gateway.PublicURL, c.Admin.PublicURL = "", ""
	raw, err := os.ReadFile(file)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return c, fmt.Errorf("read configuration: %w", err)
	default:
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true) // a misspelt security setting must not be ignored
		if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
			return c, fmt.Errorf("parse %s: %w", file, err)
		}
	}
	for name, dst := range map[string]*string{
		"AGENTGOV_DATABASE":       &c.Database,
		"AGENTGOV_KEY_FILE":       &c.KeyFile,
		"AGENTGOV_GATEWAY_LISTEN": &c.Gateway.Listen,
		"AGENTGOV_GATEWAY_URL":    &c.Gateway.PublicURL,
		"AGENTGOV_ADMIN_LISTEN":   &c.Admin.Listen,
		"AGENTGOV_ADMIN_URL":      &c.Admin.PublicURL,
		"AGENTGOV_LOG_LEVEL":      &c.LogLevel,
	} {
		if v := os.Getenv(name); v != "" {
			*dst = v
		}
	}
	c.Gateway.PublicURL = strings.TrimRight(cmp.Or(c.Gateway.PublicURL, LocalURL(c.Gateway.Listen, c.Gateway.TLS)), "/")
	c.Admin.PublicURL = strings.TrimRight(cmp.Or(c.Admin.PublicURL, LocalURL(c.Admin.Listen, c.Admin.TLS)), "/")
	return c, c.validate()
}

// LocalURL returns how programs on this machine reach a listener.
func LocalURL(listen string, tls TLS) string {
	host, port, _ := net.SplitHostPort(listen)
	switch host {
	case "", "0.0.0.0", "::", "127.0.0.1", "::1":
		host = "localhost"
	}
	scheme := "http"
	if tls.Cert != "" {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// ValidName reports whether s can name a backend or an MCP server. Names must
// not contain "__", which separates server and tool in tool names.
func ValidName(s string) bool { return nameRE.MatchString(s) }

func (c *Config) validate() error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}
	share := func(name string, v float64) { check(v >= 0 && v <= 1, "%s must be between 0 and 1", name) }
	share("routing.explore", c.Routing.Explore)
	share("routing.cost_weight", c.Routing.CostWeight)
	share("routing.latency_weight", c.Routing.LatencyWeight)
	share("routing.trial_share", c.Routing.TrialShare)
	share("routing.quality_floor", c.Routing.QualityFloor)
	check(c.Gateway.MaxBodyMB > 0, "gateway.max_body_mb must be positive")
	for name, address := range map[string]string{"gateway.listen": c.Gateway.Listen, "admin.listen": c.Admin.Listen} {
		_, _, err := net.SplitHostPort(address)
		check(err == nil, "%s must be a host and a port, such as localhost:8080", name)
	}
	for name, t := range map[string]TLS{"gateway.tls": c.Gateway.TLS, "admin.tls": c.Admin.TLS} {
		check((t.Cert == "") == (t.Key == ""), "%s needs both cert_file and key_file", name)
	}
	for pattern := range c.Routing.Aliases {
		_, err := path.Match(pattern, "x")
		check(err == nil, "routing.aliases: %q is not a valid pattern", pattern)
	}
	check(c.Tokens.CompactAt >= 20 && c.Tokens.CompactAt <= 95, "tokens.compact_at_percent must be between 20 and 95")
	for name, v := range map[string]int{
		"tokens.keep_recent_steps": c.Tokens.KeepRecent, "lifecycle.key_days": c.Lifecycle.KeyDays,
		"lifecycle.review_days": c.Lifecycle.ReviewDays, "retention.trace_days": c.Retain.TraceDays,
	} {
		check(v >= 1, "%s must be at least 1", name)
	}
	for name, v := range map[string]int{ // 0 switches them off
		"limits.requests_per_minute": c.Limits.RequestsPerMinute, "limits.concurrent_requests": c.Limits.Concurrency,
		"limits.steps_per_session": c.Limits.StepsPerSession, "limits.repeated_calls": c.Limits.RepeatedCalls,
		"lifecycle.idle_days": c.Lifecycle.IdleDays, "lifecycle.suspend_idle_after_days": c.Lifecycle.SuspendDays,
		"tokens.max_tool_result_tokens": c.Tokens.MaxToolResult, "retention.audit_days": c.Retain.AuditDays,
	} {
		check(v >= 0, "%s must not be negative", name)
	}
	check(c.Catalog.Interval == 0 || c.Catalog.Interval >= time.Minute, "catalog.interval must be 0s (off) or at least 1m")
	check(c.Catalog.Interval == 0 || validURL(c.Catalog.URL), "catalog.url must be an http(s) URL")
	check(slices.Contains([]string{"debug", "info", "warn", "error"}, c.LogLevel), "log_level must be debug, info, warn, or error")
	for name, v := range map[string]string{"gateway.public_url": c.Gateway.PublicURL, "admin.public_url": c.Admin.PublicURL} {
		check(validURL(v), "%s must be an http(s) URL", name)
	}
	seen := make(map[string]bool)
	for _, b := range c.Backends {
		check(ValidName(b.Name), "backend name %q must be lower-case letters, digits, and dashes", b.Name)
		check(!seen["b:"+b.Name], "backend %q is defined twice", b.Name)
		check(validURL(b.URL), "backend %q needs an http(s) url", b.Name)
		check(slices.Contains([]string{"ollama", "openai"}, b.Kind), `backend %q: kind must be "ollama" or "openai"`, b.Name)
		for _, m := range b.Models {
			for _, price := range []*float64{m.PriceIn, m.PriceCached, m.PriceOut} {
				check(price == nil || *price >= 0, "backend %q: a price of %q is negative", b.Name, m.Name)
			}
		}
		seen["b:"+b.Name] = true
	}
	for _, s := range c.Servers {
		check(ValidName(s.Name), "mcp server name %q must be lower-case letters, digits, and dashes", s.Name)
		check(!seen["s:"+s.Name], "mcp server %q is defined twice", s.Name)
		check((s.URL != "") != (len(s.Command) > 0), "mcp server %q needs either url or command", s.Name)
		if s.URL != "" {
			_, err := ServerURL(s.URL, s.TokenEnv != "")
			check(err == nil, "mcp server %q: %v", s.Name, err)
		}
		seen["s:"+s.Name] = true
	}
	return errors.Join(errs...)
}

// TokenPlace stands for the token in the address of a tool server that expects
// it there and not in a header.
const TokenPlace = "{token}"

var keyRE = regexp.MustCompile(`(?i)(?:key|token|secret|password|signature|^auth|^sig|^code)$`)

// ServerURL reads the address of a tool server. Addresses are shown to people
// and recorded, so one that contains a key is refused.
func ServerURL(address string, hasToken bool) (*url.URL, error) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, errors.New("enter an http(s) URL without credentials")
	}
	for name, values := range u.Query() {
		if keyRE.MatchString(name) && slices.ContainsFunc(values, func(v string) bool { return v != "" && v != TokenPlace }) {
			return nil, fmt.Errorf("the address contains a key, which others could read there: write %s=%s instead, and enter the key as the token", name, TokenPlace)
		}
	}
	if !hasToken && strings.Contains(address, TokenPlace) {
		return nil, fmt.Errorf("the address has a place for a token (%s), so enter the token too", TokenPlace)
	}
	return u, nil
}

func validURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
