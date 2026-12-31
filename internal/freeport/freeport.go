// Package freeport finds addresses for the servers of tests.
package freeport

import (
	"math/rand/v2"
	"net"
	"strconv"
	"testing"
)

// Address returns a local address that nothing listens on. Its port lies below
// the ones that systems give to outgoing connections, so that no other test
// gets it by chance before the server starts.
func Address(t testing.TB) string {
	t.Helper()
	for range 100 {
		address := "127.0.0.1:" + strconv.Itoa(20_000+rand.IntN(12_000)) //nolint:gosec // nobody gains from guessing it
		if ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", address); err == nil {
			_ = ln.Close()
			return address
		}
	}
	t.Fatal("no address is free")
	return ""
}
