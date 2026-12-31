package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/api"
	"github.com/JosephkPaul/agent-governance/internal/config"
)

// drain is how long running requests may take to finish after a stop signal.
const drain = 25 * time.Second

// Run serves agents and people until the context ends.
func (a *App) Run(ctx context.Context) error {
	agents, err := listen(ctx, a.Config.Gateway.Listen)
	if err != nil {
		return fmt.Errorf("the gateway cannot listen: %w. If the platform is not running already, choose another address with gateway.listen or AGENTGOV_GATEWAY_LISTEN", err)
	}
	defer closeAll(agents)
	people, err := listen(ctx, a.Config.Admin.Listen)
	if err != nil {
		return fmt.Errorf("the dashboard cannot listen: %w. If the platform is not running already, choose another address with admin.listen or AGENTGOV_ADMIN_LISTEN", err)
	}
	defer closeAll(people)
	if err := a.welcome(ctx); err != nil {
		return err
	}
	// The jobs outlast the stop signal: while the last requests finish, an
	// emergency stop must still reach them.
	background, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { a.Rules.Run(background) })
	if a.spans != nil {
		wg.Go(func() { a.export(background) })
	}
	for _, j := range a.jobs() {
		wg.Go(func() { a.work(background, j) })
	}
	servers := []struct {
		http      *http.Server
		listeners []net.Listener
		tls       config.TLS
	}{
		{newServer(a.agents), agents, a.Config.Gateway.TLS},
		{newServer(a.people), people, a.Config.Admin.TLS},
	}
	failed := make(chan error, len(agents)+len(people))
	for _, s := range servers {
		for _, ln := range s.listeners {
			wg.Go(func() {
				var err error
				if s.tls.Cert != "" {
					err = s.http.ServeTLS(ln, s.tls.Cert, s.tls.Key)
				} else {
					err = s.http.Serve(ln)
				}
				if !errors.Is(err, http.ErrServerClosed) {
					failed <- err
				}
			})
		}
	}
	a.Log.Info("the platform is running", "agents", a.Config.Gateway.PublicURL, "dashboard", a.Config.Admin.PublicURL)

	select {
	case <-ctx.Done():
		err = nil
	case err = <-failed:
	}
	a.Log.Info("stopping")
	stop, done := context.WithTimeout(context.WithoutCancel(ctx), drain)
	defer done()
	var stopping sync.WaitGroup
	for _, s := range servers {
		stopping.Go(func() {
			if s.http.Shutdown(stop) != nil {
				_ = s.http.Close()
			}
		})
	}
	stopping.Wait()
	cancel()
	wg.Wait()
	return err
}

// listen opens an address. The name localhost stands for IPv4 and for IPv6.
// With only one of them, a client that tries the other one first waits up to
// two seconds on Windows, or reaches another program.
func listen(ctx context.Context, address string) ([]net.Listener, error) {
	var lc net.ListenConfig
	addresses := []string{address}
	if host, port, _ := net.SplitHostPort(address); host == "localhost" {
		addresses = []string{"127.0.0.1:" + port}
		if probe, err := lc.Listen(ctx, "tcp6", "[::1]:0"); err == nil { // IPv6 can be switched off
			_ = probe.Close()
			addresses = append(addresses, "[::1]:"+port)
		}
	}
	var out []net.Listener
	for _, a := range addresses {
		ln, err := lc.Listen(ctx, "tcp", a)
		if err != nil {
			closeAll(out)
			return nil, err
		}
		out = append(out, ln)
	}
	return out, nil
}

func closeAll(listeners []net.Listener) {
	for _, ln := range listeners {
		_ = ln.Close()
	}
}

// newServer returns a server without limits for whole requests, because the
// answer of a model can stream for a long time. Handlers watch for silence.
func newServer(h http.Handler) *http.Server {
	// Clients and load balancers must be the ones to close an idle connection,
	// so that no request arrives just when it closes. They wait up to 2 minutes.
	return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 5 * time.Minute, MaxHeaderBytes: 64 << 10}
}

// welcome tells the operator what to do next and what is not safe yet.
func (a *App) welcome(ctx context.Context) error {
	n, err := a.People.Count(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		a.Log.Warn("there is no account yet. Create the first one here", "url", a.SetupURL())
	}
	for name, s := range map[string]struct {
		listen, url string
		tls         config.TLS
	}{
		"gateway": {a.Config.Gateway.Listen, a.Config.Gateway.PublicURL, a.Config.Gateway.TLS},
		"admin":   {a.Config.Admin.Listen, a.Config.Admin.PublicURL, a.Config.Admin.TLS},
	} {
		host, _, _ := net.SplitHostPort(s.listen)
		ip := net.ParseIP(host)
		local := host == "localhost" || ip != nil && ip.IsLoopback()
		if !local && s.tls.Cert == "" && strings.HasPrefix(s.url, "http:") {
			a.Log.Warn("other machines can connect, but the connection is not encrypted. Set the TLS files, or put a proxy with TLS in front and set the public URL", "listener", name, "address", s.listen)
		}
	}
	return nil
}

// SetupURL returns the page that creates the first account. The code is in the
// fragment, which browsers do not send, so it stays out of the logs of proxies.
func (a *App) SetupURL() string {
	return a.Config.Admin.PublicURL + "/setup#" + api.SetupToken(a.Keys)
}

// health adds the endpoints that load balancers and container platforms ask.
func (a *App) health(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := a.DB.Ping(ctx); err != nil {
			a.Log.Error("the database does not answer", "error", err)
			http.Error(w, "the database does not answer", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
}

// cors lets web applications on the configured origins read answers. All other
// origins get no permission from this server, and browsers then refuse.
func cors(next http.Handler, origins []string) http.Handler {
	if len(origins) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		h := w.Header()
		h.Add("Vary", "Origin")
		if !slices.Contains(origins, origin) {
			next.ServeHTTP(w, r)
			return
		}
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Expose-Headers", "X-Agentgov-Session, X-Agentgov-Task, X-Agentgov-Model, X-Agentgov-Decision, X-Agentgov-Cache, Retry-After, WWW-Authenticate")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			h.Set("Access-Control-Allow-Methods", "GET, POST")
			h.Set("Access-Control-Allow-Headers", r.Header.Get("Access-Control-Request-Headers"))
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
