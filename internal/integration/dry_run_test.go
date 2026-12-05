package integration

import (
	"context"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/client"
	"strings"
	"testing"
)

func TestDryRunValidatesWithoutWriting(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, _ := f.endpoint(nil)
	sink := newSink(t)
	dest := f.destination("existing", sink.URL, nil)
	base := map[string]map[string]any{"endpoints": {"name": "preview"}, "mocks": {"name": "preview"}, "destinations": {"name": "preview", "url": sink.URL}, "routes": {"name": "preview", "endpoint_id": ep, "destination_ids": []string{dest}}}
	request := func(method, path string, body any, headers map[string]string) *testutil.Resp {
		c := *f.c
		c.Headers = headers
		return c.Do(method, path, body)
	}
	ctx := context.Background()
	counts := func() (total int) {
		if e := f.env.App.Pool.QueryRow(ctx, `select (select count(*) from endpoints)+(select count(*) from mocks)+(select count(*) from routes)+(select count(*) from destinations)+(select count(*) from audit_log)+(select count(*) from idempotency_keys)`).Scan(&total); e != nil {
			t.Fatal(e)
		}
		return
	}
	for _, kind := range []string{"endpoints", "mocks", "destinations", "routes"} {
		body := base[kind]
		before := counts()
		path := "/" + kind
		r := request("POST", path+"?dry_run=true", body, map[string]string{"Idempotency-Key": "preview-" + kind}).Want(200)
		if r.Map()["valid"] != true || counts() != before {
			t.Fatalf("%s preview was not read-only", kind)
		}
		expected := float64(0)
		if kind == "routes" || kind == "destinations" {
			expected = 1
		}
		if r.Map()["checked_destinations"] != expected {
			t.Fatalf("wrong validation report for %s", kind)
		}
		id := request("POST", path, body, map[string]string{"Idempotency-Key": "preview-" + kind}).Want(201).Str("id")
		detail := path + "/" + id
		tag := f.c.Get(detail).Want(200).Header.Get("ETag")
		before = counts()
		request("PATCH", detail+"?dry_run=true", map[string]any{"name": "changed"}, map[string]string{"If-Match": tag}).Want(200)
		if counts() != before || f.c.Get(detail).Want(200).Header.Get("ETag") != tag {
			t.Fatalf("%s preview changed representation", kind)
		}
		request("PATCH", detail+"?dry_run=true", map[string]any{"name": "changed"}, map[string]string{"If-Match": `"stale"`}).Want(412)
	}
	f.c.Post("/destinations?dry_run=true", map[string]any{"name": "bad", "url": "file:///tmp/invalid"}).Want(422)
	token := f.c.Post("/tokens", map[string]any{"name": "agent", "scopes": []string{"endpoints:write", "destinations:read"}}).Want(201).Str("secret")
	agent := client.New(f.env.BaseURL, token)
	guide, e := agent.AgentGuide(ctx)
	if e != nil || !strings.Contains(guide, "GET /me/permissions") {
		t.Fatalf("guide: %v", e)
	}
	preview, e := agent.DryRun(ctx, "endpoints", "", map[string]any{"name": "client preview"})
	if e != nil || !preview.Valid {
		t.Fatalf("Go client dry run: %+v %v", preview, e)
	}
	page, e := agent.SelectFields(ctx, "destinations", []string{"id"}, nil)
	if e != nil || len(page.Items) != 2 || len(page.Items[0]) != 1 {
		t.Fatalf("Go client projection: %+v %v", page, e)
	}
	if _, e = agent.DryRun(ctx, "destinations", "", map[string]any{"name": "forbidden", "url": sink.URL}); e == nil {
		t.Fatal("read scope authorized a mutation preview")
	}
	if sink.Count() != 0 {
		t.Fatal("validation sent an HTTP request")
	}
}
