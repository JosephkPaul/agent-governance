package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestPool(t *testing.T) {
	var status atomic.Int64
	status.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("the key is missing")
		}
		w.WriteHeader(int(status.Load()))
		_, _ = io.WriteString(w, "body")
	}))
	defer server.Close()
	b := &Backend{ID: "bck_1", BaseURL: server.URL, SelfHosted: true, MaxConcurrency: 1}
	p, ctx := NewPool(), t.Context()
	send := func(patience time.Duration) (*http.Response, error) {
		return p.Send(ctx, b, "k", "/v1/chat/completions", nil, []byte("{}"), patience)
	}

	first, err := send(0)
	if err != nil {
		t.Fatal(err)
	}
	var u *Unavailable
	if _, err := send(time.Millisecond); !errors.As(err, &u) || !errors.Is(err, errBusy) {
		t.Fatalf("got %v, want the only place to be taken", err)
	}
	_ = first.Body.Close()

	status.Store(http.StatusBadRequest)
	if resp, err := send(0); err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a client error is an answer, got %v", err)
	} else {
		_ = resp.Body.Close()
	}
	status.Store(http.StatusBadGateway)
	for range tolerated {
		if !p.Ready(b.ID) {
			t.Fatal("paused too early")
		}
		if _, err := send(0); !errors.As(err, &u) || u.Status != http.StatusBadGateway {
			t.Fatalf("got %v", err)
		}
	}
	if p.Ready(b.ID) {
		t.Error("the server failed three times in a row and must be left alone")
	}
	status.Store(http.StatusOK)
	if resp, err := send(0); err != nil {
		t.Fatal(err)
	} else {
		_ = resp.Body.Close()
	}
	if !p.Ready(b.ID) {
		t.Error("a success ends the pause")
	}

	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.Send(gone, b, "k", "/", nil, nil, 0); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if !p.Ready(b.ID) {
		t.Error("a request that the client cancelled says nothing about the server")
	}
	p.Measured("dep_1", 10*time.Second)
	p.Measured("dep_1", 20*time.Second)
	if s := p.Seconds("dep_1"); s != 12 {
		t.Errorf("got %v seconds, want 12", s)
	}
}

func TestPrivateAddresses(t *testing.T) {
	for url, want := range map[string]bool{"http://localhost:11434": true, "http://10.0.0.5:8000": true, "https://api.example.com": false} {
		if got := (&Backend{BaseURL: url}).inside(); got != want {
			t.Errorf("%s: got %v", url, got)
		}
	}
}
