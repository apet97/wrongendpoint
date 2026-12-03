package rules

import (
	"bytes"
	"encoding/json"
	"mime"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

// Input is the request data that rules can read. It is built from an immutable event.
type Input struct {
	Method       string
	Path         string
	RawQuery     string
	ContentType  string
	Headers      [][2]string
	Body         []byte
	EventID      string
	EndpointID   string
	ReceivedAt   time.Time
	Verification string
	Params       map[string]string // mock path parameters

	parsed   bool
	jsonBody any
	jsonOK   bool
	headers  map[string]string
	query    map[string]string
}

// Header returns the first value of a header, compared case-insensitively.
func (in *Input) Header(name string) (string, bool) {
	v, ok := in.headerMap()[strings.ToLower(name)]
	return v, ok
}

func (in *Input) headerMap() map[string]string {
	if in.headers == nil {
		in.headers = make(map[string]string, len(in.Headers))
		for _, h := range in.Headers {
			k := strings.ToLower(h[0])
			if _, dup := in.headers[k]; !dup {
				in.headers[k] = h[1]
			}
		}
	}
	return in.headers
}

func (in *Input) queryMap() map[string]string {
	if in.query == nil {
		in.query = map[string]string{}
		if vals, err := url.ParseQuery(in.RawQuery); err == nil || len(vals) > 0 {
			for k, v := range vals {
				if len(v) > 0 {
					in.query[k] = v[0]
				}
			}
		}
	}
	return in.query
}

// maxJSONDepth bounds nesting so that hostile payloads cannot exhaust the stack.
const maxJSONDepth = 128

// DecodeJSON decodes a document with integers preserved as int64 where they fit and
// with a nesting-depth bound. It returns false when the input is not a single valid document.
func DecodeJSON(data []byte) (any, bool) {
	if len(bytes.TrimSpace(data)) == 0 || !depthOK(data) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if dec.More() {
		return nil, false
	}
	return normalizeNumbers(v), true
}

func depthOK(data []byte) bool {
	depth, inString, escaped := 0, false, false
	for _, c := range data {
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[':
			depth++
			if depth > maxJSONDepth {
				return false
			}
		case '}', ']':
			depth--
		}
	}
	return true
}

func normalizeNumbers(v any) any {
	switch t := v.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i
		}
		f, err := t.Float64()
		if err != nil {
			return t.String()
		}
		return f
	case map[string]any:
		for k, e := range t {
			t[k] = normalizeNumbers(e)
		}
	case []any:
		for i, e := range t {
			t[i] = normalizeNumbers(e)
		}
	}
	return v
}

// JSON returns the decoded body. JSON bodies decode to their document; URL-encoded forms
// decode to an object of first values. Other bodies return false.
func (in *Input) JSON() (any, bool) {
	if in.parsed {
		return in.jsonBody, in.jsonOK
	}
	in.parsed = true
	mt, _, _ := mime.ParseMediaType(in.ContentType)
	if mt == "application/x-www-form-urlencoded" {
		if vals, err := url.ParseQuery(string(in.Body)); err == nil {
			m := make(map[string]any, len(vals))
			for k, v := range vals {
				if len(v) > 0 {
					m[k] = v[0]
				}
			}
			in.jsonBody, in.jsonOK = m, true
			return in.jsonBody, true
		}
	}
	in.jsonBody, in.jsonOK = DecodeJSON(in.Body)
	return in.jsonBody, in.jsonOK
}

// Vars returns the variables visible to CEL expressions.
func (in *Input) Vars() map[string]any {
	body, _ := in.JSON()
	raw := ""
	if utf8.Valid(in.Body) {
		raw = string(in.Body)
	}
	params := in.Params
	if params == nil {
		params = map[string]string{}
	}
	return map[string]any{
		"method":       in.Method,
		"path":         in.Path,
		"query":        in.queryMap(),
		"headers":      in.headerMap(),
		"body":         body,
		"raw":          raw,
		"content_type": in.ContentType,
		"params":       params,
		"event": map[string]any{
			"id":           in.EventID,
			"endpoint_id":  in.EndpointID,
			"received_at":  in.ReceivedAt.UTC().Format(time.RFC3339Nano),
			"verification": in.Verification,
			"size":         int64(len(in.Body)),
		},
	}
}
