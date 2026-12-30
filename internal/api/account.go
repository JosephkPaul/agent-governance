package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/audit"
	"github.com/JosephkPaul/agent-governance/internal/identity"
	"github.com/JosephkPaul/agent-governance/internal/store"
)

// account adds the endpoints for signing in and for managing people.
func (a *API) account(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/status", a.status)
	mux.HandleFunc("POST /api/v1/setup", a.setup)
	mux.HandleFunc("POST /api/v1/login", a.login)

	a.on(mux, "GET /me", identity.Viewer, func(r *request) (any, error) { return r.user, nil })
	a.on(mux, "POST /me/password", identity.Viewer, func(r *request) (any, error) {
		in, err := read[struct {
			Current string `json:"current"`
			New     string `json:"new"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		if _, _, err := a.check(r.Request, r.user.Email, in.Current); errors.Is(err, identity.ErrCredentials) {
			return nil, bad("The current password is wrong.")
		} else if err != nil {
			return nil, err
		}
		return nil, a.People.SetPassword(r.Context(), r.actor, r.user.ID, in.New)
	})
	a.on(mux, "GET /me/tokens", identity.Viewer, func(r *request) (any, error) { return a.People.Tokens(r.Context(), r.user.ID) })
	a.on(mux, "POST /me/tokens", identity.Viewer, func(r *request) (any, error) {
		in, err := read[struct {
			Name string `json:"name"`
			Days int    `json:"days"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		if in.Days < 1 || in.Days > 366 {
			return nil, bad("A token must be valid for 1 to 366 days.")
		}
		c, secret, err := a.People.IssueToken(r.Context(), r.user, in.Name, time.Duration(in.Days)*24*time.Hour)
		return map[string]any{"token": c, "secret": secret}, err
	})
	a.on(mux, "DELETE /me/tokens/{id}", identity.Viewer, func(r *request) (any, error) {
		return nil, a.People.Revoke(r.Context(), r.user, r.PathValue("id"))
	})

	mux.HandleFunc("POST /api/v1/logout", func(w http.ResponseWriter, r *http.Request) {
		if who, err := a.signIn(r); err == nil {
			_ = a.People.Revoke(r.Context(), who.user, who.credential.ID)
		}
		a.setCookie(w, "", -1)
		w.WriteHeader(http.StatusNoContent)
	})

	a.on(mux, "GET /people", identity.Admin, func(r *request) (any, error) { return a.People.List(r.Context()) })
	a.on(mux, "POST /people", identity.Admin, func(r *request) (any, error) {
		in, err := read[struct {
			Email    string        `json:"email"`
			Name     string        `json:"name"`
			Password string        `json:"password"`
			Role     identity.Role `json:"role"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		return a.People.Create(r.Context(), r.actor, in.Email, in.Name, in.Password, in.Role)
	})
	a.on(mux, "PUT /people/{id}", identity.Admin, func(r *request) (any, error) {
		in, err := read[struct {
			Role     identity.Role `json:"role"`
			Disabled bool          `json:"disabled"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		return nil, a.People.SetAccess(r.Context(), r.actor, r.PathValue("id"), in.Role, in.Disabled)
	})
	a.on(mux, "POST /people/{id}/password", identity.Admin, func(r *request) (any, error) {
		in, err := read[struct {
			Password string `json:"password"`
		}](r.Request)
		if err != nil {
			return nil, err
		}
		return nil, a.People.SetPassword(r.Context(), r.actor, r.PathValue("id"), in.Password)
	})
}

// status tells the sign-in page what to show. It needs no account and
// therefore says as little as possible.
func (a *API) status(w http.ResponseWriter, r *http.Request) {
	n, err := a.People.Count(r.Context())
	if err != nil {
		a.fail(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"needs_setup": n == 0, "demo": strings.HasSuffix(a.Version, "-demo")})
}

// setup creates the first account.
func (a *API) setup(w http.ResponseWriter, r *http.Request) {
	in, err := read[struct {
		Token    string `json:"token"`
		Email    string `json:"email"`
		Name     string `json:"name"`
		Password string `json:"password"`
	}](r)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	n, err := a.People.Count(r.Context())
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if n > 0 || !a.validSetup(strings.TrimSpace(in.Token)) {
		a.fail(w, r, &problem{http.StatusForbidden, "The setup code is wrong, or the platform has been set up already."})
		return
	}
	if _, err := a.People.Create(r.Context(), "system:setup", in.Email, in.Name, in.Password, identity.Admin); err != nil {
		a.fail(w, r, err)
		return
	}
	a.begin(w, r, in.Email, in.Password)
}

func (a *API) login(w http.ResponseWriter, r *http.Request) {
	in, err := read[struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}](r)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.begin(w, r, in.Email, in.Password)
}

// begin checks a password and starts a session in the browser.
func (a *API) begin(w http.ResponseWriter, r *http.Request, email, password string) {
	u, secret, err := a.check(r, email, password)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.setCookie(w, secret, 0)
	respond(w, http.StatusOK, u)
}

// check compares a password, and refuses to when somebody seems to guess it.
func (a *API) check(r *http.Request, email, password string) (identity.User, string, error) {
	at := a.addressOf(r)
	person, place := strings.ToLower(strings.TrimSpace(email)), placeOf(at)
	if !a.logins.allowed(person, place) {
		return identity.User{}, "", &problem{http.StatusTooManyRequests, "There were too many failed attempts. Try again in 15 minutes."}
	}
	u, secret, err := a.People.Login(r.Context(), email, password)
	if errors.Is(err, identity.ErrCredentials) {
		a.logins.fail(person, place)
		_ = a.DB.Tx(r.Context(), func(tx *store.Tx) error {
			return audit.Write(r.Context(), tx, audit.Event{Kind: "person.login_failed", Actor: "system", Resource: "person", Decision: audit.Deny, Detail: map[string]any{"address": at.String()}})
		})
	}
	return u, secret, err
}

func (a *API) cookieName() string {
	if a.secure() {
		return "__Host-agentgov" // browsers accept this name only over HTTPS and for exactly this host
	}
	return "agentgov"
}

func (a *API) setCookie(w http.ResponseWriter, value string, age int) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // not secure only when the platform itself is served without TLS
		Name: a.cookieName(), Value: value, Path: "/", MaxAge: age, HttpOnly: true, Secure: a.secure(), SameSite: http.SameSiteStrictMode,
	})
}
