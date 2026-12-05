package integration

import (
	"encoding/json"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAgentContextAndDiagnosis(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, url := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"private"}}})
	s := newSink(t)
	s.setHandler(func(int, received) (int, string, time.Duration) { return 401, "no", 0 })
	dest := f.destination("auth", s.URL, nil)
	f.route(ep, []string{dest}, nil)
	_, id := send(t, url+"?token=fixture-secret", `{"private":"fixture-secret","other":"`+strings.Repeat("x", 8000)+`"}`, map[string]string{"Authorization": "fixture-secret"})
	d := f.waitDeliveries("&event_id="+id, "dead", 1, 6*time.Second)[0]["id"].(string)
	t.Run("context", func(t *testing.T) {
		r := f.c.Get("/events/" + id + "/context").Want(200)
		if strings.Contains(string(r.Raw), "fixture-secret") || len(r.Raw) > 12000 || r.Map()["truncated"] != true || len(r.Map()["matching_route_ids"].([]any)) != 1 {
			t.Fatal("context is not bounded, redacted or linked to its route")
		}
		token := f.c.Post("/tokens", map[string]any{"name": "only events", "scopes": []string{"events:read"}}).Want(201).Str("secret")
		r = f.c.WithToken(token).Get("/events/" + id + "/context").Want(200)
		if len(r.Map()["deliveries"].([]any)) != 0 || len(r.Map()["omitted"].([]any)) != 2 {
			t.Fatal("context ignored section permissions")
		}
	})
	t.Run("diagnosis", func(t *testing.T) {
		r := f.c.Get("/deliveries/" + d + "/diagnosis").Want(200)
		if r.Str("classification") != "auth_rejected" || len(r.Map()["attempts"].([]any)) != 1 || len(r.Map()["next_actions"].([]any)) < 1 {
			t.Fatal("missing diagnosis evidence or next action")
		}
	})
	t.Run("CLI", func(t *testing.T) {
		token := f.c.Post("/tokens", map[string]any{"name": "agent cli", "scopes": []string{"*"}}).Want(201).Str("secret")
		cs := mcpSession(t, f.env.BaseURL, token)
		diag, text, bad := callTool(t, cs, "diagnose_delivery", map[string]any{"delivery_id": d})
		if bad || diag["classification"] != "auth_rejected" {
			t.Fatalf("MCP diagnosis: %s", text)
		}
		r := &cliRunner{t: t, config: filepath.Join(t.TempDir(), "config.json")}
		r.ok("login", "--url", f.env.BaseURL, "--token", token)
		for _, args := range [][]string{{"explain", d}, {"permissions"}, {"wait", "delivery", d, "--seconds", "0"}} {
			var v map[string]any
			r.jsonOut(&v, args...)
			if len(v) == 0 {
				t.Fatal(args)
			}
		}
		code, _, stderr := r.run("wait", "event", "--after", id, "--seconds", "0", "-o", "json")
		if code != 6 || !json.Valid([]byte(stderr)) {
			t.Fatalf("wait timeout: %d %s", code, stderr)
		}
	})
}
