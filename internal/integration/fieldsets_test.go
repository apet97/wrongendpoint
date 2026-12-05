package integration

import (
	"github.com/apet97/wrongendpoint/internal/testutil"
	"strings"
	"testing"
)

func TestSparseFieldsetsOnlyReturnSelectedDisplayFields(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, url := f.endpoint(nil)
	d := f.destination("sparse", newSink(t).URL, nil)
	f.route(ep, []string{d}, nil)
	_, _ = send(t, url+"?token=fixture-secret", `{}`, nil)
	f.c.Post("/test-cases", map[string]any{"name": "sparse", "target": map[string]any{"type": "endpoint", "id": ep}, "request": map[string]any{"method": "GET"}, "assertions": []any{map[string]any{"type": "status", "value": "200"}}}).Want(201)
	for _, p := range []string{"events", "deliveries", "destinations", "test-cases"} {
		r := f.c.Get("/" + p + "?fields=id").Want(200)
		if !strings.Contains(r.Header.Get("Content-Type"), "sparse+json") || len(r.Items()) != 1 || len(r.Items()[0]) != 1 || r.Items()[0]["id"] == nil {
			t.Errorf("%s did not return only id", p)
		}
		f.c.Get("/" + p + "?fields=credentials_not_a_field").Want(400)
	}
	r := f.c.Get("/events?fields=query").Want(200)
	if strings.Contains(string(r.Raw), "fixture-secret") || !strings.Contains(string(r.Raw), "REDACTED") {
		t.Fatal("sparse projection must apply after redaction")
	}
}
