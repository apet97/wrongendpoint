// Package testkit contains the developer testing tools: provider sample events and the
// assertion engine shared by the server-side test runner and the CLI.
package testkit

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/wrongendpoint/wrongendpoint/internal/rules"
	"github.com/wrongendpoint/wrongendpoint/internal/schema"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// Observation is everything assertions can inspect after a test request.
type Observation struct {
	Status     int
	Headers    []api.Header
	Body       []byte
	DurationMs int
	// SkipEventAssertions marks assertions about the ingest pipeline (verification,
	// schema_valid, deliveries) as skipped. Set it when the request went to a service that
	// is not a WrongEndpoint endpoint, for example a local application under test.
	SkipEventAssertions bool
	// The fields below are known only when the target is a WrongEndpoint endpoint.
	HasEvent     bool
	Verification string
	SchemaStatus string
	Deliveries   int
}

// ValidateAssertions checks assertions for structural problems before they are saved.
func ValidateAssertions(list []api.Assertion) error {
	for i, a := range list {
		fail := func(msg string) error { return fmt.Errorf("assertions[%d]: %s", i, msg) }
		op := a.Op
		if op == "" {
			op = "equals"
		}
		if _, err := rules.Compare(op, defaultValue(a), "", true); err != nil && a.Type != "body_schema" && a.Type != "schema_valid" {
			return fail(err.Error())
		}
		switch a.Type {
		case "status":
			if a.Value == "" {
				return fail("status needs a value such as 200 or 2xx")
			}
		case "header":
			if !rules.ValidHeaderName(a.Name) {
				return fail("header needs a valid header name")
			}
		case "body_json":
			if _, err := rules.ParsePath(a.Name); err != nil || a.Name == "" {
				return fail("body_json needs a JSON path in name")
			}
		case "body_contains":
			if a.Value == "" {
				return fail("body_contains needs a value")
			}
		case "body_schema":
			if _, err := schema.Compile(a.Schema); err != nil {
				return fail(err.Error())
			}
		case "response_time":
			if _, err := strconv.Atoi(a.Value); err != nil {
				return fail("response_time needs a value in milliseconds")
			}
		case "verification", "schema_valid", "deliveries":
		default:
			return fail("unknown assertion type " + strconv.Quote(a.Type))
		}
	}
	return nil
}

func defaultValue(a api.Assertion) string {
	switch a.Op {
	case "gt", "gte", "lt", "lte":
		if _, err := strconv.ParseFloat(a.Value, 64); err != nil {
			return a.Value
		}
	}
	if a.Value == "" && (a.Type == "response_time" || a.Type == "deliveries") {
		return "0"
	}
	return a.Value
}

// Evaluate checks every assertion against the observation.
func Evaluate(list []api.Assertion, o Observation) []api.AssertionResult {
	out := make([]api.AssertionResult, 0, len(list))
	for _, a := range list {
		out = append(out, evaluate(a, o))
	}
	return out
}

// Passed reports whether all results passed.
func Passed(results []api.AssertionResult) bool {
	for _, r := range results {
		if !r.Passed {
			return false
		}
	}
	return true
}

func evaluate(a api.Assertion, o Observation) api.AssertionResult {
	res := api.AssertionResult{Assertion: a}
	op := a.Op
	if op == "" {
		op = "equals"
	}
	compare := func(actual any, present bool, expected string) {
		ok, err := rules.Compare(op, expected, actual, present)
		res.Passed = ok && err == nil
		if present {
			res.Actual = clip(rules.Stringify(actual))
		} else {
			res.Actual = "(absent)"
		}
		switch {
		case err != nil:
			res.Message = err.Error()
		case !ok:
			res.Message = fmt.Sprintf("expected %s %s %s, got %s", describe(a), op, strconv.Quote(expected), strconv.Quote(res.Actual))
		}
	}
	needsEvent := func() bool {
		if o.SkipEventAssertions {
			res.Passed, res.Skipped = true, true
			res.Message = "skipped: this assertion applies to WrongEndpoint endpoint targets only"
			return false
		}
		if !o.HasEvent {
			res.Message = "this assertion requires a WrongEndpoint endpoint as the test target"
			return false
		}
		return true
	}
	switch a.Type {
	case "status":
		res.Actual = strconv.Itoa(o.Status)
		v := strings.ToLower(strings.TrimSpace(a.Value))
		if len(v) == 3 && strings.HasSuffix(v, "xx") && op == "equals" {
			res.Passed = o.Status/100 == int(v[0]-'0')
			if !res.Passed {
				res.Message = fmt.Sprintf("expected status %s, got %d", v, o.Status)
			}
			break
		}
		compare(int64(o.Status), true, a.Value)
	case "header":
		var value string
		present := false
		for _, h := range o.Headers {
			if http.CanonicalHeaderKey(h.Name) == http.CanonicalHeaderKey(a.Name) {
				value, present = h.Value, true
				break
			}
		}
		compare(value, present, a.Value)
	case "body_json":
		doc, ok := rules.DecodeJSON(o.Body)
		if !ok {
			res.Actual, res.Message = "(not JSON)", "the response body is not valid JSON"
			break
		}
		segs, err := rules.ParsePath(a.Name)
		if err != nil {
			res.Message = "invalid JSON path: " + err.Error()
			break
		}
		v, present := rules.Lookup(doc, segs)
		compare(v, present, a.Value)
	case "body_contains":
		if op == "equals" {
			op = "contains"
		}
		compare(string(o.Body), true, a.Value)
		res.Actual = clip(string(o.Body))
	case "body_schema":
		sc, err := schema.Compile(a.Schema)
		if err != nil {
			res.Message = err.Error()
			break
		}
		violations := sc.ValidateBytes(o.Body)
		res.Passed = len(violations) == 0
		if !res.Passed {
			res.Message = strings.Join(violations, "; ")
		}
	case "response_time":
		if a.Op == "" {
			op = "lte"
		}
		compare(int64(o.DurationMs), true, a.Value)
	case "verification":
		if !needsEvent() {
			break
		}
		want := a.Value
		if want == "" {
			want = "valid"
		}
		compare(o.Verification, true, want)
	case "schema_valid":
		if !needsEvent() {
			break
		}
		res.Actual, res.Passed = o.SchemaStatus, o.SchemaStatus == "valid"
		if !res.Passed {
			res.Message = "the request body did not pass the endpoint schema (status " + o.SchemaStatus + ")"
		}
	case "deliveries":
		if !needsEvent() {
			break
		}
		want := a.Value
		if a.Op == "" {
			op = "gte"
			if want == "" {
				want = "1"
			}
		}
		compare(int64(o.Deliveries), true, want)
	default:
		res.Message = "unknown assertion type " + a.Type
	}
	return res
}

func describe(a api.Assertion) string {
	if a.Name != "" {
		return a.Type + " " + a.Name
	}
	return a.Type
}

func clip(s string) string {
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}
