package schema

import (
	"net/http"
	"strings"
	"testing"
)

const customerExample = `
openapi: 3.0.3
paths:
  /orders/{id}:
    parameters:
      - { name: id, in: path, required: true, schema: { type: integer } }
    post:
      parameters:
        - { name: mode, in: query, required: true, schema: { type: string } }
        - { name: X-Tenant, in: header, required: true, schema: { type: string } }
        - { name: session, in: cookie, required: true, schema: { type: string } }
      requestBody:
        required: true
        content:
          application/json:
            schema: { $ref: '#/components/schemas/order' }
      responses:
        201:
          description: ignored
          headers:
            X-Result: { required: true, schema: { type: string } }
          content:
            application/json:
              schema: { $ref: '#/components/schemas/order' }
  /orders/latest:
    post:
      responses:
        204: { description: literal }
components:
  schemas:
    order:
      type: object
      required: [example]
      properties:
        example: { type: integer }
      example: DROP-SAMPLE-CREDENTIAL
`

func TestCustomerOpenAPIExchange(t *testing.T) {
	c, err := ParseCustomerContract([]byte(customerExample))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := c.Document()
	if err != nil || strings.Contains(string(doc), "DROP-SAMPLE-CREDENTIAL") {
		t.Fatalf("retained example: %s", doc)
	}
	c, err = ParseCustomerContract(doc)
	if err != nil {
		t.Fatal(err)
	}
	base := func() ContractExchange {
		return ContractExchange{Method: "POST", Path: "/orders/42", Query: "mode=normal",
			RequestHeaders:  http.Header{"Content-Type": {"application/json"}, "X-Tenant": {"production"}, "Cookie": {"session=present"}},
			ResponseHeaders: http.Header{"Content-Type": {"application/json; charset=utf-8"}, "X-Result": {"created"}},
			RequestBody:     []byte(`{"example":3}`), ResponseBody: []byte(`{"example":3}`), Status: 201}
	}
	for _, direction := range []string{"request", "response"} {
		if finding := c.Validate(base(), direction); finding.Outcome != "compatible" {
			t.Fatalf("%s: %+v", direction, finding)
		}
	}
	for _, tc := range []struct {
		name, dir, location, code string
		edit                      func(*ContractExchange)
	}{
		{"status", "response", "status", "undeclared_status", func(e *ContractExchange) { e.Status = 202 }},
		{"query", "request", "query/mode", "required", func(e *ContractExchange) { e.Query = "" }},
		{"path", "request", "path/id", "invalid_serialization", func(e *ContractExchange) { e.Path = "/orders/invalid" }},
		{"request header", "request", "header/x-tenant", "required", func(e *ContractExchange) { e.RequestHeaders.Del("X-Tenant") }},
		{"response header", "response", "header/x-result", "required", func(e *ContractExchange) { e.ResponseHeaders.Del("X-Result") }},
		{"cookie", "request", "cookie/session", "required", func(e *ContractExchange) { e.RequestHeaders.Del("Cookie") }},
		{"request media", "request", "media_type", "undeclared_media_type", func(e *ContractExchange) { e.RequestHeaders.Set("Content-Type", "text/plain") }},
		{"response media", "response", "media_type", "undeclared_media_type", func(e *ContractExchange) { e.ResponseHeaders.Set("Content-Type", "text/plain") }},
		{"json body", "response", "body/example", "schema_type", func(e *ContractExchange) { e.ResponseBody = []byte(`{"example":"wrong"}`) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := base()
			tc.edit(&e)
			f := c.Validate(e, tc.dir)
			if f.Outcome != "violation" || len(f.Issues) != 1 || f.Issues[0].Location != tc.location || f.Issues[0].Code != tc.code {
				t.Fatalf("%+v", f)
			}
		})
	}
	e := base()
	e.Path, e.Status, e.ResponseBody = "/orders/latest", 204, nil
	if f := c.Validate(e, "response"); f.Outcome != "compatible" || f.Operation != "POST /orders/latest" {
		t.Fatal(f)
	}
	e.ResponseUnknown = true
	if f := c.Validate(e, "response"); f.Outcome != "indeterminate" {
		t.Fatal(f)
	}
	for _, unsupported := range []string{
		strings.ReplaceAll(customerExample, "#/components/schemas/order", "https://example.invalid/private.json"),
		strings.ReplaceAll(customerExample, "{ name: mode, in: query, required: true, schema: { type: string } }", "{ name: mode, in: query, style: deepObject, schema: { type: object } }"),
		strings.ReplaceAll(customerExample, "/orders/latest:", "/orders/{other}:"),
	} {
		contract, err := ParseCustomerContract([]byte(unsupported))
		if err != nil {
			t.Fatal(err)
		}
		if f := contract.Validate(base(), "request"); f.Outcome != "indeterminate" {
			t.Fatalf("unsupported contract received %+v", f)
		}
	}
}

func TestCustomerOpenAPIBreakingChange(t *testing.T) {
	parse := func(s string) *CustomerContract {
		t.Helper()
		c, err := ParseCustomerContract([]byte(s))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	old := parse(customerExample)
	next := parse(strings.Replace(customerExample, "name: mode, in: query, required: true", "name: mode, in: query, required: false", 1))
	f := CompareCustomerContracts(old, next)
	if f.Request != "compatible" || f.Response != "compatible" {
		t.Fatal(f)
	}
	f = CompareCustomerContracts(next, old)
	if f.Request != "breaking" || f.Response != "compatible" {
		t.Fatal(f)
	}
	newStatus := parse(strings.Replace(customerExample, "        201:", "        202:", 1))
	f = CompareCustomerContracts(old, newStatus)
	if f.Request != "compatible" || f.Response != "breaking" {
		t.Fatal(f)
	}
	external := parse(strings.ReplaceAll(customerExample, "#/components/schemas/order", "https://example.invalid/another-contract"))
	f = CompareCustomerContracts(old, external)
	if f.Request != "unknown" || f.Response != "unknown" {
		t.Fatal(f)
	}
}

func TestCustomerOpenAPIBreakingChangeClosedBodyDirection(t *testing.T) {
	document := func(properties string) []byte {
		shape := `{"type":"object","additionalProperties":false,"properties":` + properties + `}`
		media := `{"content":{"application/json":{"schema":` + shape + `}}}`
		return []byte(`{"openapi":"3.1.0","paths":{"/items":{"post":{"requestBody":` + media + `,"responses":{"200":` + media + `}}}}}`)
	}
	a, err := ParseCustomerContract(document(`{"id":{"type":"integer"}}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseCustomerContract(document(`{"id":{"type":"integer"},"label":{"type":"string"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := CompareCustomerContracts(a, b); got.Request != "compatible" || got.Response != "breaking" {
		t.Fatal(got)
	}
	if got := CompareCustomerContracts(b, a); got.Request != "breaking" || got.Response != "compatible" {
		t.Fatal(got)
	}
}

func TestCustomerOpenAPIBreakingChangeRouteAndParameterSelection(t *testing.T) {
	parse := func(paths string) *CustomerContract {
		t.Helper()
		c, err := ParseCustomerContract([]byte(`{"openapi":"3.1.0","paths":{` + paths + `}}`))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	base := `"/orders/{id}":{"get":{"responses":{"200":{"headers":{"X-Receipt":{"required":true,"schema":{"type":"string"}}}}}}}`
	literal := `"/orders/special":{"get":{"parameters":[{"in":"header","name":"X-Required","required":true,"schema":{"type":"string"}}],"responses":{"202":{}}}}`
	a := parse(base)
	b := parse(base + "," + literal)
	e := ContractExchange{Method: "GET", Path: "/orders/special", Status: 202}
	if a.Validate(e, "request").Outcome != "compatible" || b.Validate(e, "request").Outcome != "violation" ||
		a.Validate(e, "response").Outcome != "violation" || b.Validate(e, "response").Outcome != "compatible" {
		t.Fatal("wire expectations do not demonstrate both directions")
	}
	if got := CompareCustomerContracts(a, b); got.Request != "breaking" || got.Response != "breaking" {
		t.Fatal(got)
	}
	integerPath := strings.Replace(base, `"responses":`, `"parameters":[{"in":"path","name":"id","required":true,"schema":{"type":"integer"}}],"responses":`, 1)
	if got := CompareCustomerContracts(parse(integerPath), parse(integerPath+","+literal)); got.Request != "compatible" || got.Response != "breaking" {
		t.Fatal("the prior template rejected this literal as a request", got)
	}
	if got := CompareCustomerContracts(a, parse(strings.ReplaceAll(base, "X-Receipt", "x-receipt"))); got.Request != "compatible" || got.Response != "compatible" {
		t.Fatal(got)
	}
	ambiguous := base + `,"/{resource}/special":{"get":{"responses":{"200":{}}}}`
	if got := CompareCustomerContracts(a, parse(ambiguous)); got.Request != "unknown" || got.Response != "unknown" {
		t.Fatal(got)
	}
	optional := strings.Replace(base, `"responses":`, `"parameters":[{"in":"query","name":"limit","schema":{"type":"integer"}}],"responses":`, 1)
	if got := CompareCustomerContracts(a, parse(optional)); got.Request != "breaking" || got.Response != "compatible" {
		t.Fatal(got)
	}
	optional = strings.Replace(optional, `"in":"query"`, `"in":"query","style":"deepObject"`, 1)
	if got := CompareCustomerContracts(a, parse(optional)); got.Request != "unknown" || got.Response != "compatible" {
		t.Fatal(got)
	}
}

func TestCustomerOpenAPIExchangeBoundsViolationLocation(t *testing.T) {
	name := strings.Repeat("a", 800)
	raw := `{"openapi":"3.1.0","paths":{"/":{"post":{"requestBody":{"content":{"application/json":{"schema":{"type":"object","properties":{"` + name + `":{"type":"number"}}}}}},"responses":{"200":{}}}}}}`
	c, err := ParseCustomerContract([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	e := ContractExchange{Method: "POST", Path: "/", RequestHeaders: http.Header{"Content-Type": {"application/json"}}, RequestBody: []byte(`{"` + name + `":"invalid"}`)}
	f := c.Validate(e, "request")
	if f.Outcome != "violation" || len(f.Issues) != 1 || f.Issues[0].Location != "schema" || f.Issues[0].Code != "schema_type" {
		t.Fatal(f)
	}
}

func TestCustomerOpenAPIExchangeBoundsExactNumbers(t *testing.T) {
	form := `{"openapi":"3.1.0","paths":{"/":{"post":{"requestBody":{"content":{"application/json":{"schema":{"type":"number","maximum":LIMIT}}}},"responses":{"200":{}}}}}}`
	for _, number := range []string{"1e-1000000", "1e1000000"} {
		if _, err := ParseCustomerContract([]byte(strings.ReplaceAll(form, "LIMIT", number))); err == nil {
			t.Fatal("oversized exact exponent was accepted", number)
		}
	}
	c, err := ParseCustomerContract([]byte(strings.ReplaceAll(form, "LIMIT", "1e250")))
	if err != nil {
		t.Fatal(err)
	}
	e := ContractExchange{Method: "POST", Path: "/", RequestHeaders: http.Header{"Content-Type": {"application/json"}}}
	for body, outcome := range map[string]string{"1e250": "compatible", "1e251": "violation", "1e-1000000": "indeterminate"} {
		e.RequestBody = []byte(body)
		if finding := c.Validate(e, "request"); finding.Outcome != outcome {
			t.Fatal(body, finding)
		}
	}
}

func TestCustomerOpenAPIBreakingChangeComparesExactNumericEnumValues(t *testing.T) {
	parse := func(number string) *CustomerContract {
		t.Helper()
		raw := `{"openapi":"3.1.0","paths":{"/":{"post":{"responses":{"200":{"content":{"application/json":{"schema":{"enum":[{"count":NUMBER}]}}}}}}}}}`
		c, err := ParseCustomerContract([]byte(strings.ReplaceAll(raw, "NUMBER", number)))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	baseline := parse("1.0")
	if got := CompareCustomerContracts(baseline, parse("1e0")); got.Response != "compatible" {
		t.Fatal(got)
	}
	if got := CompareCustomerContracts(baseline, parse("2")); got.Response != "breaking" {
		t.Fatal(got)
	}
}

func TestCustomerOpenAPIBreakingChangeUsesExchangeSerialization(t *testing.T) {
	const source = `{
	  "openapi":"3.1.0",
	  "paths":{"/items":{"post":{
	    "parameters":[{"in":"query","name":"ids","explode":true,"schema":{"type":"array","items":{"type":"integer"}}}],
	    "requestBody":{"content":{"application/json":{"schema":{"type":"object"}}}},
	    "responses":{"200":{"content":{"application/json":{"schema":{"type":"object"}}}}}
	  }}}
	}`
	parse := func(text string) *CustomerContract {
		t.Helper()
		contract, err := ParseCustomerContract([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		return contract
	}
	lower := parse(source)
	upper := parse(strings.ReplaceAll(source, "application/json", "Application/JSON"))
	ex := ContractExchange{Method: "POST", Path: "/items", Query: "ids=1&ids=2", Status: 200,
		RequestHeaders:  http.Header{"Content-Type": {"application/json"}},
		ResponseHeaders: http.Header{"Content-Type": {"application/json"}},
		RequestBody:     []byte("{}"), ResponseBody: []byte("{}")}
	if got := CompareCustomerContracts(lower, upper); got.Request != "compatible" || got.Response != "compatible" {
		t.Fatalf("case-only media change: %+v", got)
	}
	for _, direction := range []string{"request", "response"} {
		if got := upper.Validate(ex, direction); got.Outcome != "compatible" {
			t.Fatalf("%s validation disagrees with media comparison: %+v", direction, got)
		}
	}
	unsupported := strings.ReplaceAll(source, `"explode":true`, `"explode":false`)
	old := parse(unsupported)
	next := parse(strings.ReplaceAll(unsupported, `"type":"integer"`, `"type":"string"`))
	ex.Query = "ids=1,2"
	if got := old.Validate(ex, "request"); got.Outcome != "indeterminate" {
		t.Fatalf("expected a query serialization the validator cannot interpret: %+v", got)
	}
	if got := CompareCustomerContracts(old, next); got.Request != "unknown" || got.Response != "compatible" {
		t.Fatalf("non-exploded query array: %+v", got)
	}
}
