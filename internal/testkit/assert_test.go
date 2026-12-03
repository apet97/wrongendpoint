package testkit

import (
	"testing"

	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

func TestEvaluate(t *testing.T) {
	obs := Observation{Status: 201, DurationMs: 120, Body: []byte(`{"id":"ch_1","amount":4250,"tags":["a","b"],"nested":{"ok":true}}`),
		Headers: []api.Header{{Name: "content-type", Value: "application/json; charset=utf-8"}}, HasEvent: true, Verification: "valid", SchemaStatus: "valid", Deliveries: 2}
	pass := []api.Assertion{
		{Type: "status", Value: "201"}, {Type: "status", Value: "2xx"}, {Type: "status", Op: "in", Value: "200, 201"}, {Type: "status", Op: "lt", Value: "300"},
		{Type: "header", Name: "Content-Type", Op: "contains", Value: "json"}, {Type: "header", Name: "X-Missing", Op: "not_exists"},
		{Type: "body_json", Name: "amount", Op: "gte", Value: "4000"}, {Type: "body_json", Name: "$.tags[1]", Value: "b"}, {Type: "body_json", Name: "nested.ok", Value: "true"},
		{Type: "body_contains", Value: "ch_1"}, {Type: "response_time", Value: "500"}, {Type: "verification"}, {Type: "schema_valid"},
		{Type: "deliveries"}, {Type: "deliveries", Op: "equals", Value: "2"},
		{Type: "body_schema", Schema: map[string]any{"type": "object", "required": []any{"id", "amount"}, "properties": map[string]any{"amount": map[string]any{"type": "integer", "minimum": 1}}}},
	}
	if err := ValidateAssertions(pass); err != nil {
		t.Fatal(err)
	}
	for i, r := range Evaluate(pass, obs) {
		if !r.Passed {
			t.Errorf("assertion %d (%+v) should pass: %s", i, pass[i], r.Message)
		}
	}
	fail := []api.Assertion{
		{Type: "status", Value: "200"}, {Type: "status", Value: "5xx"}, {Type: "header", Name: "X-Missing", Op: "exists"},
		{Type: "body_json", Name: "amount", Op: "lt", Value: "10"}, {Type: "body_json", Name: "missing", Value: "x"}, {Type: "body_contains", Value: "nope"},
		{Type: "response_time", Value: "50"}, {Type: "verification", Value: "invalid"}, {Type: "deliveries", Op: "equals", Value: "0"},
		{Type: "body_schema", Schema: map[string]any{"type": "object", "required": []any{"absent"}}},
	}
	for i, r := range Evaluate(fail, obs) {
		if r.Passed || r.Message == "" {
			t.Errorf("assertion %d (%+v) should fail with a message", i, fail[i])
		}
	}
	if Passed(Evaluate(fail, obs)) || !Passed(Evaluate(pass, obs)) {
		t.Fatal("Passed aggregates incorrectly")
	}
	// Event-only assertions need an endpoint target.
	noEvent := Evaluate([]api.Assertion{{Type: "verification"}, {Type: "deliveries"}}, Observation{Status: 200})
	if noEvent[0].Passed || noEvent[1].Passed {
		t.Fatal("event assertions must fail without an event")
	}
	for _, bad := range [][]api.Assertion{
		{{Type: "status"}}, {{Type: "header"}}, {{Type: "body_json"}}, {{Type: "nope"}}, {{Type: "response_time", Value: "fast"}},
		{{Type: "status", Op: "matches", Value: "1"}}, {{Type: "body_schema", Schema: map[string]any{"type": 5}}},
		{{Type: "body_schema", Schema: map[string]any{"$ref": "file:///etc/passwd"}}},
	} {
		if err := ValidateAssertions(bad); err == nil {
			t.Errorf("assertion must be rejected: %+v", bad)
		}
	}
}

func TestTemplatesAreWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, tpl := range Templates {
		if seen[tpl.ID] || tpl.ID == "" || tpl.Body == "" || tpl.Method == "" {
			t.Errorf("template %q is incomplete or duplicated", tpl.ID)
		}
		seen[tpl.ID] = true
		for _, h := range tpl.Headers {
			switch h.Name {
			case "X-Hub-Signature-256", "Stripe-Signature", "X-Shopify-Hmac-Sha256", "webhook-signature":
				t.Errorf("template %s must not carry a fixed signature header", tpl.ID)
			}
		}
	}
	if _, ok := TemplateByID("github.push"); !ok {
		t.Fatal("github.push missing")
	}
}
