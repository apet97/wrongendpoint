package httpapi

import (
	"encoding/json"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestProblemContractRejectsUnknownCode(t *testing.T) {
	raw, err := Spec(true)
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct{ Schemas map[string]map[string]any }
	}
	if err = json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	code := spec.Components.Schemas["Error"]["properties"].(map[string]any)["code"]
	c := jsonschema.NewCompiler()
	const loc = "https://example.invalid/problem-code.json"
	if err = c.AddResource(loc, code); err != nil {
		t.Fatal(err)
	}
	schema, err := c.Compile(loc)
	if err != nil {
		t.Fatal(err)
	}
	if err = schema.Validate("not_found"); err != nil {
		t.Fatal(err)
	}
	if err = schema.Validate("undocumented_example"); err == nil {
		t.Fatal("schema accepted an undocumented problem code")
	}
}
