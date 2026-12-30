// Package ids generates the identifiers used across the platform.
package ids

import (
	"crypto/rand"
	"encoding/base32"
	"strings"

	"github.com/google/uuid"
)

// encoding is Crockford's base32 alphabet in lower case. It keeps the
// lexicographic order of the underlying bytes and avoids ambiguous letters.
var encoding = base32.NewEncoding("0123456789abcdefghjkmnpqrstvwxyz").WithPadding(base32.NoPadding)

// New returns a prefixed, time-ordered identifier such as "agt_01jg3...".
// Time ordering keeps index inserts append-only in both databases.
func New(prefix string) string {
	id, err := uuid.NewV7()
	if err != nil {
		// NewV7 fails only when the system random source fails, and no
		// identifier can be trusted after that.
		panic("ids: no entropy: " + err.Error())
	}
	return prefix + "_" + encoding.EncodeToString(id[:])
}

// Secret returns n random bytes encoded as lower-case base32.
func Secret(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("ids: no entropy: " + err.Error())
	}
	return encoding.EncodeToString(b)
}

// Split separates a credential of the form "<id>_<secret>".
func Split(credential string) (id, secret string, ok bool) {
	i := strings.LastIndexByte(credential, '_')
	if i <= 0 || i == len(credential)-1 {
		return "", "", false
	}
	return credential[:i], credential[i+1:], true
}
