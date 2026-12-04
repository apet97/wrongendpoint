// Package redact produces display representations of captured requests with credentials
// and personal data masked. It never modifies stored data: callers pass copies, and the
// original bytes stay available for signature verification and replay.
package redact

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/wrongendpoint/wrongendpoint/internal/delivery"
	"github.com/wrongendpoint/wrongendpoint/internal/rules"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// Mask replaces a redacted value.
const Mask = "[REDACTED]"

// Headers masks credential headers (always) and the additional configured names.
func Headers(headers []api.Header, extra []string) (out []api.Header, redacted []string) {
	more := map[string]bool{}
	for _, name := range extra {
		more[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
	}
	out = make([]api.Header, len(headers))
	seen := map[string]bool{}
	for i, h := range headers {
		out[i] = h
		canon := http.CanonicalHeaderKey(h.Name)
		if delivery.IsSensitiveHeader(h.Name) || more[canon] {
			out[i].Value = Mask
			if !seen[canon] {
				seen[canon] = true
				redacted = append(redacted, "header:"+canon)
			}
		}
	}
	return out, redacted
}

func sensitiveParam(name string) bool {
	l := strings.ToLower(name)
	return l == "key" || l == "sig" || strings.Contains(l, "token") || strings.Contains(l, "secret") || strings.Contains(l, "password") ||
		strings.Contains(l, "api_key") || strings.Contains(l, "apikey") || strings.Contains(l, "signature")
}

// Query parses a raw query string into ordered pairs and masks credential-like parameters.
func Query(raw string, reveal bool) (out []api.Header, redacted []string) {
	out = []api.Header{}
	if raw == "" {
		return out, nil
	}
	for _, part := range strings.Split(raw, "&") {
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		name, err := url.QueryUnescape(k)
		if err != nil {
			name = k
		}
		value, err := url.QueryUnescape(v)
		if err != nil {
			value = v
		}
		if !reveal && sensitiveParam(name) && value != "" {
			value = Mask
			redacted = append(redacted, "query:"+name)
		}
		out = append(out, api.Header{Name: name, Value: value})
		if len(out) >= 500 {
			break
		}
	}
	return out, redacted
}

// RawQuery returns the query string with credential-like parameter values masked.
func RawQuery(raw string) string {
	if raw == "" {
		return raw
	}
	parts := strings.Split(raw, "&")
	for i, part := range parts {
		k, v, found := strings.Cut(part, "=")
		name, err := url.QueryUnescape(k)
		if err != nil {
			name = k
		}
		if found && v != "" && sensitiveParam(name) {
			parts[i] = k + "=" + url.QueryEscape(Mask)
		}
	}
	return strings.Join(parts, "&")
}

var (
	emailRe  = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	bearerRe = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/\-]{8,}=*`)
	cardRe   = regexp.MustCompile(`\b(?:\d[ \-]?){12,18}\d\b`)
)

func luhn(digits string) bool {
	sum, double := 0, false
	n := 0
	for i := len(digits) - 1; i >= 0; i-- {
		c := digits[i]
		if c < '0' || c > '9' {
			continue
		}
		d := int(c - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
		n++
	}
	return n >= 13 && n <= 19 && sum%10 == 0
}

type patterns struct {
	email, card, bearer bool
}

func (p patterns) any() bool { return p.email || p.card || p.bearer }

func (p patterns) apply(s string, hit map[string]bool) string {
	if p.bearer {
		s = bearerRe.ReplaceAllStringFunc(s, func(string) string { hit["pattern:bearer_token"] = true; return "Bearer " + Mask })
	}
	if p.email {
		s = emailRe.ReplaceAllStringFunc(s, func(string) string { hit["pattern:email"] = true; return Mask })
	}
	if p.card {
		s = cardRe.ReplaceAllStringFunc(s, func(m string) string {
			if !luhn(m) {
				return m
			}
			hit["pattern:credit_card"] = true
			return Mask
		})
	}
	return s
}

// Body returns the display representation of a body. JSON documents (and URL-encoded
// forms are left as text) have matching fields replaced; the configured detectors run on
// string values, or on the whole text for non-JSON bodies. changed reports whether the
// result differs from the input.
func Body(body []byte, cfg api.Redaction) (out []byte, fields []string, changed bool) {
	var p patterns
	for _, name := range cfg.Patterns {
		switch name {
		case "email":
			p.email = true
		case "credit_card":
			p.card = true
		case "bearer_token":
			p.bearer = true
		}
	}
	if len(cfg.JSONFields) == 0 && !p.any() {
		return body, nil, false
	}
	hit := map[string]bool{}
	if doc, ok := rules.DecodeJSON(body); ok {
		names := map[string]bool{}
		var paths [][]rules.PathSegment
		for _, f := range cfg.JSONFields {
			f = strings.TrimSpace(f)
			if f == "" {
				continue
			}
			if strings.ContainsAny(f, ".[$") {
				if segs, err := rules.ParsePath(f); err == nil && len(segs) > 0 {
					paths = append(paths, segs)
				}
				continue
			}
			names[strings.ToLower(f)] = true
		}
		doc = walk(doc, names, p, hit, "")
		for _, segs := range paths {
			if maskPath(doc, segs) {
				hit["body:"+pathString(segs)] = true
			}
		}
		if len(hit) == 0 {
			return body, nil, false
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(doc); err != nil {
			return []byte(Mask), []string{"body"}, true
		}
		return bytes.TrimRight(buf.Bytes(), "\n"), sortedKeys(hit), true
	}
	if !p.any() {
		return body, nil, false
	}
	text := p.apply(string(body), hit)
	if len(hit) == 0 {
		return body, nil, false
	}
	return []byte(text), sortedKeys(hit), true
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func walk(v any, names map[string]bool, p patterns, hit map[string]bool, path string) any {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			child := k
			if path != "" {
				child = path + "." + k
			}
			if names[strings.ToLower(k)] {
				t[k] = Mask
				hit["body:"+k] = true
				continue
			}
			t[k] = walk(e, names, p, hit, child)
		}
		return t
	case []any:
		for i, e := range t {
			t[i] = walk(e, names, p, hit, path)
		}
		return t
	case string:
		if p.any() {
			return p.apply(t, hit)
		}
	}
	return v
}

func maskPath(root any, segs []rules.PathSegment) bool {
	parent, ok := rules.Lookup(root, segs[:len(segs)-1])
	if !ok {
		return false
	}
	last := segs[len(segs)-1]
	switch t := parent.(type) {
	case map[string]any:
		if _, exists := t[last.Key]; exists && !last.IsIndex {
			t[last.Key] = Mask
			return true
		}
	case []any:
		if last.IsIndex && last.Index < len(t) {
			t[last.Index] = Mask
			return true
		}
	}
	return false
}

func pathString(segs []rules.PathSegment) string {
	var sb strings.Builder
	for i, s := range segs {
		if s.IsIndex {
			sb.WriteString("[" + itoa(s.Index) + "]")
			continue
		}
		if i > 0 {
			sb.WriteByte('.')
		}
		sb.WriteString(s.Key)
	}
	return sb.String()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// ValidPattern reports whether name is a built-in detector.
func ValidPattern(name string) bool {
	return name == "email" || name == "credit_card" || name == "bearer_token"
}

// searchBodyLimit bounds the part of a body that is searchable.
const searchBodyLimit = 64 << 10

// SearchText builds the lower-case text that event search matches: the path, the query
// string, the headers and the first part of a text body.
//
// Values that are always masked for display (credential headers and credential-like
// query parameters) are left out. Otherwise a user without the reveal permission could
// test guesses about a secret with substring searches, and the secret would be stored a
// second time in clear text. Header names stay searchable.
//
// Body text is included as received. Fields that an endpoint masks by configuration are
// therefore still matched by search; see docs/threat-model.md.
func SearchText(path, rawQuery string, headers []api.Header, body []byte) string {
	var sb strings.Builder
	sb.WriteString(path)
	sb.WriteByte('\n')
	sb.WriteString(RawQuery(rawQuery))
	sb.WriteByte('\n')
	for _, h := range headers {
		if sb.Len() > 16<<10 {
			break
		}
		sb.WriteString(h.Name)
		if !delivery.IsSensitiveHeader(h.Name) {
			sb.WriteString(": ")
			sb.WriteString(h.Value)
		}
		sb.WriteByte('\n')
	}
	b := body
	if len(b) > searchBodyLimit {
		b = b[:searchBodyLimit]
		// Do not end inside a multi-byte character.
		for i := 0; i < 4 && len(b) > 0 && !utf8.Valid(b); i++ {
			b = b[:len(b)-1]
		}
	}
	if utf8.Valid(b) && bytes.IndexByte(b, 0) < 0 {
		sb.Write(b)
	}
	// PostgreSQL text accepts neither NUL nor invalid UTF-8.
	return strings.ToLower(strings.ToValidUTF8(strings.ReplaceAll(sb.String(), "\x00", ""), ""))
}
