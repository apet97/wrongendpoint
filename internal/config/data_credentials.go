package config

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/apet97/wrongendpoint/internal/ids"
)

const SessionCookie = "we_session"
const OIDCCookie = "we_oidc_browser"

// DataCredentials identifies platform-owned credential carriers at ingress and
// when opening older captures for disclosure or delivery.
type DataCredentials struct{ metricsToken, setupToken string }

func (c *Config) DataCredentials() DataCredentials {
	return DataCredentials{metricsToken: c.MetricsToken, setupToken: c.SetupToken}
}

func platformCookie(name string) bool {
	return strings.EqualFold(name, SessionCookie) || strings.EqualFold(name, OIDCCookie)
}

// Preserve unrelated cookie pairs and separate Cookie fields. Malformed pairs
// cannot be safely distinguished from credentials by subsequent HTTP parsers.
func (c DataCredentials) cleanCookie(line string) string {
	var kept []string
	for pair := range strings.SplitSeq(line, ";") {
		pair = strings.TrimSpace(pair)
		cookies, err := http.ParseCookie(pair)
		if err == nil && len(cookies) == 1 && !strings.Contains(pair, ",") && !platformCookie(cookies[0].Name) && !c.platformToken(cookies[0].Value) {
			kept = append(kept, pair)
		}
	}
	return strings.Join(kept, "; ")
}

func (c DataCredentials) platformToken(value string) bool {
	return ids.ContainsAPIToken(value) ||
		(value != "" && (value == c.metricsToken || value == c.setupToken))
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
	if u.User != nil {
		return true
	}
	for part := range strings.SplitSeq(u.Path, "/") {
		if c.protectedURLValue(part) {
			return true
		}
	}
	for pair := range strings.FieldsFuncSeq(u.RawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
		key, value, _ := strings.Cut(pair, "=")
		key, kerr := url.QueryUnescape(key)
		value, verr := url.QueryUnescape(value)
		if kerr != nil || verr != nil || c.protectedURLValue(key) ||
			platformCookie(key) || strings.EqualFold(key, "setup_token") ||
			c.protectedURLValue(value) || c.platformAuthorization(value, true) {
			return true
		}
	}
	return false
}

// PublicHeader filters a single field without joining repeated values.
func (c DataCredentials) PublicHeader(name, value string) (string, bool) {
	canon := http.CanonicalHeaderKey(name)
	if strings.HasPrefix(canon, "X-Wrongendpoint-") {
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
