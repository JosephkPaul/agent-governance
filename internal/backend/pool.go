package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/JosephkPaul/agent-governance/internal/llm"
	"github.com/JosephkPaul/agent-governance/internal/netguard"
)

// Pool sends requests to the model servers. It limits how many run on a server
// at the same time, and leaves a server alone for a while when it fails.
type Pool struct {
	mu      sync.Mutex
	lanes   map[string]*lane // by backend ID
	seconds map[string]float64
	inside  *http.Client
	outside *http.Client
}

// lane is the state of one server.
type lane struct {
	limit    int64
	slots    chan struct{} // nil without a limit
	failures int
	paused   time.Time
}

const (
	tolerated   = 3 // failures in a row before a server is left alone
	pause       = 30 * time.Second
	longestWait = time.Minute
	smoothing   = 0.2 // weight of the newest measurement
)

// NewPool returns a pool.
func NewPool() *Pool {
	return &Pool{lanes: make(map[string]*lane), seconds: make(map[string]float64), inside: netguard.Client(true, 0), outside: netguard.Client(false, 0)}
}

// Unavailable says that a server cannot take a request now, so another one may
// be asked instead. Nothing has been sent to the agent yet.
type Unavailable struct {
	Status     int // HTTP status of the server, or 0
	RetryAfter time.Duration
	Err        error
}

func (u *Unavailable) Error() string {
	if u.Err != nil {
		return u.Err.Error()
	}
	return fmt.Sprintf("the model server answered %d %s", u.Status, http.StatusText(u.Status))
}

func (u *Unavailable) Unwrap() error { return u.Err }

// Reason says for agents what has happened. They need not know the addresses
// of the servers that the gateway protects.
func (u *Unavailable) Reason() string {
	var network *net.OpError
	var request *url.Error
	if errors.As(u.Err, &network) || errors.As(u.Err, &request) {
		return "the connection to the model server failed"
	}
	return u.Error()
}

var errBusy = errors.New("the model server is busy")

func (p *Pool) lane(b *Backend) *lane {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := p.lanes[b.ID]
	if l == nil || l.limit != b.MaxConcurrency {
		l = &lane{limit: b.MaxConcurrency}
		if l.limit > 0 {
			l.slots = make(chan struct{}, l.limit)
		}
		p.lanes[b.ID] = l
	}
	return l
}

// Ready reports whether a server is worth asking.
func (p *Pool) Ready(backendID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := p.lanes[backendID]
	return l == nil || time.Now().After(l.paused)
}

// Seconds returns the smoothed duration of a call to a deployment, or 0.
func (p *Pool) Seconds(deploymentID string) float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seconds[deploymentID]
}

// Measured adds the duration of a completed call.
func (p *Pool) Measured(deploymentID string, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	old, known := p.seconds[deploymentID]
	if !known {
		old = d.Seconds()
	}
	p.seconds[deploymentID] = old + smoothing*(d.Seconds()-old)
}

func (p *Pool) failed(l *lane, wait time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l.failures++
	if l.failures >= tolerated && wait == 0 {
		wait = pause
	}
	if wait > 0 {
		// After the pause one more failure is enough to pause again.
		l.paused, l.failures = time.Now().Add(min(wait, longestWait)), tolerated-1
	}
}

func (p *Pool) worked(l *lane) {
	p.mu.Lock()
	defer p.mu.Unlock()
	l.failures, l.paused = 0, time.Time{}
}

// Send posts a request to a server. It waits at most patience for a free
// place. The caller must close the body of the response, which frees the place.
// A server that cannot answer gives *Unavailable; every other status is the
// server's answer to the agent.
func (p *Pool) Send(ctx context.Context, b *Backend, key, path string, header http.Header, body []byte, patience time.Duration) (*http.Response, error) {
	l := p.lane(b)
	release := func() {}
	if l.slots != nil {
		select {
		case l.slots <- struct{}{}:
		default:
			timer := time.NewTimer(patience)
			defer timer.Stop()
			select {
			case l.slots <- struct{}{}:
			case <-timer.C:
				return nil, &Unavailable{RetryAfter: 5 * time.Second, Err: errBusy}
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}
		release = sync.OnceFunc(func() { <-l.slots })
	}
	resp, err := p.post(ctx, b, key, path, header, body)
	if err != nil {
		release()
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		p.failed(l, 0)
		return nil, &Unavailable{Err: err}
	}
	switch {
	case resp.StatusCode >= 500, resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusRequestTimeout:
		note, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		_ = resp.Body.Close()
		release()
		seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		wait := time.Duration(seconds) * time.Second
		p.failed(l, wait)
		u := &Unavailable{Status: resp.StatusCode, RetryAfter: wait}
		if len(note) > 0 {
			u.Err = fmt.Errorf("the model server answered %d: %s", resp.StatusCode, bytes.TrimSpace(note))
		}
		return nil, u
	}
	p.worked(l)
	resp.Body = &place{resp.Body, release}
	return resp, nil
}

func (p *Pool) post(ctx context.Context, b *Backend, key, path string, header http.Header, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for name, values := range header {
		req.Header[name] = values
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "agentgov")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
		if path == llm.MessagesAPI.Path() {
			req.Header.Set("X-Api-Key", key) // where servers with this format look for it
		}
	}
	client := p.outside
	if b.inside() {
		client = p.inside
	}
	return client.Do(req)
}

// place frees a server's place when the answer has been read.
type place struct {
	io.ReadCloser
	release func()
}

func (p *place) Close() error {
	defer p.release()
	return p.ReadCloser.Close()
}
