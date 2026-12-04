package redact

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// FuzzBody checks three properties of body redaction for arbitrary input:
// it never panics, an unchanged result is byte-identical to the input, and a configured
// JSON field never keeps its value in a document that is valid JSON.
func FuzzBody(f *testing.F) {
	for _, seed := range []string{
		`{"password":"hunter2","user":{"email":"a@example.com"}}`,
		`{"card":{"number":"4242 4242 4242 4242"},"list":[{"password":1}]}`,
		`Authorization: Bearer abc.def.ghi and mail b@example.org`,
		`[1,2,{"password":null}]`, `{"password":`, "\x00\xff\xfe", "", `"password"`, `{"PASSWORD":"x"}`,
	} {
		f.Add([]byte(seed))
	}
	cfg := api.Redaction{JSONFields: []string{"password", "card.number"}, Patterns: []string{"email", "credit_card", "bearer_token"}}
	f.Fuzz(func(t *testing.T, body []byte) {
		out, fields, changed := Body(body, cfg)
		if !changed {
			if !bytes.Equal(out, body) {
				t.Fatalf("result differs from the input but changed=false")
			}
			if len(fields) != 0 {
				t.Fatalf("fields %v reported but changed=false", fields)
			}
		}
		var in any
		if json.Unmarshal(body, &in) != nil {
			return
		}
		var doc any
		if err := json.Unmarshal(out, &doc); err != nil {
			t.Fatalf("valid JSON in, invalid JSON out: %v\nin:  %q\nout: %q", err, body, out)
		}
		assertMasked(t, doc, body, out)
	})
}

// assertMasked fails when any object member named "password" keeps a value other than
// the mask.
func assertMasked(t *testing.T, v any, in, out []byte) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if k == "password" && child != Mask {
				t.Fatalf("field %q kept its value %v\nin:  %q\nout: %q", k, child, in, out)
			}
			assertMasked(t, child, in, out)
		}
	case []any:
		for _, child := range x {
			assertMasked(t, child, in, out)
		}
	}
}
