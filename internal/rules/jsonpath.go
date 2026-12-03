// Package rules implements the bounded, declarative matching and transformation
// language used by routes and mock endpoints.
//
// Rules are data, not code: structured conditions, regular expressions (RE2, linear
// time) and CEL expressions. CEL is not Turing complete, has no I/O, and every
// evaluation runs under a cost limit and a deadline.
package rules

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// PathSegment is one step of a JSON path: an object key or an array index.
type PathSegment struct {
	Key     string
	Index   int
	IsIndex bool
}

// ParsePath parses a JSON path subset: "$.a.b[0]['key']" or the equivalent "a.b[0].key".
// It covers the normalized paths of RFC 9535 plus dot notation; filters and wildcards
// are intentionally not supported.
func ParsePath(path string) ([]PathSegment, error) {
	p := strings.TrimSpace(path)
	p = strings.TrimPrefix(p, "$")
	var segs []PathSegment
	for len(p) > 0 {
		switch p[0] {
		case '.':
			p = p[1:]
			if p == "" {
				return nil, errors.New("path ends with a dot")
			}
			if p[0] == '[' {
				continue
			}
			end := strings.IndexAny(p, ".[")
			if end < 0 {
				end = len(p)
			}
			if end == 0 {
				return nil, errors.New("empty path segment")
			}
			segs = append(segs, PathSegment{Key: p[:end]})
			p = p[end:]
		case '[':
			end := -1
			if len(p) > 1 && (p[1] == '\'' || p[1] == '"') {
				quote := p[1]
				var sb strings.Builder
				i := 2
				for ; i < len(p); i++ {
					if p[i] == '\\' && i+1 < len(p) {
						i++
						sb.WriteByte(p[i])
						continue
					}
					if p[i] == quote {
						break
					}
					sb.WriteByte(p[i])
				}
				if i+1 >= len(p) || p[i] != quote || p[i+1] != ']' {
					return nil, errors.New("unterminated quoted key")
				}
				segs = append(segs, PathSegment{Key: sb.String()})
				p = p[i+2:]
				continue
			}
			end = strings.IndexByte(p, ']')
			if end < 0 {
				return nil, errors.New("missing ]")
			}
			n, err := strconv.Atoi(p[1:end])
			if err != nil || n < 0 {
				return nil, fmt.Errorf("invalid array index %q", p[1:end])
			}
			segs = append(segs, PathSegment{Index: n, IsIndex: true})
			p = p[end+1:]
		default:
			if len(segs) > 0 {
				return nil, fmt.Errorf("unexpected character %q", p[0])
			}
			end := strings.IndexAny(p, ".[")
			if end < 0 {
				end = len(p)
			}
			segs = append(segs, PathSegment{Key: p[:end]})
			p = p[end:]
		}
		if len(segs) > 64 {
			return nil, errors.New("path is too deep")
		}
	}
	return segs, nil
}

// Lookup returns the value at path inside a decoded JSON document.
func Lookup(root any, segs []PathSegment) (any, bool) {
	cur := root
	for _, s := range segs {
		switch v := cur.(type) {
		case map[string]any:
			if s.IsIndex {
				return nil, false
			}
			next, ok := v[s.Key]
			if !ok {
				return nil, false
			}
			cur = next
		case []any:
			idx := s.Index
			if !s.IsIndex {
				n, err := strconv.Atoi(s.Key)
				if err != nil {
					return nil, false
				}
				idx = n
			}
			if idx < 0 || idx >= len(v) {
				return nil, false
			}
			cur = v[idx]
		default:
			return nil, false
		}
	}
	return cur, true
}
