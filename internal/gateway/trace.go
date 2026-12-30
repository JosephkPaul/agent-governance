package gateway

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
)

// traceContext connects the gateway's spans with those of the agent.
type traceContext struct {
	id     string // empty until the session is known
	parent string
}

// traceOf reads the W3C trace context of a request.
func traceOf(r *http.Request) traceContext {
	parts := strings.Split(r.Header.Get("Traceparent"), "-")
	if len(parts) < 4 || !isHex(parts[1], 32) || !isHex(parts[2], 16) {
		return traceContext{}
	}
	return traceContext{id: parts[1], parent: parts[2]}
}

func isHex(s string, n int) bool {
	if len(s) != n || strings.Trim(s, "0") == "" {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && s == strings.ToLower(s)
}

// traceOfSession returns the trace that holds all spans of a session whose
// agent sends no trace context.
func traceOfSession(sessionID string) string {
	sum := sha256.Sum256([]byte("trace:" + sessionID))
	return hex.EncodeToString(sum[:16])
}

func newSpanID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}
