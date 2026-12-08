package integration

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestPortabilityRegistration(t *testing.T) {
	t.Run("export_writers", func(t *testing.T) {
		checkInventory(t, configurationKinds, discoverProduct(t).kinds, "mock_rule")
	})
	t.Run("configuration_stream", func(t *testing.T) {
		f := newFixture(t, testutil.Options{})
		const secret = "fixture-private-export-value"
		ep, _ := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"}, "secret": secret})
		sink := newSink(t)
		dest := f.destination("Receiver", sink.URL, map[string]any{"auth": map[string]string{"type": "bearer", "token": secret}})
		route := f.route(ep, []string{dest}, nil)
		mock := f.c.Post("/mocks", map[string]string{"name": "Catalog"}).Want(201).Str("id")
		rule := f.c.Post("/mocks/"+mock+"/rules", map[string]any{
			"name": "Catalog lookup", "method": "GET", "path": "/catalog/{id}",
			"responses": []map[string]any{{"status": 203, "body": "catalog-item"}},
		}).Want(201).Str("id")
		tc := f.c.Post("/test-cases", map[string]any{
			"name": "Read the catalog", "target": map[string]string{"type": "mock", "id": mock},
			"request":    map[string]string{"method": "GET", "path": "/catalog/one"},
			"assertions": []map[string]string{{"type": "status", "value": "203"}},
		}).Want(201).Str("id")

		viewer := invite(t, f.env, f.c, "reader@example.com", "viewer")
		viewer.Get("/export?type=configuration").Want(403)
		viewer.Post("/destinations/"+dest+"/test", map[string]any{}).Want(403)
		if sink.Count() != 0 {
			t.Fatal("denied destination test reached the receiver")
		}

		tunnel := f.c.Post("/tunnels", map[string]string{"name": "Export tunnel"}).Want(201).Str("id")
		binding := tunnelBinding(f, tunnel, "Mirror", "mirror", ep, "http://127.0.0.1:8080/inventory")

		want := map[string]string{"endpoint": ep, "destination": dest, "route": route, "mock": mock, "mock_rule": rule, "test_case": tc, "named_tunnel": tunnel, "tunnel_binding": binding.ID}
		rawExport := f.c.Get("/export?type=configuration").Want(200).Raw
		if bytes.Contains(rawExport, []byte(secret)) {
			t.Fatal("secret present in configuration export")
		}
		lines := bytes.Split(bytes.TrimSpace(rawExport), []byte{'\n'})
		var kinds []string
		var restoredRule api.MockRuleInput
		for i, line := range lines {
			var record struct {
				Kind     string
				Data     json.RawMessage
				Count    int
				Complete bool
			}
			if err := json.Unmarshal(line, &record); err != nil {
				t.Fatal(err)
			}
			if i == len(lines)-1 {
				if record.Kind != "end" || !record.Complete || record.Count != len(kinds) {
					t.Fatal("incomplete configuration stream")
				}
				break
			}
			var resource struct{ ID string }
			if err := json.Unmarshal(record.Data, &resource); err != nil {
				t.Fatal(err)
			}
			if resource.ID == "" || resource.ID != want[record.Kind] {
				t.Fatalf("unexpected exported %q resource", record.Kind)
			}
			kinds = append(kinds, record.Kind)
			if record.Kind == "mock_rule" {
				if err := json.Unmarshal(record.Data, &restoredRule); err != nil {
					t.Fatal(err)
				}
			}
		}
		checkInventory(t, configurationKinds, kinds, "test_case")

		// Replay the exported configuration through the public create operation
		// in a different workspace, then observe the restored receiver.
		f.c.Workspace = f.c.Post("/workspaces", map[string]string{"name": "Restore"}).Want(201).Str("id")
		m := f.c.Post("/mocks", map[string]string{"name": "Restored catalog"}).Want(201)
		f.c.Post("/mocks/"+m.Str("id")+"/rules", restoredRule).Want(201)
		response, body := raw(t, "GET", m.Str("url")+"/catalog/two", nil, nil)
		if response.StatusCode != 203 || string(body) != "catalog-item" {
			t.Fatal("restored mock rule did not serve its configured response")
		}
	})
}
