package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wrongendpoint/wrongendpoint/internal/testutil"
)

func TestMockEndpoints(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	m := f.c.Post("/mocks", map[string]any{"name": "Payments"}).Want(201).Map()
	id, base := m["id"].(string), m["url"].(string)
	rule := func(body map[string]any) string {
		t.Helper()
		return f.c.Post("/mocks/"+id+"/rules", body).Want(201).Str("id")
	}
	get := func(method, path string, body string, headers map[string]string) (*http.Response, string) {
		t.Helper()
		resp, b := raw(t, method, base+path, []byte(body), headers)
		return resp, string(b)
	}

	// Path parameters, templates, query and header conditions.
	rule(map[string]any{"name": "customer", "method": "GET", "path": "/v1/customers/{id}",
		"responses": []map[string]any{{"status": 200, "template": true, "headers": map[string]string{"X-Request-Path": "{{ path }}"},
			"json": map[string]any{"id": "{{ params.id }}", "expand": "{{ has(query.expand) ? query.expand : 'none' }}", "n": "{{ size(params.id) }}", "literal": 5}}}})
	resp, body := get("GET", "/v1/customers/cus_42?expand=cards", "", nil)
	var got map[string]any
	json.Unmarshal([]byte(body), &got) //nolint:errcheck
	if resp.StatusCode != 200 || got["id"] != "cus_42" || got["expand"] != "cards" || got["n"] != float64(6) || got["literal"] != float64(5) ||
		resp.Header.Get("X-Request-Path") != "/v1/customers/cus_42" || !strings.Contains(resp.Header.Get("Content-Type"), "json") {
		t.Fatalf("templated response: %d %s %v", resp.StatusCode, body, resp.Header)
	}
	if resp.Header.Get("X-Wrongendpoint-Mock-Rule") == "" || resp.Header.Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("mock response headers: %v", resp.Header)
	}

	// Response sequences.
	rule(map[string]any{"name": "cycle", "method": "POST", "path": "/v1/charges", "sequence_mode": "cycle",
		"responses": []map[string]any{{"status": 201, "body": "one"}, {"status": 201, "body": "two"}, {"status": 402, "body": "declined"}}})
	rule(map[string]any{"name": "hold", "method": "GET", "path": "/status", "sequence_mode": "hold_last",
		"responses": []map[string]any{{"status": 503}, {"status": 503}, {"status": 200, "body": "up"}}})
	var seq []string
	for i := 0; i < 7; i++ {
		_, b := get("POST", "/v1/charges", `{"amount":10}`, nil)
		seq = append(seq, b)
	}
	if strings.Join(seq, ",") != "one,two,declined,one,two,declined,one" {
		t.Fatalf("cycle sequence: %v", seq)
	}
	var codes []int
	for i := 0; i < 5; i++ {
		r, _ := get("GET", "/status", "", nil)
		codes = append(codes, r.StatusCode)
	}
	if fmt.Sprint(codes) != "[503 503 200 200 200]" {
		t.Fatalf("hold_last sequence: %v", codes)
	}

	// Body conditions and priority override the general rule deterministically.
	rule(map[string]any{"name": "review", "method": "POST", "path": "/v1/charges", "priority": 10,
		"conditions": map[string]any{"body": []map[string]any{{"name": "amount", "op": "gt", "value": "100000"}}, "headers": []map[string]any{{"name": "X-Tenant", "op": "exists"}}},
		"responses":  []map[string]any{{"status": 202, "body": "review"}}})
	if r, b := get("POST", "/v1/charges", `{"amount":500000}`, map[string]string{"Content-Type": "application/json", "X-Tenant": "t1"}); r.StatusCode != 202 || b != "review" {
		t.Fatalf("conditional rule: %d %s", r.StatusCode, b)
	}
	if r, _ := get("POST", "/v1/charges", `{"amount":500000}`, map[string]string{"Content-Type": "application/json"}); r.StatusCode == 202 {
		t.Fatal("all conditions must hold")
	}

	// Latency simulation and faults.
	rule(map[string]any{"method": "GET", "path": "/slow", "responses": []map[string]any{{"status": 200, "delay_ms": 300}}})
	start := time.Now()
	if r, _ := get("GET", "/slow", "", nil); r.StatusCode != 200 || time.Since(start) < 300*time.Millisecond {
		t.Fatalf("latency: %d after %s", r.StatusCode, time.Since(start))
	}
	rule(map[string]any{"method": "GET", "path": "/reset", "responses": []map[string]any{{"status": 200, "fault": "close_connection"}}})
	req, _ := http.NewRequest("GET", base+"/reset", nil)
	if resp, err := http.DefaultTransport.RoundTrip(req); err == nil {
		resp.Body.Close()
		t.Fatalf("close_connection must drop the connection, got status %d", resp.StatusCode)
	}

	// Unmatched requests: a descriptive 404 that is recorded; automatic CORS preflight.
	if r, b := get("DELETE", "/nothing/here", "", nil); r.StatusCode != 404 || !strings.Contains(b, "no_matching_rule") {
		t.Fatalf("unmatched: %d %s", r.StatusCode, b)
	}
	if r, _ := get("OPTIONS", "/v1/charges", "", map[string]string{"Origin": "http://localhost:5173", "Access-Control-Request-Method": "POST", "Access-Control-Request-Headers": "content-type"}); r.StatusCode != 204 || r.Header.Get("Access-Control-Allow-Headers") != "content-type" {
		t.Fatalf("preflight: %d %v", r.StatusCode, r.Header)
	}

	// Request history and verification.
	history := f.c.Get("/events?limit=200&mock_id=" + id).Want(200).Items()
	if len(history) < 15 || history[0]["source"] != "mock" {
		t.Fatalf("history: %d", len(history))
	}
	verify := func(body map[string]any) map[string]any {
		t.Helper()
		return f.c.Post("/mocks/"+id+"/verify", body).Want(200).Map()
	}
	if v := verify(map[string]any{"method": "POST", "path": "/v1/charges", "exactly": 9}); v["passed"] != true || v["count"] != float64(9) {
		t.Fatalf("verify exactly: %v", v)
	}
	if v := verify(map[string]any{"path": "/v1/customers/{id}", "conditions": map[string]any{"expression": `params.id == "cus_42" && query.expand == "cards"`}}); v["passed"] != true || v["count"] != float64(1) {
		t.Fatalf("verify with conditions: %v", v)
	}
	if v := verify(map[string]any{"method": "PUT", "path": "/v1/charges"}); v["passed"] != false || v["expected"] != "at least 1" {
		t.Fatalf("verify failing: %v", v)
	}
	if v := verify(map[string]any{"path": "/status", "at_least": 2, "at_most": 4}); v["passed"] != false || v["count"] != float64(5) {
		t.Fatalf("verify range: %v", v)
	}

	// Rules are listed in resolution order; reset restarts sequences and can clear history.
	listed := f.c.Get("/mocks/" + id + "/rules").Want(200).List()
	if listed[0]["name"] != "review" {
		t.Fatalf("resolution order must start with the highest priority: %v", listed[0]["name"])
	}
	f.c.Post("/mocks/"+id+"/reset", map[string]any{"delete_requests": true}).Want(204)
	if _, b := get("POST", "/v1/charges", `{}`, nil); b != "one" {
		t.Fatalf("sequence after reset: %s", b)
	}
	if n := len(f.c.Get("/events?mock_id=" + id).Want(200).Items()); n != 1 {
		t.Fatalf("history after reset: %d", n)
	}

	// Disabled rules and disabled mocks.
	f.c.Patch("/mocks/"+id+"/rules/"+listed[0]["id"].(string), map[string]any{"enabled": false}).Want(200)
	if r, _ := get("POST", "/v1/charges", `{"amount":500000}`, map[string]string{"Content-Type": "application/json", "X-Tenant": "t"}); r.StatusCode == 202 {
		t.Fatal("a disabled rule must not match")
	}
	f.c.Patch("/mocks/"+id, map[string]any{"enabled": false}).Want(200)
	if r, _ := get("GET", "/status", "", nil); r.StatusCode != 503 {
		t.Fatalf("disabled mock: %d", r.StatusCode)
	}
	// Validation.
	for _, bad := range []map[string]any{
		{"path": "no-slash", "responses": []map[string]any{{"status": 200}}},
		{"path": "/x", "responses": []map[string]any{}},
		{"path": "/x", "responses": []map[string]any{{"status": 200, "headers": map[string]string{"Set-Cookie": "a=b"}}}},
		{"path": "/x", "responses": []map[string]any{{"status": 200, "template": true, "body": "{{ broken( }}"}}},
		{"path": "/x", "responses": []map[string]any{{"status": 200, "delay_ms": 60000}}},
	} {
		f.c.Post("/mocks/"+id+"/rules", bad).Want(422)
	}
}

func TestMockOpenAPIImport(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	m := f.c.Post("/mocks", map[string]any{"name": "Imported"}).Want(201).Map()
	id, base := m["id"].(string), m["url"].(string)
	doc := `openapi: 3.0.3
info: {title: Shop, version: "1"}
paths:
  /products:
    get:
      operationId: listProducts
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema:
                type: array
                items: {$ref: '#/components/schemas/Product'}
  /products/{id}:
    get:
      responses:
        "200":
          description: ok
          content:
            application/json:
              example: {id: p1, name: Lamp, price: 39.5}
components:
  schemas:
    Product:
      type: object
      properties:
        id: {type: string, format: uuid}
        name: {type: string}
        price: {type: number}
        in_stock: {type: boolean}
`
	res := f.c.Post("/mocks/"+id+"/import-openapi", map[string]any{"document": doc}).Want(200).Map()
	if res["created"] != float64(2) {
		t.Fatalf("import: %v", res)
	}
	resp, body := raw(t, "GET", base+"/products/anything", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"name":"Lamp"`) {
		t.Fatalf("example response: %d %s", resp.StatusCode, body)
	}
	_, body = raw(t, "GET", base+"/products", nil, nil)
	var list []map[string]any
	if err := json.Unmarshal(body, &list); err != nil || len(list) != 1 || list[0]["in_stock"] != true || list[0]["name"] != "string" {
		t.Fatalf("generated response: %s", body)
	}
	// Replace swaps the whole rule set; invalid documents are rejected.
	f.c.Post("/mocks/"+id+"/import-openapi", map[string]any{"document": doc, "replace": true}).Want(200)
	if n := len(f.c.Get("/mocks/" + id + "/rules").Want(200).List()); n != 2 {
		t.Fatalf("replace: %d rules", n)
	}
	f.c.Post("/mocks/"+id+"/import-openapi", map[string]any{"document": `{"swagger":"2.0"}`}).Want(422)
	f.c.Post("/mocks/"+id+"/import-openapi", map[string]any{"document": "::: not yaml"}).Want(422)
}

func TestTestingTools(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	schema := map[string]any{"type": "object", "required": []string{"zen"}}
	epID, epURL := f.endpoint(map[string]any{"verification": map[string]any{"provider": "github"}, "secret": "gh-secret", "request_schema": schema})
	dest := f.destination("d", sink.URL, nil)
	f.route(epID, []string{dest}, nil)

	// Templates for the supported providers.
	templates := f.c.Get("/templates").Want(200).List()
	providers := map[string]bool{}
	var ping map[string]any
	for _, tpl := range templates {
		providers[tpl["provider"].(string)] = true
		if tpl["id"] == "github.ping" {
			ping = tpl
		}
	}
	for _, p := range []string{"github", "stripe", "shopify", "standard_webhooks", "generic"} {
		if !providers[p] {
			t.Errorf("no template for %s", p)
		}
	}
	// Synthetic signature for a secret the user supplies; the result verifies on a real endpoint.
	sig := f.c.Post("/signatures", map[string]any{"signing": map[string]any{"provider": "github", "secret": "gh-secret"}, "body": ping["body"]}).Want(200).Map()
	h := sig["headers"].([]any)[0].(map[string]any)
	_, viaHTTP := send(t, epURL, ping["body"].(string), map[string]string{h["name"].(string): h["value"].(string), "X-GitHub-Event": "ping"})
	if ev := f.c.Get("/events/" + viaHTTP).Want(200).Map(); ev["verification_status"] != "valid" || ev["schema_status"] != "valid" {
		t.Fatalf("generated signature must verify: %v %v", ev["verification_status"], ev["schema_status"])
	}
	// The signing operation never uses a stored secret.
	f.c.Post("/signatures", map[string]any{"signing": map[string]any{"provider": "github"}, "endpoint_id": epID, "body": "x"}).Want(422)

	// A reproducible test from a captured event: signature headers are regenerated at run time.
	tc := f.c.Post("/events/"+viaHTTP+"/test-case", map[string]any{"name": "ping stays valid"}).Want(201).Map()
	if tc["source_event_id"] != viaHTTP || tc["signing"].(map[string]any)["use_endpoint_policy"] != true || tc["request"].(map[string]any)["body"] != ping["body"] {
		t.Fatalf("test case from event: %v", tc)
	}
	rawTC, _ := json.Marshal(tc)
	if strings.Contains(string(rawTC), "X-Hub-Signature") || strings.Contains(string(rawTC), "gh-secret") {
		t.Fatalf("stale signature or secret stored in the test case: %s", rawTC)
	}
	run := f.c.Post("/test-cases/"+tc["id"].(string)+"/run", map[string]any{}).Want(200).Map()
	if run["status"] != "passed" || run["runner"] != "server" || len(run["results"].([]any)) != 3 {
		t.Fatalf("run: %v", run)
	}
	if run["response"].(map[string]any)["event_id"] == "" {
		t.Fatal("the run must reference the event it produced")
	}
	// Assertions on routing, schema and response.
	full := f.c.Post("/test-cases", map[string]any{"name": "full", "target": map[string]any{"type": "endpoint", "id": epID},
		"request": map[string]any{"method": "POST", "path": "/hooks", "headers": []map[string]string{{"name": "X-GitHub-Event", "value": "ping"}}, "body": `{"zen":"ok"}`},
		"signing": map[string]any{"provider": "github", "use_endpoint_policy": true},
		"assertions": []map[string]any{{"type": "status", "value": "2xx"}, {"type": "verification"}, {"type": "schema_valid"}, {"type": "deliveries", "op": "equals", "value": "1"},
			{"type": "response_time", "value": "2000"}}}).Want(201).Str("id")
	if r := f.c.Post("/test-cases/"+full+"/run", map[string]any{}).Want(200).Map(); r["status"] != "passed" {
		t.Fatalf("full test: %v", r["results"])
	}
	// A failing test reports which assertion failed and why.
	failing := f.c.Post("/test-cases", map[string]any{"name": "unsigned is rejected by assertion", "target": map[string]any{"type": "endpoint", "id": epID},
		"request": map[string]any{"method": "POST", "body": `{"nope":1}`}, "assertions": []map[string]any{{"type": "status", "value": "200"}, {"type": "verification"}, {"type": "schema_valid"}}}).Want(201).Str("id")
	fr := f.c.Post("/test-cases/"+failing+"/run", map[string]any{}).Want(200).Map()
	results := fr["results"].([]any)
	if fr["status"] != "failed" || results[0].(map[string]any)["passed"] != true || results[1].(map[string]any)["passed"] != false || results[1].(map[string]any)["actual"] != "missing" ||
		results[2].(map[string]any)["message"] == "" {
		t.Fatalf("failing run: %v", fr)
	}
	// A per-run secret is used but not stored.
	wrong := f.c.Post("/test-cases/"+full+"/run", map[string]any{"secret": "not-the-secret"}).Want(200).Map()
	if wrong["status"] != "failed" {
		t.Fatalf("run with a wrong secret must fail verification: %v", wrong["status"])
	}
	// Secrets cannot be saved in a test case.
	f.c.Patch("/test-cases/"+full, map[string]any{"signing": map[string]any{"provider": "github", "secret": "leak"}}).Want(422)

	// Mock and destination targets.
	mock := f.c.Post("/mocks", map[string]any{"name": "m"}).Want(201).Map()
	f.c.Post("/mocks/"+mock["id"].(string)+"/rules", map[string]any{"method": "POST", "path": "/orders", "responses": []map[string]any{{"status": 201, "json": map[string]any{"id": "o1", "items": []int{1, 2}}}}}).Want(201)
	mockTest := f.c.Post("/test-cases", map[string]any{"name": "mock", "target": map[string]any{"type": "mock", "id": mock["id"]},
		"request": map[string]any{"method": "POST", "path": "/orders", "body": "{}"},
		"assertions": []map[string]any{{"type": "status", "value": "201"}, {"type": "body_json", "name": "items[1]", "value": "2"},
			{"type": "body_schema", "schema": map[string]any{"type": "object", "required": []string{"id"}}}, {"type": "header", "name": "Content-Type", "op": "contains", "value": "json"}}}).Want(201).Str("id")
	sink.Handle = func(_ int, r received) (int, string, time.Duration) {
		return 200, fmt.Sprintf(`{"echo_path":%q,"method":%q}`, r.Path, r.Method), 0
	}
	destTest := f.c.Post("/test-cases", map[string]any{"name": "destination", "target": map[string]any{"type": "destination", "id": dest},
		"request":    map[string]any{"method": "PUT", "path": "/probe", "query": "a=1", "body": `{"x":1}`},
		"assertions": []map[string]any{{"type": "body_json", "name": "echo_path", "value": "/probe?a=1"}, {"type": "body_json", "name": "method", "value": "PUT"}}}).Want(201).Str("id")
	urlTest := f.c.Post("/test-cases", map[string]any{"name": "local", "target": map[string]any{"type": "url", "url": "http://localhost:3000/webhooks"},
		"request": map[string]any{"method": "POST", "body": "{}"}, "assertions": []map[string]any{{"type": "status", "value": "2xx"}}}).Want(201).Str("id")
	if r := f.c.Post("/test-cases/"+urlTest+"/run", map[string]any{}).Want(200).Map(); r["status"] != "error" || !strings.Contains(r["error"].(string), "CLI") {
		t.Fatalf("url targets run only from the CLI: %v", r)
	}

	// Suite run: machine-readable summary; url targets are left to the CLI.
	suite := f.c.Post("/test-runs", map[string]any{}).Want(200).Map()
	if suite["status"] != "failed" || suite["total"] != float64(5) || suite["passed"] != float64(4) || suite["failed"] != float64(1) || suite["errors"] != float64(0) {
		t.Fatalf("suite: total %v passed %v failed %v errors %v", suite["total"], suite["passed"], suite["failed"], suite["errors"])
	}
	green := f.c.Post("/test-runs", map[string]any{"test_case_ids": []string{mockTest, destTest, full}}).Want(200).Map()
	if green["status"] != "passed" || green["total"] != float64(3) {
		t.Fatalf("selected suite: %v", green["status"])
	}
	// CLI-reported run and history.
	f.c.Post("/test-runs/report", map[string]any{"test_case_id": urlTest, "status": "passed", "target_label": "http://localhost:3000/webhooks", "duration_ms": 12,
		"results": []map[string]any{{"assertion": map[string]any{"type": "status", "value": "2xx"}, "passed": true, "actual": "200"}}}).Want(201)
	history := f.c.Get("/test-runs?test_case_id=" + urlTest).Want(200).Items()
	if len(history) != 2 || history[0]["runner"] != "cli" || history[0]["status"] != "passed" {
		t.Fatalf("history: %v", history)
	}
	if n := len(f.c.Get("/test-runs?status=failed").Want(200).Items()); n < 2 {
		t.Fatalf("failed runs: %d", n)
	}
	listed := f.c.Get("/test-cases").Want(200).Items()
	if len(listed) != 6 || listed[0]["last_run"] == nil {
		t.Fatalf("test cases with last run: %d", len(listed))
	}
	f.c.Delete("/test-cases/" + urlTest).Want(204)
	f.c.Get("/test-runs?test_case_id=" + urlTest).Want(200)
}
