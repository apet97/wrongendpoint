package config

import (
	"crypto/hmac"
	"crypto/sha256"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const SessionCookie = "we_session"
const OIDCCookie = "we_oidc_browser"

// DataCredentials identifies platform-owned credential carriers at ingress and
// when opening older captures for disclosure or delivery.
type DataCredentials struct {
	metricsToken, setupToken string
	cookieValues             map[string]struct{}
}

func (c *Config) DataCredentials() DataCredentials {
	return DataCredentials{metricsToken: c.MetricsToken, setupToken: c.SetupToken}
}

// PublicSearchVersion binds a projection to the credential policy used to
// build it. The keyed mark discloses no operator literals. Only uppercase
// letters are used so it cannot match any lowercased search term.
func (c *Config) PublicSearchVersion() string {
	mac := hmac.New(sha256.New, c.SecretKey)
	mac.Write([]byte("wrongendpoint/public-search/v1\x00" + c.MetricsToken + "\x00" + c.SetupToken))
	var version strings.Builder
	version.WriteString("PUBLIC")
	for _, b := range mac.Sum(nil)[:16] {
		version.WriteByte('A' + b>>4)
		version.WriteByte('A' + b&15)
	}
	return version.String()
}

func platformCookie(name string) bool {
	return strings.EqualFold(name, SessionCookie) || strings.EqualFold(name, OIDCCookie)
}

// WithCookies binds the platform's opaque values to this projection only.
// Inspect all lines before filtering any field, independent of field order.
func (c DataCredentials) WithCookies(lines []string) DataCredentials {
	c.cookieValues = maps.Clone(c.cookieValues)
	for _, line := range lines {
		for pair := range strings.SplitSeq(line, ";") {
			name, rawValue, ok := strings.Cut(strings.TrimSpace(pair), "=")
			if !ok || !platformCookie(strings.TrimSpace(name)) {
				continue
			}
			// Request.Cookie accepts whitespace before the equals sign.
			cookies, err := http.ParseCookie(strings.TrimSpace(name) + "=" + rawValue)
			if err == nil && len(cookies) == 1 && cookies[0].Value != "" {
				if c.cookieValues == nil {
					c.cookieValues = make(map[string]struct{})
				}
				c.cookieValues[cookies[0].Value] = struct{}{}
			}
		}
	}
	return c
}

func (c DataCredentials) HasPlatformCookies() bool { return len(c.cookieValues) > 0 }

func (c DataCredentials) WithHeaderCookies(fields []api.Header) DataCredentials {
	var lines []string
	for _, h := range fields {
		if strings.EqualFold(h.Name, "Cookie") {
			lines = append(lines, h.Value)
		}
	}
	return c.WithCookies(lines)
}

func (c DataCredentials) PublicHeaders(fields []api.Header) []api.Header {
	kept := make([]api.Header, 0, len(fields))
	for _, h := range fields {
		if value, ok := c.PublicHeader(h.Name, h.Value); ok {
			h.Value = value
			kept = append(kept, h)
		}
	}
	return kept
}

// Preserve unrelated cookie pairs and separate Cookie fields. Malformed pairs
// cannot be safely distinguished from credentials by subsequent HTTP parsers.
func (c DataCredentials) cleanCookie(line string) string {
	var kept []string
	for pair := range strings.SplitSeq(line, ";") {
		pair = strings.TrimSpace(pair)
		cookies, err := http.ParseCookie(pair)
		if err == nil && len(cookies) == 1 && !strings.Contains(pair, ",") && !platformCookie(cookies[0].Name) && !c.platformToken(cookies[0].Name) && !c.platformToken(cookies[0].Value) {
			kept = append(kept, pair)
		}
	}
	return strings.Join(kept, "; ")
}

func (c DataCredentials) platformToken(value string) bool {
	for secret := range c.cookieValues {
		if strings.Contains(value, secret) {
			return true
		}
	}
	return ids.ContainsControlCredential(value) ||
		(value != "" && (value == c.metricsToken || value == c.setupToken))
}

// Receiver output and transport errors can embed a credential in arbitrary
// text, including inside JSON strings.
func (c DataCredentials) ContainsOutputCredential(value string) bool {
	return c.platformToken(value) ||
		(c.metricsToken != "" && strings.Contains(value, c.metricsToken)) ||
		(c.setupToken != "" && strings.Contains(value, c.setupToken))
}

// ContainsOutputHeaderCredential recognizes credentials after HTTP header-name
// canonicalization has changed their case.
func (c DataCredentials) ContainsOutputHeaderCredential(name string) bool {
	folded := strings.ToLower(name)
	if c.ContainsOutputCredential(name) || ids.ContainsControlCredential(folded) {
		return true
	}
	for secret := range c.cookieValues {
		if strings.Contains(folded, strings.ToLower(secret)) {
			return true
		}
	}
	return (c.metricsToken != "" && strings.Contains(folded, strings.ToLower(c.metricsToken))) ||
		(c.setupToken != "" && strings.Contains(folded, strings.ToLower(c.setupToken)))
}

// OutputHeader removes platform credential carriers without masking ordinary
// receiver authentication echoes. Those echoes require separate disclosure authority.
func (c DataCredentials) OutputHeader(name, value string) (string, bool) {
	if c.ContainsOutputCredential(name) || c.ContainsOutputCredential(value) {
		return "", false
	}
	if strings.EqualFold(name, "Set-Cookie") {
		key, _, _ := strings.Cut(value, "=")
		if platformCookie(strings.TrimSpace(key)) {
			return "", false
		}
	}
	return c.PublicHeader(name, value)
}

func (c DataCredentials) platformAuthorization(value string, reserveBearerPrefix bool) bool {
	for value != "" {
		value = strings.TrimLeft(value, " \t")
		part, next, _ := strings.Cut(value, ",")
		split := strings.IndexAny(part, " \t")
		if split >= 0 && strings.EqualFold(part[:split], "Bearer") {
			candidate := strings.TrimLeft(value[split:], " \t")
			if reserveBearerPrefix && strings.HasPrefix(candidate, ids.APITokenPrefix) {
				return true
			}
			// The metrics endpoint accepts the operator's literal token. A
			// space or comma inside it is part of the credential.
			for _, secret := range []string{c.metricsToken, c.setupToken} {
				if secret == "" {
					continue
				}
				if tail, ok := strings.CutPrefix(candidate, secret); ok {
					tail = strings.TrimLeft(tail, " \t")
					if tail == "" || tail[0] == ',' {
						return true
					}
				}
			}
		}
		value = next
	}
	return false
}

// URL policy reserves the platform namespace even for incomplete credentials.
func (c DataCredentials) protectedURLValue(value string) bool {
	return strings.HasPrefix(value, ids.APITokenPrefix) || c.platformToken(value)
}

// A protected request target is refused as a whole. Rewriting it could cause
// URL-bound verification to authenticate bytes other than those sent.
func (c DataCredentials) ProtectedTarget(u *url.URL) bool {
	for range c.ProtectedTargetFields(u) {
		return true
	}
	return false
}

// ProtectedTargetFields yields the decoded carrier and value so historical
// projections can also exclude aliases. A path segment has no carrier name.
// An empty pair means individual components cannot be safely distinguished.
func (c DataCredentials) ProtectedTargetFields(u *url.URL) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		if u.User != nil || u.Opaque != "" || c.platformToken(u.Host) || c.platformToken(u.Fragment) {
			yield("", "")
			return
		}
		for part := range strings.SplitSeq(u.Path, "/") {
			if c.protectedURLValue(part) && !yield("", part) {
				return
			}
		}
		for pair := range strings.FieldsFuncSeq(u.RawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
			key, value, _ := strings.Cut(pair, "=")
			key, kerr := url.QueryUnescape(key)
			value, verr := url.QueryUnescape(value)
			if kerr != nil || verr != nil {
				yield("", "")
				return
			}
			protected := c.protectedURLValue(key) ||
				platformCookie(key) || strings.EqualFold(key, "setup_token") ||
				c.protectedURLValue(value) || c.platformAuthorization(value, true)
			if protected && !yield(key, value) {
				return
			}
		}
	}
}

// PublicHeader filters a single field without joining repeated values.
func (c DataCredentials) PublicHeader(name, value string) (string, bool) {
	canon := http.CanonicalHeaderKey(name)
	if strings.HasPrefix(canon, "X-Wrongendpoint-") || c.platformToken(name) {
		return "", false
	}
	switch canon {
	case "Referer", "Cookie2", "X-Original-Url", "X-Rewrite-Url", "X-Forwarded-Uri", "X-Request-Id":
		return "", false
	case "Cookie":
		value = c.cleanCookie(value)
		return value, value != ""
	}
	if c.platformToken(strings.TrimSpace(value)) || c.platformAuthorization(value, canon == "Authorization" || canon == "Proxy-Authorization") {
		return "", false
	}
	return value, true
}
