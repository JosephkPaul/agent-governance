package netguard

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestAllowed(t *testing.T) {
	for address, want := range map[string]string{ // allowed for: everyone, internal servers only, or nobody
		"93.184.215.14": "all", "2606:4700::1111": "all",
		"127.0.0.1": "internal", "::1": "internal", "10.1.2.3": "internal", "192.168.1.1": "internal", "::ffff:10.0.0.1": "internal", "fd12::1": "internal",
		"169.254.169.254": "none", "::ffff:169.254.169.254": "none", "fe80::1": "none", "fd00:ec2::254": "none", "fd00:ec2::23": "none", "fd20:ce::254": "none",
		"168.63.129.16": "none", "0.0.0.0": "none", "224.0.0.1": "none",
		"100.64.0.1": "internal", "2002:7f00:1::": "internal",
	} {
		ip := netip.MustParseAddr(address)
		got := "none"
		if Allowed(ip, true) {
			got = "internal"
		}
		if Allowed(ip, false) {
			got = "all"
		}
		if got != want {
			t.Errorf("%s: allowed for %s, want %s", address, got, want)
		}
	}
}

func TestClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/away" {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "hello")
	}))
	defer server.Close()
	if _, err := Client(false, time.Second).Get(server.URL); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("got %v, want a refusal to call this machine", err)
	}
	byName := strings.Replace(server.URL, "127.0.0.1", "localhost", 1)
	if _, err := Client(false, time.Second).Get(byName); err == nil {
		t.Error("a name that resolves to this machine must be refused too")
	}
	resp, err := Client(true, time.Second).Get(server.URL + "/away")
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Errorf("got %v, %v, want the redirect itself", resp, err)
	}
	if err == nil {
		_ = resp.Body.Close()
	}
}
