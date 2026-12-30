// Package api is the interface for people: the dashboard, scripts, and
// pipelines. Every request needs an account, and every change is written to
// the audit log under the name of that account.
package api

import (
	"context"
	"crypto/subtle"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/access"
	"github.com/JosephkPaul/agent-governance/internal/approval"
	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/backend"
	"github.com/JosephkPaul/agent-governance/internal/budget"
	"github.com/JosephkPaul/agent-governance/internal/catalog"
	"github.com/JosephkPaul/agent-governance/internal/config"
	"github.com/JosephkPaul/agent-governance/internal/control"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/learn"
	"github.com/JosephkPaul/agent-governance/internal/metrics"
	"github.com/JosephkPaul/agent-governance/internal/policy"
	"github.com/JosephkPaul/agent-governance/internal/registry"
	"github.com/JosephkPaul/agent-governance/internal/router"
	"github.com/JosephkPaul/agent-governance/internal/secrets"
	"github.com/JosephkPaul/agent-governance/internal/sprawl"
	"github.com/JosephkPaul/agent-governance/internal/store"
	"github.com/JosephkPaul/agent-governance/internal/tools"
)

// Services are the parts of the platform that people can see and change.
type Services struct {
	Config    config.Config
	Version   string
	DB        *store.DB
	Keys      *secrets.Keyring
	Registry  *registry.Registry
	Catalog   *catalog.Catalog
	Backends  *backend.Manager
	Servers   *tools.Manager
	People    *identity.People
	Rules     *control.Watcher
	Gate      *access.Gate
	Pool      *backend.Pool
	Arms      *router.Arms
	Signer    *audit.Signer
	Metrics   *metrics.Metrics
	Log       *slog.Logger
	Dashboard fs.FS
	// Jobs that a person can start instead of waiting for them.
	CheckSprawl func(context.Context) error
	SyncModels  func(context.Context) error
}

// API serves people.
type API struct {
	Services
	logins attempts
}

// New returns the API.
func New(s Services) *API {
	return &API{Services: s, logins: attempts{failed: make(map[string][]time.Time)}}
}

// Handler returns the API and the dashboard.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	a.account(mux)
	a.agents(mux)
	a.sprawl(mux)
	a.models(mux)
	a.tools(mux)
	a.decisions(mux)
	a.insight(mux)
	a.trail(mux)
	counters := a.Metrics.Handler()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		if _, err := a.signIn(r); err != nil {
			a.fail(w, r, err)
			return
		}
		counters.ServeHTTP(w, r)
	})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { a.fail(w, r, store.ErrNotFound) })
	mux.Handle("/", dashboard(a.Dashboard))
	// Browsers send the cookie with requests that other web pages cause. This
	// refuses those, on top of the SameSite attribute of the cookie.
	return headers(http.NewCrossOriginProtection().Handler(mux), a.secure())
}

func (a *API) secure() bool { return strings.HasPrefix(a.Config.Admin.PublicURL, "https:") }

func headers(next http.Handler, secure bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		if secure {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// request is a request of a person who has signed in.
type request struct {
	*http.Request
	user       identity.User
	credential identity.Credential
	actor      string
}

// on adds an endpoint for people with at least the given role.
func (a *API) on(mux *http.ServeMux, pattern string, least identity.Role, handle func(*request) (any, error)) {
	method, path, _ := strings.Cut(pattern, " ")
	mux.HandleFunc(method+" /api/v1"+path, func(w http.ResponseWriter, r *http.Request) {
		who, err := a.signIn(r)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		if !who.user.Role.Includes(least) {
			a.fail(w, r, &problem{http.StatusForbidden, fmt.Sprintf("This needs the role %s. You are signed in as %s.", least, who.user.Role)})
			return
		}
		out, err := handle(who)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		if method != http.MethodGet {
			// The change is in force when the caller gets the answer, not up
			// to a second later.
			if err := a.Rules.Refresh(r.Context()); err != nil {
				a.Log.Error("cannot apply a change at once", "error", err)
			}
		}
		if out == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		respond(w, http.StatusOK, out)
	})
}

// signIn finds the person behind a request, from the session cookie or an API
// token.
func (a *API) signIn(r *http.Request) (*request, error) {
	secret := access.Credential(r)
	if secret == "" {
		if c, err := r.Cookie(a.cookieName()); err == nil {
			secret = c.Value
		}
	}
	if secret == "" {
		return nil, &problem{http.StatusUnauthorized, "Please sign in."}
	}
	u, c, err := a.People.Authenticate(r.Context(), secret)
	if errors.Is(err, identity.ErrCredentials) {
		return nil, &problem{http.StatusUnauthorized, "Your session has ended. Please sign in again."}
	}
	if err != nil {
		return nil, err
	}
	return &request{Request: r, user: u, credential: c, actor: u.Actor()}, nil
}

// problem is an error that the caller can do something about.
type problem struct {
	Status  int    `json:"-"`
	Message string `json:"message"`
}

func (p *problem) Error() string { return p.Message }

func bad(format string, args ...any) error {
	return &problem{http.StatusBadRequest, fmt.Sprintf(format, args...)}
}

// statuses maps the errors of other packages to HTTP.
var statuses = []struct {
	err    error
	status int
}{
	{store.ErrNotFound, http.StatusNotFound},
	{identity.ErrCredentials, http.StatusUnauthorized},
	{registry.ErrSecondPerson, http.StatusForbidden},
	{registry.ErrState, http.StatusConflict},
	{tools.ErrState, http.StatusConflict},
	{tools.ErrManaged, http.StatusConflict},
	{backend.ErrManaged, http.StatusConflict},
	{approval.ErrState, http.StatusConflict},
	{sprawl.ErrStatus, http.StatusConflict},
	{identity.ErrLastAdmin, http.StatusConflict},
	{registry.ErrInvalid, http.StatusBadRequest},
	{tools.ErrInvalid, http.StatusBadRequest},
	{backend.ErrInvalid, http.StatusBadRequest},
	{catalog.ErrInvalid, http.StatusBadRequest},
	{policy.ErrInvalid, http.StatusBadRequest},
	{budget.ErrInvalid, http.StatusBadRequest},
	{identity.ErrInvalid, http.StatusBadRequest},
	{learn.ErrInvalid, http.StatusBadRequest},
	{sprawl.ErrSighting, http.StatusBadRequest},
}

func (a *API) fail(w http.ResponseWriter, r *http.Request, err error) {
	var p *problem
	if !errors.As(err, &p) {
		for _, s := range statuses {
			if errors.Is(err, s.err) {
				p = &problem{s.status, err.Error()}
				break
			}
		}
	}
	if p == nil {
		if r.Context().Err() == nil {
			a.Log.Error("an administrative request failed", "path", r.URL.Path, "error", err)
		}
		p = &problem{http.StatusInternalServerError, "The request failed. The server log has the details."}
	}
	respond(w, p.Status, map[string]any{"error": p})
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, v, json.Deterministic(true))
}

const maxBody = 2 << 20

// read parses the body of a request. Unknown members are refused, so that a
// misspelt setting cannot be mistaken for one that was made.
func read[T any](r *http.Request) (T, error) {
	var v T
	err := json.UnmarshalRead(http.MaxBytesReader(nil, r.Body, maxBody), &v, json.RejectUnknownMembers(true))
	if err != nil {
		return v, bad("The request cannot be read: %v", err)
	}
	return v, nil
}

// number reads a number from the query string.
func (r *request) number(name string, otherwise int) int {
	if n, err := strconv.Atoi(r.URL.Query().Get(name)); err == nil {
		return n
	}
	return otherwise
}

func (r *request) query(name string) string { return r.URL.Query().Get(name) }

// attempts slows down people who guess passwords.
type attempts struct {
	mu     sync.Mutex
	failed map[string][]time.Time
}

const (
	attemptWindow     = 15 * time.Minute
	attemptsPerPair   = 10  // for one account from one place
	attemptsPerPlace  = 50  // people in one office share an address
	attemptsPerPerson = 200 // for one account; with a low number, a stranger could lock its owner out
)

func (a *attempts) allowed(person, place string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.recent(person+" "+place) < attemptsPerPair && a.recent(place) < attemptsPerPlace && a.recent(person) < attemptsPerPerson
}

func (a *attempts) recent(key string) int {
	list := a.failed[key]
	for len(list) > 0 && time.Since(list[0]) > attemptWindow {
		list = list[1:]
	}
	if len(list) == 0 {
		delete(a.failed, key)
		return 0
	}
	a.failed[key] = list
	return len(list)
}

func (a *attempts) fail(person, place string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.failed) > 10_000 {
		clear(a.failed)
	}
	for _, k := range []string{person + " " + place, place, person} {
		a.failed[k] = append(a.failed[k], time.Now())
	}
}

// addressOf returns the address of the client. A proxy adds the address that it
// sees at the end of X-Forwarded-For; everything before the last address that
// is not a trusted proxy is only a claim.
func (a *API) addressOf(r *http.Request) netip.Addr {
	from, _ := netip.ParseAddrPort(r.RemoteAddr)
	at := from.Addr().Unmap()
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for _, hop := range slices.Backward(hops) {
		if !slices.ContainsFunc(a.Config.Admin.Proxies, func(p netip.Prefix) bool { return p.Contains(at) }) {
			break
		}
		next, err := netip.ParseAddr(strings.TrimSpace(hop))
		if err != nil {
			break
		}
		at = next.Unmap()
	}
	return at
}

// placeOf returns what counts as one place: an address, or in IPv6 the network
// of one customer, who has more addresses than anybody could count.
func placeOf(at netip.Addr) string {
	if at.Is6() {
		if network, err := at.Prefix(64); err == nil {
			return network.String()
		}
	}
	return at.String()
}

// SetupToken returns the secret that allows creating the first account. It is
// printed when the platform starts without any account. Every process computes
// the same one from the master key, and it is worthless afterwards.
func SetupToken(keys *secrets.Keyring) string { return keys.Digest([]byte("first administrator"))[:32] }

func (a *API) validSetup(token string) bool {
	return subtle.ConstantTimeCompare([]byte(token), []byte(SetupToken(a.Keys))) == 1
}
