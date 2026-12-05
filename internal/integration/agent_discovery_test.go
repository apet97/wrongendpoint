package integration

import (
	"encoding/json"

	"github.com/apet97/wrongendpoint/internal/testutil"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAgentDiscoveryUsesEffectivePermissions(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	token := f.c.Post("/tokens", map[string]any{"name": "events only", "scopes": []string{"events:read"}}).Want(201).Str("secret")
	c := f.c.WithToken(token)
	resp := c.Get("/me/permissions").Want(200)
	var p struct {
		Role   string
		Scopes []string
		Ops    []string `json:"operation_ids"`
	}
	if err := json.Unmarshal(resp.Raw, &p); err != nil {
		t.Fatal(err)
	}
	if p.Role != "owner" || !slices.Equal(p.Scopes, []string{"events:read"}) || !slices.Contains(p.Ops, "list-events") || slices.Contains(p.Ops, "create-destination") || slices.Contains(p.Ops, "create-workspace") {
		t.Fatalf("wrong permissions: %+v", p)
	}
	denied := c.Get("/destinations").Want(403)
	if denied.Str("hint") == "" || !strings.HasPrefix(denied.Str("docs_url"), "/") {
		t.Fatal("problem lacks actionable documentation")
	}
}
func TestAgentGuideMatchesServedContract(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	read := func(p string) []byte {
		r, e := http.Get(f.env.BaseURL + p)
		if e != nil {
			t.Fatal(e)
		}
		defer r.Body.Close()
		b, e := io.ReadAll(r.Body)
		if e != nil || r.StatusCode != 200 {
			t.Fatalf("%s: %d %v", p, r.StatusCode, e)
		}
		return b
	}
	guide := string(read("/llms.txt"))
	if !strings.Contains(guide, "GET /me/permissions (get-permissions)") {
		t.Fatal("missing generated operation guide")
	}
	compact := read("/api/v1/openapi.json?compact=true")
	var doc map[string]any
	if e := json.Unmarshal(compact, &doc); e != nil {
		t.Fatal(e)
	}
	if doc["paths"] == nil || doc["components"] != nil || strings.Contains(string(compact), `"requestBody"`) {
		t.Fatal("compact document must contain operation summaries and parameters only")
	}
}
func TestAgentLongPollWaitsForMatchingEventAndFinalDelivery(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	ep, url := f.endpoint(nil)
	dest := f.destination("wait", newSink(t).URL, nil)
	f.route(ep, []string{dest}, nil)
	_, first := send(t, url, `{}`, nil)
	ch := make(chan string, 1)
	go func() { time.Sleep(150 * time.Millisecond); _, id := send(t, url, `{}`, nil); ch <- id }()
	r := f.c.Get("/events?after=" + first + "&wait=3&endpoint_id=" + ep).Want(200)
	id := <-ch
	if items := r.Items(); len(items) != 1 || items[0]["id"] != id {
		t.Fatal("poll did not return the new matching event")
	}
	d := f.deliveries("&event_id=" + first)[0]["id"].(string)
	go func() { time.Sleep(150 * time.Millisecond); f.c.Post("/deliveries/"+d+"/cancel", nil).Want(200) }()
	if s := f.c.Get("/deliveries/" + d + "?wait_for=final&wait=3").Want(200).Str("status"); s != "cancelled" {
		t.Fatalf("premature return: %s", s)
	}
	start := time.Now()
	if n := len(f.c.Get("/events?after=" + id + "&wait=1").Want(200).Items()); n != 0 || time.Since(start) < 900*time.Millisecond {
		t.Fatal("event timeout should return an empty page after waiting")
	}
	f.c.Get("/events?wait=61").Want(422)
}
