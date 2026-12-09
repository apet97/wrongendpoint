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
