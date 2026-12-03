package rules

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func input(body string) *Input {
	return &Input{Method: "POST", Path: "/orders/42", RawQuery: "source=web&debug=1", ContentType: "application/json",
		Headers: [][2]string{{"X-GitHub-Event", "push"}, {"Content-Type", "application/json"}, {"X-Count", "7"}},
		Body:    []byte(body), EventID: "evt", Verification: "valid", ReceivedAt: time.Unix(1700000000, 0)}
}

const order = `{"type":"order.created","amount":4250,"currency":"EUR","customer":{"email":"a@example.com","tags":["vip","eu"]},"items":[{"sku":"A","qty":2},{"sku":"B","qty":1}],"big":9007199254740993}`

func TestParsePathAndLookup(t *testing.T) {
	doc, ok := DecodeJSON([]byte(order))
	if !ok {
		t.Fatal("decode")
	}
	cases := map[string]any{
		"type": "order.created", "$.amount": int64(4250), "customer.tags[1]": "eu", "$['customer']['email']": "a@example.com",
		"items[0].sku": "A", "$.items[1]['qty']": int64(1), "big": int64(9007199254740993),
	}
	for path, want := range cases {
		segs, err := ParsePath(path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		got, ok := Lookup(doc, segs)
		if !ok || got != want {
			t.Errorf("%s: got %v (%v), want %v", path, got, ok, want)
		}
	}
	for _, path := range []string{"missing", "items[9].sku", "type.x", "customer.tags.name"} {
		segs, _ := ParsePath(path)
		if _, ok := Lookup(doc, segs); ok {
			t.Errorf("%s: expected absent", path)
		}
	}
	for _, bad := range []string{"a..b", "a[", "a[x]", "a['x", "a."} {
		if _, err := ParsePath(bad); err == nil {
			t.Errorf("%q: expected a parse error", bad)
		}
	}
}

func TestDecodeJSONBounds(t *testing.T) {
	deep := strings.Repeat("[", 200) + strings.Repeat("]", 200)
	if _, ok := DecodeJSON([]byte(deep)); ok {
		t.Fatal("deeply nested document must be rejected")
	}
	if _, ok := DecodeJSON([]byte(`{"a":1} {"b":2}`)); ok {
		t.Fatal("trailing data must be rejected")
	}
	if v, ok := DecodeJSON([]byte(`"a[[[[[[b"`)); !ok || v != "a[[[[[[b" {
		t.Fatal("brackets inside strings must not count as nesting")
	}
}

func TestFilter(t *testing.T) {
	ctx := context.Background()
	match := func(f Filter) bool {
		t.Helper()
		c, err := CompileFilter(f)
		if err != nil {
			t.Fatalf("compile %+v: %v", f, err)
		}
		return c.Match(ctx, input(order), nil)
	}
	yes := []Filter{
		{},
		{Methods: []string{"post", "PUT"}},
		{Path: &StringMatch{Op: "prefix", Value: "/orders/"}},
		{Path: &StringMatch{Op: "glob", Value: "/orders/*"}},
		{Path: &StringMatch{Op: "regex", Value: `^/orders/\d+$`}},
		{Headers: []FieldMatch{{Name: "x-github-event", Op: "equals", Value: "push"}}},
		{Headers: []FieldMatch{{Name: "X-Missing", Op: "not_exists"}, {Name: "X-Count", Op: "gte", Value: "7"}}},
		{Query: []FieldMatch{{Name: "source", Op: "in", Value: "api, web"}}},
		{Body: []FieldMatch{{Name: "amount", Op: "gt", Value: "1000"}, {Name: "customer.tags[0]", Op: "equals", Value: "vip"}}},
		{Body: []FieldMatch{{Name: "type", Op: "regex", Value: `^order\.`}}},
		{Expression: `body.amount > 4000 && headers["x-github-event"] == "push" && query.source == "web"`},
		{Expression: `body.items.exists(i, i.sku == "B") && size(body.customer.tags) == 2`},
		{Expression: `event.verification == "valid" && method == "POST" && path.startsWith("/orders")`},
		{Verification: "valid"},
	}
	for i, f := range yes {
		if !match(f) {
			t.Errorf("filter %d should match: %+v", i, f)
		}
	}
	no := []Filter{
		{Methods: []string{"GET"}},
		{Path: &StringMatch{Op: "equals", Value: "/orders"}},
		{Headers: []FieldMatch{{Name: "X-GitHub-Event", Op: "equals", Value: "pull_request"}}},
		{Headers: []FieldMatch{{Name: "X-Missing", Op: "exists"}}},
		{Body: []FieldMatch{{Name: "amount", Op: "lt", Value: "100"}}},
		{Body: []FieldMatch{{Name: "currency", Op: "gt", Value: "1"}}},
		{Expression: `body.amount > 10000`},
		{Expression: `body.missing.field == 1`}, // evaluation error means no match
	}
	for i, f := range no {
		if match(f) {
			t.Errorf("filter %d should not match: %+v", i, f)
		}
	}
	bad := []Filter{
		{Expression: `body.amount +`},
		{Expression: `"a string"`},
		{Headers: []FieldMatch{{Name: "X", Op: "regex", Value: "("}}},
		{Headers: []FieldMatch{{Name: "X", Op: "gt", Value: "abc"}}},
		{Body: []FieldMatch{{Name: "a[", Op: "exists"}}},
		{Path: &StringMatch{Op: "glob", Value: "["}},
		{Verification: "maybe"},
	}
	for i, f := range bad {
		if _, err := CompileFilter(f); err == nil {
			t.Errorf("filter %d must not compile: %+v", i, f)
		}
	}
}

func TestFilterTrace(t *testing.T) {
	c, err := CompileFilter(Filter{Methods: []string{"GET"}, Headers: []FieldMatch{{Name: "X-GitHub-Event", Op: "equals", Value: "push"}},
		Expression: "body.amount > 1"})
	if err != nil {
		t.Fatal(err)
	}
	var steps []MatchStep
	if c.Match(context.Background(), input(order), &steps) {
		t.Fatal("must not match")
	}
	if len(steps) != 3 || steps[0].Matched || !steps[1].Matched || !steps[2].Matched {
		t.Fatalf("trace must evaluate every condition: %+v", steps)
	}
}

// The expression engine must stop runaway work regardless of the input.
func TestExpressionLimits(t *testing.T) {
	big := make([]any, 3000)
	for i := range big {
		big[i] = int64(i)
	}
	vars := input(`{}`).Vars()
	vars["body"] = map[string]any{"a": big}
	e, err := CompileExpression(`body.a.all(x, body.a.all(y, body.a.all(z, x + y + z >= 0)))`, true)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = e.EvalBool(context.Background(), vars)
	if err == nil || !(strings.Contains(err.Error(), "cost limit") || strings.Contains(err.Error(), "time limit")) {
		t.Fatalf("expected a limit error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("evaluation was not bounded: %s", elapsed)
	}
	if _, err := CompileExpression(strings.Repeat("1+", 3000)+"1", false); err == nil {
		t.Fatal("oversized expression must be rejected")
	}
}

func TestTransform(t *testing.T) {
	ctx := context.Background()
	apply := func(tr Transform, in *Input, url string) *OutRequest {
		t.Helper()
		c, err := CompileTransform(tr)
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		out, err := c.Apply(ctx, in, url)
		if err != nil {
			t.Fatalf("apply: %v", err)
		}
		return out
	}
	hdr := func(out *OutRequest, name string) (string, bool) {
		for _, h := range out.Headers {
			if strings.EqualFold(h[0], name) {
				return h[1], true
			}
		}
		return "", false
	}

	// Zero transform: original bytes and headers, minus hop-by-hop and proxy headers.
	in := input(order)
	in.Headers = append(in.Headers, [2]string{"Connection", "keep-alive"}, [2]string{"X-Forwarded-For", "1.2.3.4"}, [2]string{"Host", "x"}, [2]string{"Content-Length", "5"})
	out := apply(Transform{}, in, "https://example.com/hook")
	if string(out.Body) != order || out.BodyModified || out.Method != "POST" || out.URL != "https://example.com/hook" {
		t.Fatalf("passthrough changed the request: %+v", out)
	}
	for _, name := range []string{"Connection", "X-Forwarded-For", "Host", "Content-Length"} {
		if _, ok := hdr(out, name); ok {
			t.Errorf("%s must not be forwarded", name)
		}
	}
	if v, _ := hdr(out, "X-GitHub-Event"); v != "push" {
		t.Error("original headers must be forwarded")
	}

	out = apply(Transform{Method: "PUT", Path: "/v2/{{ body.type }}", ForwardPath: true, ForwardQuery: true,
		SetHeaders: map[string]string{"X-Total": "{{ body.amount / 100 }} {{ body.currency }}", "X-GitHub-Event": "override"}, RemoveHeaders: []string{"x-count"},
		BodyExpression: `{"id": event.id, "total": double(body.amount) / 100.0, "skus": body.items.map(i, i.sku), "vip": "vip" in body.customer.tags}`},
		input(order), "https://example.com/base?k=v")
	if out.Method != "PUT" || out.URL != "https://example.com/base/orders/42/v2/order.created?k=v&source=web&debug=1" {
		t.Fatalf("url/method: %s %s", out.Method, out.URL)
	}
	var body map[string]any
	if err := json.Unmarshal(out.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["total"] != 42.5 || body["id"] != "evt" || body["vip"] != true || len(body["skus"].([]any)) != 2 {
		t.Fatalf("body: %s", out.Body)
	}
	if v, _ := hdr(out, "X-Total"); v != "42 EUR" {
		t.Errorf("X-Total = %q", v)
	}
	if v, _ := hdr(out, "X-GitHub-Event"); v != "override" {
		t.Errorf("set_headers must replace: %q", v)
	}
	if _, ok := hdr(out, "X-Count"); ok {
		t.Error("remove_headers ignored")
	}
	if v, _ := hdr(out, "Content-Type"); v != "application/json" || !out.BodyModified {
		t.Error("transformed bodies are JSON")
	}

	out = apply(Transform{BodyTemplate: map[string]any{"amount": "{{ body.amount }}", "label": "Order of {{ body.customer.email }}", "static": []any{1.0, "x"}}}, input(order), "https://e.com")
	if string(out.Body) != `{"amount":4250,"label":"Order of a@example.com","static":[1,"x"]}` {
		t.Fatalf("template body: %s", out.Body)
	}

	for _, bad := range []Transform{
		{Method: "TRACE"},
		{SetHeaders: map[string]string{"Host": "evil"}},
		{SetHeaders: map[string]string{"Bad Header": "x"}},
		{BodyExpression: "1 +"},
		{BodyExpression: "1", BodyTemplate: map[string]any{}},
		{Path: "{{ nope( }}"},
		{RemoveHeaders: []string{"bad header"}},
	} {
		if _, err := CompileTransform(bad); err == nil {
			t.Errorf("transform must not compile: %+v", bad)
		}
	}

	// Rendered values cannot smuggle header line breaks or path traversal.
	c, _ := CompileTransform(Transform{SetHeaders: map[string]string{"X-A": "{{ body.v }}"}})
	if _, err := c.Apply(ctx, input(`{"v":"a\r\nX-Injected: 1"}`), "https://e.com"); err == nil {
		t.Error("CRLF in a rendered header must be rejected")
	}
	c, _ = CompileTransform(Transform{Path: "{{ body.v }}"})
	for _, v := range []string{`{"v":"../admin"}`, `{"v":"x?y=1"}`, `{"v":"a#b"}`} {
		if _, err := c.Apply(ctx, input(v), "https://e.com/hook"); err == nil {
			t.Errorf("path %s must be rejected", v)
		}
	}
}

func TestFormBodiesAreAddressable(t *testing.T) {
	in := &Input{Method: "POST", Path: "/", ContentType: "application/x-www-form-urlencoded", Body: []byte("event=renewed&amount=49")}
	c, err := CompileFilter(Filter{Body: []FieldMatch{{Name: "event", Op: "equals", Value: "renewed"}}, Expression: `body.amount == "49"`})
	if err != nil {
		t.Fatal(err)
	}
	if !c.Match(context.Background(), in, nil) {
		t.Fatal("form fields must be addressable")
	}
}
