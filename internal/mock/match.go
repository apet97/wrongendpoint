// Package mock serves programmable mock HTTP endpoints.
package mock

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/wrongendpoint/wrongendpoint/internal/rules"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

type segment struct {
	literal string
	param   string // non-empty for {param}
}

// Pattern is a parsed path pattern: literal segments, {param} segments and an optional
// trailing /* wildcard that matches any remainder (including none).
type Pattern struct {
	segs     []segment
	wildcard bool
	literals int
	params   int
}

// ParsePattern validates and parses a path pattern such as /users/{id}/orders/*.
func ParsePattern(p string) (*Pattern, error) {
	if !strings.HasPrefix(p, "/") {
		return nil, errors.New("the path must start with /")
	}
	if strings.ContainsAny(p, "?#") {
		return nil, errors.New("the path must not contain a query string or fragment; use query conditions")
	}
	out := &Pattern{}
	seen := map[string]bool{}
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	if len(parts) == 1 && parts[0] == "" {
		return out, nil
	}
	for i, part := range parts {
		switch {
		case part == "*":
			if i != len(parts)-1 {
				return nil, errors.New("the * wildcard is only allowed as the last segment")
			}
			out.wildcard = true
		case strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}"):
			name := part[1 : len(part)-1]
			if name == "" || strings.ContainsAny(name, "{}/* ") {
				return nil, fmt.Errorf("invalid path parameter %q", part)
			}
			if seen[name] {
				return nil, fmt.Errorf("path parameter %q is used twice", name)
			}
			seen[name] = true
			out.segs = append(out.segs, segment{param: name})
			out.params++
		case strings.ContainsAny(part, "{}*"):
			return nil, fmt.Errorf("segment %q mixes literal text with a parameter or wildcard; a parameter must fill a whole segment", part)
		default:
			out.segs = append(out.segs, segment{literal: part})
			out.literals++
		}
		if len(out.segs) > 32 {
			return nil, errors.New("the path has too many segments")
		}
	}
	return out, nil
}

// Match tests an escaped request path and returns the path parameters.
func (p *Pattern) Match(escapedPath string) (map[string]string, bool) {
	parts := strings.Split(strings.TrimPrefix(escapedPath, "/"), "/")
	if len(parts) == 1 && parts[0] == "" {
		parts = nil
	}
	if len(parts) < len(p.segs) || (!p.wildcard && len(parts) != len(p.segs)) {
		return nil, false
	}
	var params map[string]string
	for i, seg := range p.segs {
		value, err := url.PathUnescape(parts[i])
		if err != nil {
			value = parts[i]
		}
		if seg.param != "" {
			if value == "" {
				return nil, false
			}
			if params == nil {
				params = map[string]string{}
			}
			params[seg.param] = value
		} else if seg.literal != value {
			return nil, false
		}
	}
	return params, true
}

type compiledResponse struct {
	api.MockResponse
	body    *rules.Template
	json    *rules.JSONTemplate
	headers map[string]*rules.Template
}

type compiledRule struct {
	api.MockRule
	pattern   *Pattern
	conds     *rules.CompiledConditions
	responses []compiledResponse
}

// ValidateRule checks a rule and returns its compiled form.
func ValidateRule(r api.MockRule) error {
	_, err := compileRule(r)
	return err
}

var allowedMethods = map[string]bool{"*": true, "GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true, "OPTIONS": true}

func compileRule(r api.MockRule) (*compiledRule, error) {
	c := &compiledRule{MockRule: r}
	c.Method = strings.ToUpper(strings.TrimSpace(r.Method))
	if c.Method == "" {
		c.Method = "*"
	}
	if !allowedMethods[c.Method] {
		return nil, fmt.Errorf("method %q is not supported", r.Method)
	}
	var err error
	if c.pattern, err = ParsePattern(r.Path); err != nil {
		return nil, fmt.Errorf("path: %w", err)
	}
	if c.conds, err = rules.CompileConditions(r.Conditions); err != nil {
		return nil, fmt.Errorf("conditions: %w", err)
	}
	if len(r.Responses) == 0 {
		return nil, errors.New("at least one response is required")
	}
	for i, resp := range r.Responses {
		cr := compiledResponse{MockResponse: resp}
		if resp.Status < 100 || resp.Status > 599 {
			return nil, fmt.Errorf("responses[%d]: status %d is not a valid HTTP status", i, resp.Status)
		}
		if resp.Body != "" && resp.JSON != nil {
			return nil, fmt.Errorf("responses[%d]: body and json are mutually exclusive", i)
		}
		switch resp.Fault {
		case "", "none", "close_connection", "timeout":
		default:
			return nil, fmt.Errorf("responses[%d]: unknown fault %q", i, resp.Fault)
		}
		for name, value := range resp.Headers {
			if !rules.ValidHeaderName(name) || !rules.ValidHeaderValue(value) {
				return nil, fmt.Errorf("responses[%d]: header %q is not valid", i, name)
			}
		}
		if resp.Template {
			if resp.Body != "" {
				if cr.body, err = rules.CompileTemplate(resp.Body); err != nil {
					return nil, fmt.Errorf("responses[%d].body: %w", i, err)
				}
			}
			if resp.JSON != nil {
				if cr.json, err = rules.CompileJSONTemplate(resp.JSON); err != nil {
					return nil, fmt.Errorf("responses[%d].json: %w", i, err)
				}
			}
			cr.headers = map[string]*rules.Template{}
			for name, value := range resp.Headers {
				if strings.Contains(value, "{{") {
					if cr.headers[name], err = rules.CompileTemplate(value); err != nil {
						return nil, fmt.Errorf("responses[%d].headers.%s: %w", i, name, err)
					}
				}
			}
		}
		c.responses = append(c.responses, cr)
	}
	switch r.SequenceMode {
	case "", "cycle", "hold_last", "random":
	default:
		return nil, fmt.Errorf("sequence_mode %q is not supported", r.SequenceMode)
	}
	return c, nil
}

// sortRules orders rules for deterministic resolution of overlaps. The first rule in this
// order that matches a request serves it:
//
//  1. higher priority
//  2. more literal path segments (more specific path)
//  3. no trailing wildcard before wildcard
//  4. fewer path parameters
//  5. a specific method before "*"
//  6. more conditions
//  7. older rule (identifiers are time ordered)
func sortRules(list []*compiledRule) {
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		switch {
		case a.Priority != b.Priority:
			return a.Priority > b.Priority
		case a.pattern.literals != b.pattern.literals:
			return a.pattern.literals > b.pattern.literals
		case a.pattern.wildcard != b.pattern.wildcard:
			return !a.pattern.wildcard
		case a.pattern.params != b.pattern.params:
			return a.pattern.params < b.pattern.params
		case (a.Method == "*") != (b.Method == "*"):
			return a.Method != "*"
		case a.Conditions.Count() != b.Conditions.Count():
			return a.Conditions.Count() > b.Conditions.Count()
		}
		return a.ID < b.ID
	})
}

// resolve returns the rule that serves the request, or nil.
func resolve(ctx context.Context, list []*compiledRule, in *rules.Input) (*compiledRule, map[string]string) {
	method := strings.ToUpper(in.Method)
	for _, r := range list {
		if r.Method != "*" && r.Method != method && !(method == http.MethodHead && r.Method == http.MethodGet) {
			continue
		}
		params, ok := r.pattern.Match(in.Path)
		if !ok {
			continue
		}
		in.Params = params
		if r.conds.Match(ctx, in, nil) {
			return r, params
		}
	}
	in.Params = nil
	return nil, nil
}

// Ordered returns rules in resolution order (the order in which they are tried). Rules
// that do not compile are placed last.
func Ordered(list []api.MockRule) []api.MockRule {
	compiled := make([]*compiledRule, 0, len(list))
	var broken []api.MockRule
	for _, r := range list {
		c, err := compileRule(r)
		if err != nil {
			broken = append(broken, r)
			continue
		}
		c.MockRule = r
		compiled = append(compiled, c)
	}
	sortRules(compiled)
	out := make([]api.MockRule, 0, len(list))
	for _, c := range compiled {
		out = append(out, c.MockRule)
	}
	return append(out, broken...)
}
