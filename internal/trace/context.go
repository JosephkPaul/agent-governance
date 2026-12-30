package trace

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Context connects the platform's spans with those of the agent.
type Context struct {
	TraceID  string // empty until it is known
	ParentID string
}

// ParseContext reads a W3C traceparent value. An unusable one gives an empty
// context.
func ParseContext(traceparent string) Context {
	parts := strings.Split(traceparent, "-")
	if len(parts) < 4 || !isHex(parts[1], 32) || !isHex(parts[2], 16) {
		return Context{}
	}
	return Context{TraceID: parts[1], ParentID: parts[2]}
}

func isHex(s string, n int) bool {
	if len(s) != n || strings.Trim(s, "0") == "" {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && s == strings.ToLower(s)
}

// Header returns the traceparent value that makes a span the parent of what
// another program records.
func (c Context) Header(spanID string) string { return "00-" + c.TraceID + "-" + spanID + "-01" }

// IDOfSession returns the trace that holds all spans of a session whose agent
// sends no trace context.
func IDOfSession(sessionID string) string {
	sum := sha256.Sum256([]byte("trace:" + sessionID))
	return hex.EncodeToString(sum[:16])
}

// NewSpanID returns a random span ID.
func NewSpanID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}
