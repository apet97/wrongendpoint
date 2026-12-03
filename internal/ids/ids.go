// Package ids generates identifiers and unguessable tokens.
package ids

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"strings"
	"time"

	"github.com/google/uuid"
)

// New returns a time-ordered UUIDv7 string. Lexical order follows creation order
// at millisecond granularity, which keeps primary-key inserts append-mostly.
func New() string {
	return uuid.Must(uuid.NewV7()).String()
}

// Valid reports whether s is a canonical UUID.
func Valid(s string) bool {
	if len(s) != 36 {
		return false
	}
	_, err := uuid.Parse(s)
	return err == nil
}

var enc = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// Token returns n random bytes as lower-case base32 text (URL and hostname safe).
func Token(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return enc.EncodeToString(b)
}

// APIToken returns a new API token secret with a recognizable prefix.
func APIToken() string { return "we_" + Token(30) }

// Hash returns the SHA-256 digest used to look up high-entropy tokens.
// Tokens carry at least 160 bits of entropy, so a fast hash is appropriate.
func Hash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// Prefix returns the non-secret display prefix of a token.
func Prefix(token string) string {
	if i := strings.IndexByte(token, '_'); i >= 0 && len(token) >= i+7 {
		return token[:i+7]
	}
	if len(token) > 6 {
		return token[:6]
	}
	return token
}

// FromTime returns the smallest UUIDv7 for a timestamp. Because identifiers are time
// ordered, "id >= FromTime(t)" selects rows created at or after t using the primary index.
func FromTime(t time.Time) string {
	ms := uint64(t.UnixMilli())
	if t.UnixMilli() < 0 {
		ms = 0
	}
	var u uuid.UUID
	u[0], u[1], u[2], u[3], u[4], u[5] = byte(ms>>40), byte(ms>>32), byte(ms>>24), byte(ms>>16), byte(ms>>8), byte(ms)
	u[6] = 0x70 // version 7
	u[8] = 0x80 // RFC 4122 variant
	return u.String()
}
