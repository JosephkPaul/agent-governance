// Package netguard provides the HTTP clients for calls to other servers. A
// gateway that fetches configured URLs is a popular way into internal
// networks, so the address is checked when it is dialled, after name
// resolution, and redirects are not followed.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"
)

func prefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, s := range list {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

var (
	// reserved ranges are neither private nor reachable on the internet.
	reserved = prefixes("100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"64:ff9b::/96", "64:ff9b:1::/48", "2001:db8::/32", "2002::/16")
	// metadata addresses hand out cloud credentials to whoever asks.
	metadata = prefixes("169.254.0.0/16", "fe80::/10", // most clouds
		"fd00:ec2::/32", "fd20:ce::/32", // AWS and Google over IPv6
		"168.63.129.16/32", "192.0.0.192/32", "100.100.100.200/32") // Azure, Oracle, and Alibaba
)

func in(ip netip.Addr, list []netip.Prefix) bool {
	for _, p := range list {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// Allowed reports whether an address may be called. Internal servers may be on
// private addresses and on this machine.
func Allowed(ip netip.Addr, internal bool) bool {
	ip = ip.Unmap().WithZone("")
	switch {
	case in(ip, metadata) || ip.IsMulticast() || ip.IsUnspecified():
		return false
	case internal:
		return true
	}
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !in(ip, reserved)
}

// Transport returns a transport that only connects to allowed addresses. When
// the environment names a proxy for a request, the proxy decides instead.
func Transport(internal bool) http.RoundTripper {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			if !Allowed(ap.Addr(), internal) {
				return fmt.Errorf("calls to %s are not allowed", ap.Addr())
			}
			return nil
		},
	}
	// A request gets lost when the server closes an idle connection at the same
	// moment, so the client closes it first. Servers in Python and Node.js wait
	// for 5 seconds, and the usual load balancers of hosted services for 60.
	idle := 50 * time.Second
	if internal {
		idle = 4 * time.Second
	}
	direct := &http.Transport{
		DialContext: dialer.DialContext, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConnsPerHost: 32, IdleConnTimeout: idle,
	}
	proxied := direct.Clone()
	proxied.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	proxied.Proxy = http.ProxyFromEnvironment
	return &transport{direct, proxied}
}

type transport struct{ direct, proxied *http.Transport }

func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if proxy, err := http.ProxyFromEnvironment(r); err == nil && proxy != nil {
		return t.proxied.RoundTrip(r)
	}
	return t.direct.RoundTrip(r)
}

// CloseIdleConnections supports http.Client.CloseIdleConnections.
func (t *transport) CloseIdleConnections() {
	t.direct.CloseIdleConnections()
	t.proxied.CloseIdleConnections()
}

// Cause returns why a request failed, without the address that Go puts into
// such errors.
func Cause(err error) error {
	var failed *url.Error
	if errors.As(err, &failed) {
		return failed.Err
	}
	return err
}

// Client returns a client that does not follow redirects. A timeout of zero
// leaves the limit to the request's context, as streams need it.
func Client(internal bool, timeout time.Duration) *http.Client {
	return &http.Client{
		Transport: Transport(internal), Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
