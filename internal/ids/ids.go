package ids

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"strings"
	"time"

	"github.com/google/uuid"
)

func New() string {
	return uuid.Must(uuid.NewV7()).String()
}

func Valid(s string) bool {
	if len(s) != 36 {
		return false
	}
	_, err := uuid.Parse(s)
	return err == nil
}

const (
	tokenAlphabet  = "abcdefghijklmnopqrstuvwxyz234567"
	APITokenPrefix = "we_"
	apiTokenBytes  = 30
)

var enc = base32.NewEncoding(tokenAlphabet).WithPadding(base32.NoPadding)

func Token(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return enc.EncodeToString(b)
}

func APIToken() string { return APITokenPrefix + Token(apiTokenBytes) }

// ContainsAPIToken looks for a complete issued-format credential. A producer
// may embed one in a longer field, including immediately before a suffix.
func ContainsAPIToken(text string) bool {
	return containsIssuedToken(text, APITokenPrefix, apiTokenBytes)
}

// ContainsControlCredential covers account tokens and separately issued
// subscriber and named-agent capabilities in data-plane content.
func ContainsControlCredential(text string) bool {
	return ContainsAPIToken(text) ||
		containsIssuedToken(text, "we_portal_", 32) ||
		containsIssuedToken(text, "we_enroll_", 32) ||
		containsIssuedToken(text, "we_connect_", 32) ||
		containsIssuedToken(text, "we_agent_", 32) ||
		containsIssuedToken(text, "we_heartbeat_", 32) ||
		containsIssuedToken(text, "we_status_", 32)
}

func containsIssuedToken(text, prefix string, bytes int) bool {
	size := enc.EncodedLen(bytes)
	for {
		_, payload, found := strings.Cut(text, prefix)
		if !found {
			return false
		}
		if len(payload) >= size && strings.Trim(payload[:size], tokenAlphabet) == "" {
			return true
		}
		text = payload
	}
}

func Hash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func Prefix(token string) string {
	if i := strings.IndexByte(token, '_'); i >= 0 && len(token) >= i+7 {
		return token[:i+7]
	}
	if len(token) > 6 {
		return token[:6]
	}
	return token
}

func FromTime(t time.Time) string {
	ms := uint64(t.UnixMilli())
	if t.UnixMilli() < 0 {
		ms = 0
	}
	var u uuid.UUID
	u[0], u[1], u[2], u[3], u[4], u[5] = byte(ms>>40), byte(ms>>32), byte(ms>>24), byte(ms>>16), byte(ms>>8), byte(ms)
	u[6] = 0x70
	u[8] = 0x80
	return u.String()
}
