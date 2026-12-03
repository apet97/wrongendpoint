package mock

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/wrongendpoint/wrongendpoint/internal/rules"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

func TestPattern(t *testing.T) {
	type tc struct {
		pattern, path string
		ok            bool
		params        map[string]string
	}
	for _, c := range []tc{
		{"/", "/", true, nil},
		{"/users", "/users", true, nil},
		{"/users", "/users/", false, nil},
		{"/users/{id}", "/users/42", true, map[string]string{"id": "42"}},
		{"/users/{id}", "/users/a%2Fb", true, map[string]string{"id": "a/b"}},
		{"/users/{id}", "/users/", false, nil},
		{"/users/{id}", "/users/42/orders", false, nil},
		{"/users/{id}/orders/{order}", "/users/7/orders/9", true, map[string]string{"id": "7", "order": "9"}},
		{"/files/*", "/files/a/b/c.txt", true, nil},
		{"/files/*", "/files", true, nil},
		{"/files/*", "/other", false, nil},
		{"/*", "/anything/at/all", true, nil},
	} {
		p, err := ParsePattern(c.pattern)
		if err != nil {
			t.Fatalf("%s: %v", c.pattern, err)
		}
		params, ok := p.Match(c.path)
		if ok != c.ok {
			t.Errorf("%s vs %s: got %v", c.pattern, c.path, ok)
		}
		for k, v := range c.params {
			if params[k] != v {
				t.Errorf("%s vs %s: param %s = %q, want %q", c.pattern, c.path, k, params[k], v)
			}
		}
	}
	for _, bad := range []string{"users", "/a/*/b", "/a/{}", "/a/{x}/{x}", "/a/pre{x}", "/a?x=1", "/a/b*"} {
		if _, err := ParsePattern(bad); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}

func rule(id, method, path string, priority int, conds rules.Conditions) api.MockRule {
	return api.MockRule{ID: id, Enabled: true, Method: method, Path: path, Priority: priority, Conditions: conds,
		Responses: []api.MockResponse{{Status: 200, Body: id}}}
}

// Overlapping rules resolve the same way regardless of the order in which they are stored.
func TestDeterministicResolution(t *testing.T) {
	base := []api.MockRule{
		rule("01-wild", "*", "/*", 0, rules.Conditions{}),
		rule("02-param", "GET", "/users/{id}", 0, rules.Conditions{}),
		rule("03-literal", "GET", "/users/me", 0, rules.Conditions{}),
		rule("04-anymethod", "*", "/users/me", 0, rules.Conditions{}),
		rule("05-cond", "GET", "/users/me", 0, rules.Conditions{Headers: []rules.FieldMatch{{Name: "X-Beta", Op: "exists"}}}),
		rule("06-prio", "GET", "/users/{id}", 5, rules.Conditions{Query: []rules.FieldMatch{{Name: "force", Op: "equals", Value: "1"}}}),
		rule("07-twin", "GET", "/users/me", 0, rules.Conditions{}),
	}
	resolveWith := func(order []int, method, path, query string, headers [][2]string) string {
		var compiled []*compiledRule
		for _, i := range order {
			c, err := compileRule(base[i])
			if err != nil {
				t.Fatal(err)
			}
			compiled = append(compiled, c)
		}
		sortRules(compiled)
		r, _ := resolve(context.Background(), compiled, &rules.Input{Method: method, Path: path, RawQuery: query, Headers: headers})
		if r == nil {
			return ""
		}
		return r.ID
	}
	orders := [][]int{{0, 1, 2, 3, 4, 5, 6}, {6, 5, 4, 3, 2, 1, 0}, {3, 0, 6, 2, 5, 1, 4}}
	type tc struct {
		method, path, query string
		headers             [][2]string
		want                string
	}
	for _, c := range []tc{
		{"GET", "/users/me", "", nil, "03-literal"},                       // literal beats param; older twin wins; specific method beats *
		{"GET", "/users/me", "", [][2]string{{"X-Beta", "1"}}, "05-cond"}, // more conditions win among equals
		{"POST", "/users/me", "", nil, "04-anymethod"},                    // only * accepts POST on the literal path
		{"GET", "/users/42", "", nil, "02-param"},                         // param rule
		{"GET", "/users/me", "force=1", nil, "06-prio"},                   // priority beats specificity
		{"DELETE", "/users/42", "", nil, "01-wild"},                       // wildcard is the fallback
		{"HEAD", "/users/42", "", nil, "02-param"},                        // HEAD is served by GET rules
		{"GET", "/elsewhere/deep/path", "", nil, "01-wild"},
	} {
		for _, order := range orders {
			if got := resolveWith(order, c.method, c.path, c.query, c.headers); got != c.want {
				t.Errorf("%s %s?%s (order %v): got %q, want %q", c.method, c.path, c.query, order, got, c.want)
			}
		}
	}
}

func TestValidateRule(t *testing.T) {
	ok := api.MockRule{Method: "post", Path: "/x", Responses: []api.MockResponse{{Status: 201, Template: true, JSON: map[string]any{"id": "{{ uuid() }}"}}}}
	if err := ValidateRule(ok); err != nil {
		t.Fatal(err)
	}
	for name, r := range map[string]api.MockRule{
		"no responses":    {Path: "/x"},
		"bad status":      {Path: "/x", Responses: []api.MockResponse{{Status: 99}}},
		"body and json":   {Path: "/x", Responses: []api.MockResponse{{Status: 200, Body: "a", JSON: 1}}},
		"bad template":    {Path: "/x", Responses: []api.MockResponse{{Status: 200, Template: true, Body: "{{ 1 + }}"}}},
		"bad fault":       {Path: "/x", Responses: []api.MockResponse{{Status: 200, Fault: "explode"}}},
		"bad method":      {Path: "/x", Method: "TRACE", Responses: []api.MockResponse{{Status: 200}}},
		"bad path":        {Path: "x", Responses: []api.MockResponse{{Status: 200}}},
		"bad condition":   {Path: "/x", Conditions: rules.Conditions{Expression: "1 +"}, Responses: []api.MockResponse{{Status: 200}}},
		"bad header name": {Path: "/x", Responses: []api.MockResponse{{Status: 200, Headers: map[string]string{"bad name": "v"}}}},
	} {
		if err := ValidateRule(r); err == nil {
			t.Errorf("%s: must be rejected", name)
		}
	}
}

const petstore = `
openapi: 3.1.0
info: {title: Pets, version: "1"}
paths:
  /pets:
    get:
      operationId: listPets
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema:
                type: array
                items: {$ref: '#/components/schemas/Pet'}
    post:
      summary: Create a pet
      responses:
        "201":
          description: created
          content:
            application/json:
              example: {id: 7, name: Rex}
  /pets/{petId}:
    get:
      responses:
        "404": {description: missing}
        default:
          description: a pet
          content:
            application/json:
              schema: {$ref: '#/components/schemas/Pet'}
    delete:
      responses:
        "204": {description: gone}
  /external:
    get:
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema: {$ref: 'https://evil.example/schema.json'}
components:
  schemas:
    Pet:
      type: object
      properties:
        id: {type: integer}
        name: {type: string, example: Bella}
        born: {type: string, format: date}
        tags: {type: array, items: {type: string, enum: [good, loud]}}
        owner: {$ref: '#/components/schemas/Owner'}
    Owner:
      type: [object, "null"]
      properties:
        email: {type: string, format: email}
        pets: {type: array, items: {$ref: '#/components/schemas/Pet'}}
`

func TestImportOpenAPI(t *testing.T) {
	imported, warnings, err := ImportOpenAPI(petstore)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]api.MockRule{}
	for _, r := range imported {
		byKey[r.Method+" "+r.Path] = r
		if err := ValidateRule(r); err != nil {
			t.Errorf("imported rule %s %s is invalid: %v", r.Method, r.Path, err)
		}
	}
	if len(imported) != 5 {
		t.Fatalf("want 5 rules, got %d", len(imported))
	}
	list := byKey["GET /pets"]
	if list.Name != "listPets" || list.Responses[0].Status != 200 {
		t.Fatalf("list rule: %+v", list)
	}
	raw, _ := json.Marshal(list.Responses[0].JSON)
	var pets []map[string]any
	if err := json.Unmarshal(raw, &pets); err != nil || len(pets) != 1 || pets[0]["name"] != "Bella" || pets[0]["born"] != "2025-01-01" {
		t.Fatalf("generated sample: %s", raw)
	}
	if tags := pets[0]["tags"].([]any); tags[0] != "good" {
		t.Fatalf("enum sample: %v", tags)
	}
	if create := byKey["POST /pets"]; create.Responses[0].Status != 201 || create.Name != "Create a pet" {
		t.Fatalf("create rule: %+v", create)
	}
	if get := byKey["GET /pets/{petId}"]; get.Responses[0].Status != 200 || get.Responses[0].JSON == nil {
		t.Fatalf("default response should be used when there is no 2xx: %+v", get.Responses[0])
	}
	if del := byKey["DELETE /pets/{petId}"]; del.Responses[0].Status != 204 || del.Responses[0].JSON != nil {
		t.Fatalf("delete rule: %+v", del.Responses[0])
	}
	found := false
	for _, w := range warnings {
		if w == "external reference https://evil.example/schema.json was not resolved" {
			found = true
		}
	}
	if !found {
		t.Fatalf("external references must be reported, not fetched: %v", warnings)
	}
	// Recursive schemas terminate (Pet -> Owner -> Pet ...).
	for _, bad := range []string{"", "{}", `{"swagger":"2.0","paths":{}}`, `{"openapi":"3.0.0"}`, "not: [valid"} {
		if _, _, err := ImportOpenAPI(bad); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}
