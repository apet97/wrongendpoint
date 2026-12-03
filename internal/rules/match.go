package rules

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// FieldMatch is one condition on a named value: a header, a query parameter or a JSON path.
type FieldMatch struct {
	Name  string `json:"name" minLength:"1" maxLength:"256" doc:"Header name, query parameter name, or JSON path such as data.object.status."`
	Op    string `json:"op" enum:"equals,not_equals,contains,not_contains,prefix,suffix,regex,exists,not_exists,gt,gte,lt,lte,in" doc:"Comparison operator."`
	Value string `json:"value,omitempty" maxLength:"2048" doc:"Comparison value. For in, a comma-separated list. Unused for exists and not_exists."`
}

// StringMatch is a condition on a single string such as the request path.
type StringMatch struct {
	Op    string `json:"op" enum:"equals,prefix,suffix,contains,glob,regex" doc:"Comparison operator."`
	Value string `json:"value" maxLength:"2048"`
}

// Filter decides whether a route applies to an event. All present conditions must hold.
type Filter struct {
	Methods      []string     `json:"methods,omitempty" maxItems:"10" doc:"Accepted HTTP methods. Empty accepts any method."`
	Path         *StringMatch `json:"path,omitempty" doc:"Condition on the request path below the endpoint URL."`
	Headers      []FieldMatch `json:"headers,omitempty" maxItems:"20"`
	Query        []FieldMatch `json:"query,omitempty" maxItems:"20"`
	Body         []FieldMatch `json:"body,omitempty" maxItems:"20" doc:"Conditions on JSON (or form) body fields, addressed by JSON path."`
	Expression   string       `json:"expression,omitempty" maxLength:"4096" doc:"CEL expression that must evaluate to true. Variables: method, path, query, headers, body, raw, content_type, event."`
	Verification string       `json:"verification,omitempty" enum:"any,valid" doc:"Set to valid to route only events whose signature was verified."`
}

// Conditions are the request conditions of a mock rule.
type Conditions struct {
	Headers    []FieldMatch `json:"headers,omitempty" maxItems:"20"`
	Query      []FieldMatch `json:"query,omitempty" maxItems:"20"`
	Body       []FieldMatch `json:"body,omitempty" maxItems:"20"`
	Expression string       `json:"expression,omitempty" maxLength:"4096" doc:"CEL expression that must evaluate to true. Variables: method, path, params, query, headers, body, raw, content_type."`
}

// Count returns the number of individual conditions; used for specificity ordering.
func (c Conditions) Count() int {
	n := len(c.Headers) + len(c.Query) + len(c.Body)
	if strings.TrimSpace(c.Expression) != "" {
		n++
	}
	return n
}

// MatchStep records the outcome of one condition for previews and debugging.
type MatchStep struct {
	Condition string `json:"condition" doc:"Readable description of the condition."`
	Matched   bool   `json:"matched"`
	Detail    string `json:"detail,omitempty" doc:"Actual value or error."`
}

const maxRegexLength = 512

var regexCache sync.Map

func compileRegex(pattern string) (*regexp.Regexp, error) {
	if len(pattern) > maxRegexLength {
		return nil, fmt.Errorf("regular expression is longer than %d characters", maxRegexLength)
	}
	if v, ok := regexCache.Load(pattern); ok {
		return v.(*regexp.Regexp), nil
	}
	re, err := regexp.Compile(pattern) // RE2: linear-time matching, no catastrophic backtracking
	if err != nil {
		return nil, fmt.Errorf("invalid regular expression: %w", err)
	}
	regexCache.Store(pattern, re)
	return re, nil
}

type fieldKind int

const (
	kindHeader fieldKind = iota
	kindQuery
	kindBody
)

type compiledField struct {
	FieldMatch
	kind fieldKind
	path []PathSegment
	re   *regexp.Regexp
	num  float64
	list []string
}

func compileField(kind fieldKind, f FieldMatch) (*compiledField, error) {
	c := &compiledField{FieldMatch: f, kind: kind}
	if strings.TrimSpace(f.Name) == "" {
		return nil, errors.New("condition name is required")
	}
	if kind == kindBody {
		p, err := ParsePath(f.Name)
		if err != nil {
			return nil, fmt.Errorf("JSON path %q: %w", f.Name, err)
		}
		c.path = p
	}
	switch f.Op {
	case "equals", "not_equals", "contains", "not_contains", "prefix", "suffix", "exists", "not_exists":
	case "regex":
		re, err := compileRegex(f.Value)
		if err != nil {
			return nil, err
		}
		c.re = re
	case "gt", "gte", "lt", "lte":
		n, err := strconv.ParseFloat(strings.TrimSpace(f.Value), 64)
		if err != nil {
			return nil, fmt.Errorf("operator %s needs a numeric value, got %q", f.Op, f.Value)
		}
		c.num = n
	case "in":
		for _, p := range strings.Split(f.Value, ",") {
			c.list = append(c.list, strings.TrimSpace(p))
		}
	default:
		return nil, fmt.Errorf("unknown operator %q", f.Op)
	}
	return c, nil
}

func (c *compiledField) label() string {
	prefix := map[fieldKind]string{kindHeader: "header ", kindQuery: "query ", kindBody: "body "}[c.kind]
	if c.Op == "exists" || c.Op == "not_exists" {
		return prefix + c.Name + " " + c.Op
	}
	return fmt.Sprintf("%s%s %s %q", prefix, c.Name, c.Op, c.Value)
}

func (c *compiledField) eval(in *Input) MatchStep {
	var actual any
	var present bool
	switch c.kind {
	case kindHeader:
		actual, present = in.Header(c.Name)
	case kindQuery:
		actual, present = lookupString(in.queryMap(), c.Name)
	case kindBody:
		if doc, ok := in.JSON(); ok {
			actual, present = Lookup(doc, c.path)
		}
	}
	return c.evalValue(actual, present)
}

// Compare applies a condition operator to a value. It is the comparison used by filters
// and is shared with test assertions so that both behave identically.
func Compare(op, expected string, actual any, present bool) (matched bool, err error) {
	c, err := compileField(kindHeader, FieldMatch{Name: "value", Op: op, Value: expected})
	if err != nil {
		return false, err
	}
	return c.evalValue(actual, present).Matched, nil
}

func (c *compiledField) evalValue(actual any, present bool) MatchStep {
	step := MatchStep{Condition: c.label()}
	if !present {
		step.Matched = c.Op == "not_exists" || c.Op == "not_equals" || c.Op == "not_contains"
		step.Detail = "absent"
		return step
	}
	text := Stringify(actual)
	step.Detail = truncate(text, 200)
	switch c.Op {
	case "exists":
		step.Matched = true
	case "not_exists":
		step.Matched = false
	case "equals":
		step.Matched = text == c.Value
	case "not_equals":
		step.Matched = text != c.Value
	case "contains":
		step.Matched = strings.Contains(text, c.Value)
	case "not_contains":
		step.Matched = !strings.Contains(text, c.Value)
	case "prefix":
		step.Matched = strings.HasPrefix(text, c.Value)
	case "suffix":
		step.Matched = strings.HasSuffix(text, c.Value)
	case "regex":
		step.Matched = c.re.MatchString(text)
	case "in":
		for _, v := range c.list {
			if v == text {
				step.Matched = true
			}
		}
	case "gt", "gte", "lt", "lte":
		n, ok := toFloat(actual)
		if !ok {
			step.Detail = truncate(text, 200) + " (not a number)"
			return step
		}
		switch c.Op {
		case "gt":
			step.Matched = n > c.num
		case "gte":
			step.Matched = n >= c.num
		case "lt":
			step.Matched = n < c.num
		case "lte":
			step.Matched = n <= c.num
		}
	}
	return step
}

func lookupString(m map[string]string, k string) (any, bool) {
	v, ok := m[k]
	return v, ok
}

func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case int64:
		return float64(t), true
	case uint64:
		return float64(t), true
	case float64:
		return t, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	}
	return 0, false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

type compiledString struct {
	StringMatch
	re *regexp.Regexp
}

func compileString(m StringMatch) (*compiledString, error) {
	c := &compiledString{StringMatch: m}
	switch m.Op {
	case "equals", "prefix", "suffix", "contains":
	case "glob":
		if _, err := path.Match(m.Value, ""); err != nil {
			return nil, fmt.Errorf("invalid glob pattern: %w", err)
		}
	case "regex":
		re, err := compileRegex(m.Value)
		if err != nil {
			return nil, err
		}
		c.re = re
	default:
		return nil, fmt.Errorf("unknown operator %q", m.Op)
	}
	return c, nil
}

func (c *compiledString) match(s string) bool {
	switch c.Op {
	case "equals":
		return s == c.Value
	case "prefix":
		return strings.HasPrefix(s, c.Value)
	case "suffix":
		return strings.HasSuffix(s, c.Value)
	case "contains":
		return strings.Contains(s, c.Value)
	case "glob":
		ok, _ := path.Match(c.Value, s)
		return ok
	case "regex":
		return c.re.MatchString(s)
	}
	return false
}

// CompiledConditions is the executable form of Conditions.
type CompiledConditions struct {
	fields []*compiledField
	expr   *Expression
}

// CompileConditions validates and compiles conditions.
func CompileConditions(c Conditions) (*CompiledConditions, error) {
	out := &CompiledConditions{}
	for kind, list := range map[fieldKind][]FieldMatch{kindHeader: c.Headers, kindQuery: c.Query, kindBody: c.Body} {
		for _, f := range list {
			cf, err := compileField(kind, f)
			if err != nil {
				return nil, err
			}
			out.fields = append(out.fields, cf)
		}
	}
	// Stable evaluation order: headers, query, body.
	sortFields(out.fields)
	if strings.TrimSpace(c.Expression) != "" {
		e, err := CompileExpression(c.Expression, true)
		if err != nil {
			return nil, err
		}
		out.expr = e
	}
	return out, nil
}

func sortFields(f []*compiledField) {
	for i := 1; i < len(f); i++ {
		for j := i; j > 0 && f[j].kind < f[j-1].kind; j-- {
			f[j], f[j-1] = f[j-1], f[j]
		}
	}
}

// NeedsBody reports whether evaluation reads the request body.
func (c *CompiledConditions) NeedsBody() bool {
	if c.expr != nil {
		return true
	}
	for _, f := range c.fields {
		if f.kind == kindBody {
			return true
		}
	}
	return false
}

// Match evaluates the conditions. When trace is non-nil every step is appended to it and
// evaluation does not stop at the first failure.
func (c *CompiledConditions) Match(ctx context.Context, in *Input, trace *[]MatchStep) bool {
	ok := true
	for _, f := range c.fields {
		step := f.eval(in)
		if trace != nil {
			*trace = append(*trace, step)
		}
		if !step.Matched {
			ok = false
			if trace == nil {
				return false
			}
		}
	}
	if c.expr != nil {
		matched, err := c.expr.EvalBool(ctx, in.Vars())
		step := MatchStep{Condition: "expression " + truncate(c.expr.src, 120), Matched: matched && err == nil}
		if err != nil {
			step.Detail = err.Error()
		}
		if trace != nil {
			*trace = append(*trace, step)
		}
		if !step.Matched {
			ok = false
		}
	}
	return ok
}

// CompiledFilter is the executable form of Filter.
type CompiledFilter struct {
	methods      map[string]bool
	path         *compiledString
	conds        *CompiledConditions
	verification string
}

// CompileFilter validates and compiles a route filter.
func CompileFilter(f Filter) (*CompiledFilter, error) {
	out := &CompiledFilter{verification: f.Verification}
	if len(f.Methods) > 0 {
		out.methods = map[string]bool{}
		for _, m := range f.Methods {
			m = strings.ToUpper(strings.TrimSpace(m))
			if m == "" {
				return nil, errors.New("methods must not contain an empty value")
			}
			out.methods[m] = true
		}
	}
	if f.Path != nil {
		p, err := compileString(*f.Path)
		if err != nil {
			return nil, fmt.Errorf("path: %w", err)
		}
		out.path = p
	}
	switch f.Verification {
	case "", "any", "valid":
	default:
		return nil, fmt.Errorf("verification %q must be any or valid", f.Verification)
	}
	conds, err := CompileConditions(Conditions{Headers: f.Headers, Query: f.Query, Body: f.Body, Expression: f.Expression})
	if err != nil {
		return nil, err
	}
	out.conds = conds
	return out, nil
}

// Match evaluates the filter against an event. See CompiledConditions.Match for trace.
func (c *CompiledFilter) Match(ctx context.Context, in *Input, trace *[]MatchStep) bool {
	ok := true
	record := func(s MatchStep) bool {
		if trace != nil {
			*trace = append(*trace, s)
		}
		if !s.Matched {
			ok = false
		}
		return s.Matched || trace != nil
	}
	if c.methods != nil {
		if !record(MatchStep{Condition: "method in " + strings.Join(keys(c.methods), ", "), Matched: c.methods[strings.ToUpper(in.Method)], Detail: in.Method}) {
			return false
		}
	}
	if c.path != nil {
		if !record(MatchStep{Condition: fmt.Sprintf("path %s %q", c.path.Op, c.path.Value), Matched: c.path.match(in.Path), Detail: in.Path}) {
			return false
		}
	}
	if c.verification == "valid" {
		if !record(MatchStep{Condition: "signature is valid", Matched: in.Verification == "valid", Detail: in.Verification}) {
			return false
		}
	}
	if !c.conds.Match(ctx, in, trace) {
		ok = false
	}
	return ok
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
