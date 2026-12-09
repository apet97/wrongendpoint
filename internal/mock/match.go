package mock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type segment struct {
	literal string
	param   string
}

type Pattern struct {
	segs     []segment
	wildcard bool
	literals int
	params   int
}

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
	pattern        *Pattern
	conds          *rules.CompiledConditions
	responses      []compiledResponse
	conditionCount int
}

const maxMockResponseBytes = 256 << 10

var scenarioIdent = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func ValidateRule(r api.MockRule) error {
	return ValidateRuleProfile(r, "dynamic")
}

// Persist canonical names for new definitions. Existing duplicates are
// resolved by the lexicographically first spelling across replicas.
func NormalizeResponseHeaders(r *api.MockRule) error {
	for i := range r.Responses {
		headers := r.Responses[i].Headers
		canonical := canonicalResponseHeaders(headers)
		if len(canonical) != len(headers) {
			return fmt.Errorf("responses[%d]: response header names must be unique ignoring case", i)
		}
		r.Responses[i].Headers = canonical
	}
	return nil
}

func canonicalResponseHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(headers))
	for _, name := range slices.Sorted(maps.Keys(headers)) {
		key := http.CanonicalHeaderKey(name)
		if _, found := out[key]; !found {
			out[key] = headers[name]
		}
	}
	return out
}

func ValidateRuleProfile(r api.MockRule, profile string) error {
	_, err := compileRuleProfile(r, profile)
	return err
}

var allowedMethods = map[string]bool{"*": true, "GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true, "OPTIONS": true}

func compileRule(r api.MockRule) (*compiledRule, error) {
	return compileRuleProfile(r, "dynamic")
}

func compileRuleProfile(r api.MockRule, mode string) (*compiledRule, error) {
	profile := rules.DynamicMockCEL
	if mode == "strict" {
		profile = rules.StrictCEL
	}
	if t := r.Transition; t != nil && (!scenarioIdent.MatchString(t.Scenario) || !scenarioIdent.MatchString(t.From) || !scenarioIdent.MatchString(t.To)) {
		return nil, errors.New("scenario and state names need 1–64 letters, digits, underscores or hyphens")
	}
	c := &compiledRule{MockRule: r, conditionCount: r.Conditions.Count()}
	c.Method = mockMethod(r.Method)
	if !allowedMethods[c.Method] {
		return nil, fmt.Errorf("method %q is not supported", r.Method)
	}
	var err error
	if c.pattern, err = ParsePattern(r.Path); err != nil {
		return nil, fmt.Errorf("path: %w", err)
	}
	if c.conds, err = rules.CompileConditionsProfile(r.Conditions, profile); err != nil {
		return nil, fmt.Errorf("conditions: %w", err)
	}
	if len(r.Responses) == 0 || len(r.Responses) > 20 {
		return nil, errors.New("a rule requires 1–20 responses")
	}
	for i, resp := range r.Responses {
		cr := compiledResponse{MockResponse: resp}
		encoded, err := json.Marshal(resp.JSON)
		if err != nil || len(encoded) > maxMockResponseBytes || len(resp.Body) > maxMockResponseBytes ||
			resp.DelayMs < 0 || resp.DelayMs > 30000 || len(resp.Headers) > 32 {
			return nil, fmt.Errorf("responses[%d]: exceeds response limits", i)
		}
		if resp.Status < 200 || resp.Status > 599 {
			return nil, fmt.Errorf("responses[%d]: status %d must be a final HTTP status (200–599)", i, resp.Status)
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
			if len(name) > 128 || len(value) > 4096 || !rules.ValidHeaderName(name) || !rules.ValidHeaderValue(value) {
				return nil, fmt.Errorf("responses[%d]: header %q is not valid", i, name)
			}
		}
		cr.Headers = canonicalResponseHeaders(resp.Headers)
		if resp.Template {
			if resp.Body != "" {
				if cr.body, err = rules.CompileTemplateProfile(resp.Body, profile); err != nil {
					return nil, fmt.Errorf("responses[%d].body: %w", i, err)
				}
			}
			if resp.JSON != nil {
				if cr.json, err = rules.CompileJSONTemplateProfile(resp.JSON, profile); err != nil {
					return nil, fmt.Errorf("responses[%d].json: %w", i, err)
				}
			}
			cr.headers = map[string]*rules.Template{}
			for name, value := range cr.Headers {
				if strings.Contains(value, "{{") {
					if cr.headers[name], err = rules.CompileTemplateProfile(value, profile); err != nil {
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

type ruleOrder struct {
	id                         string
	priority, literals, params int
	wildcard, anyMethod        bool
	conditions                 int
}

func orderRule(id string, priority int, method string, pattern *Pattern, conditions int) ruleOrder {
	return ruleOrder{id, priority, pattern.literals, pattern.params, pattern.wildcard, method == "*", conditions}
}

func (a ruleOrder) precedes(b ruleOrder) bool {
	switch {
	case a.priority != b.priority:
		return a.priority > b.priority
	case a.literals != b.literals:
		return a.literals > b.literals
	case a.wildcard != b.wildcard:
		return !a.wildcard
	case a.params != b.params:
		return a.params < b.params
	case a.anyMethod != b.anyMethod:
		return !a.anyMethod
	case a.conditions != b.conditions:
		return a.conditions > b.conditions
	}
	return a.id < b.id
}

func sortRules(list []*compiledRule) {
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		return orderRule(a.ID, a.Priority, a.Method, a.pattern, a.conditionCount).
			precedes(orderRule(b.ID, b.Priority, b.Method, b.pattern, b.conditionCount))
	})
}

func mockMethod(method string) string {
	return orDefault(strings.ToUpper(strings.TrimSpace(method)), "*")
}

func matchesMethod(rule, method string) bool {
	return rule == "*" || rule == method || (method == http.MethodHead && rule == http.MethodGet)
}

func resolve(ctx context.Context, list []*compiledRule, in *rules.Input) (*compiledRule, map[string]string) {
	return resolveWhen(ctx, list, in, nil)
}

func resolveWhen(ctx context.Context, list []*compiledRule, in *rules.Input, eligible func(*compiledRule) bool) (*compiledRule, map[string]string) {
	method := strings.ToUpper(in.Method)
	for _, r := range list {
		if !matchesMethod(r.Method, method) {
			continue
		}
		params, ok := r.pattern.Match(in.Path)
		if !ok {
			continue
		}
		in.Params = params
		if (eligible == nil || eligible(r)) && r.conds.Match(ctx, in, nil) {
			return r, params
		}
	}
	in.Params = nil
	return nil, nil
}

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
