package integration

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestDestinationURLChangeRequiresAuthForNewOrigin(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sinkA := newSink(t)
	sinkB := newSink(t)
	epID, epURL := f.endpoint(nil)

	dest := f.destination("with-creds", sinkA.URL+"/hook", map[string]any{"auth": map[string]any{"type": "bearer", "token": "credential-token-1"}})
	f.route(epID, []string{dest}, nil)

	r := f.c.Patch("/destinations/"+dest, map[string]any{"url": sinkB.URL + "/hook"}).Want(422)
	if r.Code() != "auth_required_for_new_origin" {
		t.Fatalf("origin change without auth: code %q, want auth_required_for_new_origin", r.Code())
	}

	f.c.Patch("/destinations/"+dest, map[string]any{"url": sinkA.URL + "/moved"}).Want(200)
	send(t, epURL, `{"n":1}`, nil)
	f.waitDeliveries("&destination_id="+dest, "succeeded", 1, 10*time.Second)
	reqs := sinkA.Requests()
	if len(reqs) == 0 || reqs[len(reqs)-1].Header.Get("Authorization") != "Bearer credential-token-1" {
		t.Fatal("a path-only change must keep the credentials")
	}
	if got := reqs[len(reqs)-1].Path; !strings.HasPrefix(got, "/moved") {
		t.Fatalf("delivery went to %q, want the new path", got)
	}

	member := invite(t, f.env, f.c, "member@example.com", "member")
	if r := member.Patch("/destinations/"+dest, map[string]any{"url": sinkB.URL + "/hook", "keep_auth": true}); r.Status != 403 {
		t.Fatalf("keep_auth as member: status %d, want 403", r.Status)
	}

	f.c.Patch("/destinations/"+dest, map[string]any{"url": sinkB.URL + "/kept", "keep_auth": true}).Want(200)
	send(t, epURL, `{"n":2}`, nil)
	f.waitDeliveries("&destination_id="+dest, "succeeded", 2, 10*time.Second)
	reqs = sinkB.Requests()
	if len(reqs) == 0 || reqs[len(reqs)-1].Header.Get("Authorization") != "Bearer credential-token-1" {
		t.Fatal("keep_auth must keep the credentials for the new origin")
	}

	audited := false
	for _, e := range f.c.Get("/audit-log?action=destination.update&limit=50").Want(200).Items() {
		d, _ := e["detail"].(map[string]any)
		if d != nil && d["kept_auth_old_host"] != nil && d["kept_auth_new_host"] != nil {
			audited = true
		}
	}
	if !audited {
		t.Fatal("keep_auth must be audited with the old and the new host")
	}

	f.c.Patch("/destinations/"+dest, map[string]any{"url": sinkA.URL + "/cleared", "auth": map[string]any{"type": "none"}}).Want(200)
	send(t, epURL, `{"n":3}`, nil)
	f.waitDeliveries("&destination_id="+dest, "succeeded", 3, 10*time.Second)
	reqs = sinkA.Requests()
	if got := reqs[len(reqs)-1].Header.Get("Authorization"); got != "" {
		t.Fatalf("auth type none must clear the credentials, got Authorization %q", got)
	}

	plain := f.destination("no-creds", sinkA.URL+"/plain", nil)
	if r := f.c.Patch("/destinations/"+plain, map[string]any{"url": sinkB.URL + "/plain"}).Want(422); r.Code() != "auth_required_for_new_origin" {
		t.Fatal(r.Code())
	}
	f.c.Patch("/destinations/"+plain, map[string]any{"url": sinkB.URL + "/plain", "auth": map[string]any{"type": "none"}}).Want(200)
}

func TestTestCaseCredentialHeadersAreEncrypted(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	owner := f.c
	viewer := invite(t, f.env, owner, "viewer-tc@example.com", "viewer")
	sink := newSink(t)
	epID, epURL := f.endpoint(map[string]any{"redaction": map[string]any{"headers": []string{"X-Customer-Key"}, "json_fields": []string{"card"}}})
	destID := f.destination("d", sink.URL+"/hook", nil)

	tc := owner.Post("/test-cases", map[string]any{"name": "with credentials", "target": map[string]any{"type": "destination", "id": destID},
		"request": map[string]any{"method": "POST", "path": "/", "headers": []map[string]any{
			{"name": "Authorization", "value": "Bearer TC-SEKRET-1"}, {"name": "X-Keep", "value": "plain"}},
			"body": `{"card":"4111","n":1}`},
		"assertions": []map[string]any{{"type": "status", "op": "equals", "value": "2xx"}}}).Want(201)
	tcID := tc.Str("id")
	if strings.Contains(string(tc.Raw), "TC-SEKRET-1") {
		t.Fatalf("the create response returns the credential in clear text: %.400s", tc.Raw)
	}

	var stored string
	if err := f.env.App.Pool.QueryRow(context.Background(), `SELECT request::text FROM test_cases WHERE id = $1`, tcID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "TC-SEKRET-1") {
		t.Fatalf("the credential header is stored in clear text: %.400s", stored)
	}

	got := viewer.Get("/test-cases/" + tcID).Want(200)
	if strings.Contains(string(got.Raw), "TC-SEKRET-1") || !strings.Contains(string(got.Raw), `"sensitive":true`) {
		t.Fatalf("the credential must be masked with sensitive true: %.400s", got.Raw)
	}
	if r := viewer.Get("/test-cases/" + tcID + "?reveal=true"); r.Status != 403 || r.Code() != "reveal_not_permitted" {
		t.Fatalf("reveal as viewer: status %d code %q", r.Status, r.Code())
	}
	revealed := owner.Get("/test-cases/" + tcID + "?reveal=true").Want(200)
	if !strings.Contains(string(revealed.Raw), "TC-SEKRET-1") {
		t.Fatalf("reveal must return the stored value: %.400s", revealed.Raw)
	}
	audited := false
	for _, e := range owner.Get("/audit-log?action=test_case.reveal").Want(200).Items() {
		if e["target_id"] == tcID {
			audited = true
		}
	}
	if !audited {
		t.Fatal("reveal must be audited")
	}

	owner.Post("/test-cases/"+tcID+"/run", map[string]any{}).Want(200)
	reqs := sink.Requests()
	if len(reqs) == 0 || reqs[len(reqs)-1].Header.Get("Authorization") != "Bearer TC-SEKRET-1" {
		t.Fatal("the server must decrypt the credential header when it runs the test")
	}

	owner.Patch("/test-cases/"+tcID, map[string]any{"request": map[string]any{"method": "POST", "path": "/", "headers": []map[string]any{
		{"name": "Authorization", "value": "••••••••", "sensitive": true}, {"name": "X-Keep", "value": "plain"}},
		"body": `{"card":"4111","n":2}`}}).Want(200)
	owner.Post("/test-cases/"+tcID+"/run", map[string]any{}).Want(200)
	reqs = sink.Requests()
	if reqs[len(reqs)-1].Header.Get("Authorization") != "Bearer TC-SEKRET-1" {
		t.Fatal("a masked value in a patch must keep the stored credential")
	}

	owner.Patch("/test-cases/"+tcID, map[string]any{"request": map[string]any{"method": "POST", "path": "/", "headers": []map[string]any{
		{"name": "Authorization", "value": "Bearer TC-SEKRET-2"}},
		"body": `{"card":"4111","n":3}`}}).Want(200)
	owner.Post("/test-cases/"+tcID+"/run", map[string]any{}).Want(200)
	reqs = sink.Requests()
	if reqs[len(reqs)-1].Header.Get("Authorization") != "Bearer TC-SEKRET-2" {
		t.Fatal("a new value in a patch must replace the stored credential")
	}

	_, eventID := send(t, epURL, `{"card":"EV-SEKRET-CARD","n":1}`, map[string]string{"Authorization": "Bearer EV-SEKRET-AUTH", "X-Customer-Key": "EV-SEKRET-KEY"})
	ev := owner.Post("/events/"+eventID+"/test-case", map[string]any{"name": "from event", "include_sensitive_headers": true}).Want(201)
	evID := ev.Str("id")
	for _, s := range []string{"EV-SEKRET-AUTH", "EV-SEKRET-KEY"} {
		if strings.Contains(string(ev.Raw), s) {
			t.Fatalf("from-event response contains %s in clear text", s)
		}
	}
	if err := f.env.App.Pool.QueryRow(context.Background(), `SELECT request::text FROM test_cases WHERE id = $1`, evID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"EV-SEKRET-AUTH", "EV-SEKRET-KEY"} {
		if strings.Contains(stored, s) {
			t.Fatalf("from-event row stores %s in clear text", s)
		}
	}
	body := viewer.Get("/test-cases/" + evID).Want(200)
	if strings.Contains(string(body.Raw), "EV-SEKRET-CARD") {
		t.Fatalf("the body shown to a viewer must have the endpoint's body redaction applied: %.400s", body.Raw)
	}
	if !strings.Contains(string(body.Raw), `"body_redacted":true`) {
		t.Fatalf("body_redacted must be set: %.400s", body.Raw)
	}
	if r := owner.Get("/test-cases/" + evID + "?reveal=true").Want(200); !strings.Contains(string(r.Raw), "EV-SEKRET-CARD") || !strings.Contains(string(r.Raw), "EV-SEKRET-AUTH") {
		t.Fatalf("reveal must return the original body and headers: %.400s", r.Raw)
	}
	_ = epID
}

func TestSavedRequestDisplayIsConsistentAcrossResponses(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, url := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"private"}}})
	d := f.destination("target", newSink(t).URL, nil)
	_, id := send(t, url, `{"private":"original-body"}`, nil)
	tc := f.c.Post("/events/"+id+"/test-case", map[string]any{"target": map[string]any{"type": "destination", "id": d}}).Want(201)
	path := "/test-cases/" + tc.Str("id")
	for label, r := range map[string][]byte{"create from capture": tc.Raw, "detail": f.c.Get(path).Want(200).Raw, "configuration export": f.c.Get("/export?type=configuration").Want(200).Raw} {
		if strings.Contains(string(r), "original-body") {
			t.Errorf("%s returned the private body", label)
		}
	}
	direct := f.c.Post("/test-cases", map[string]any{"name": "direct", "target": map[string]any{"type": "endpoint", "id": ep}, "request": map[string]any{"method": "POST", "path": "/", "body": `{"private":"original-body"}`, "query": "token=original-query"}, "assertions": []map[string]any{{"type": "status", "op": "equals", "value": "2xx"}}}).Want(201)
	if strings.Contains(string(direct.Raw), "original-") {
		t.Error("direct create returned unmasked values")
	}
	var rep api.TestCase
	if err := json.Unmarshal(direct.Raw, &rep); err != nil {
		t.Fatal(err)
	}
	rep.Request.Path = "/new"
	f.c.Patch("/test-cases/"+rep.ID, map[string]any{"request": rep.Request}).Want(200)
	revealed := f.c.Get("/test-cases/" + rep.ID + "?reveal=true").Want(200)
	if !strings.Contains(string(revealed.Raw), "original-body") || !strings.Contains(string(revealed.Raw), "original-query") {
		t.Error("editing the masked representation destroyed originals")
	}
	f.c.Delete("/endpoints/" + ep).Want(204)
	if strings.Contains(string(f.c.Get(path).Want(200).Raw), "original-body") {
		t.Error("missing source policy disclosed the original")
	}
}

func TestTestCaseSensitiveHeaderBackfill(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ctx := context.Background()
	st, pool, ws := f.env.App.Store, f.env.App.Pool, f.c.Workspace
	id := ids.New()
	if _, err := pool.Exec(ctx, `INSERT INTO test_cases (id, workspace_id, name, target, request, assertions)
		VALUES ($1, $2, 'legacy', '{"type":"url","url":"http://localhost:1/"}',
		'{"method":"POST","path":"/","headers":[{"name":"Authorization","value":"LEGACY-SEKRET"},{"name":"X-Keep","value":"plain"}]}', '[]')`, id, ws); err != nil {
		t.Fatal(err)
	}
	ep, _ := f.endpoint(map[string]any{"redaction": map[string]any{"headers": []string{"X-Customer-Key"}}})
	if _, err := pool.Exec(ctx, `UPDATE test_cases SET target=jsonb_build_object('type','endpoint','id',$2::text), request=jsonb_set(request,'{headers}',(request->'headers') || '[{"name":"x-customer-key","value":"CUSTOM-LEGACY"}]'::jsonb) WHERE id=$1`, id, ep); err != nil {
		t.Fatal(err)
	}
	n, err := st.MigrateTestCaseSensitiveHeaders(ctx, delivery.IsSensitiveHeader)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("backfill converted %d rows, want 1", n)
	}
	var stored string
	if err := pool.QueryRow(ctx, `SELECT request::text FROM test_cases WHERE id = $1`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "LEGACY-SEKRET") || strings.Contains(stored, "CUSTOM-LEGACY") || !strings.Contains(stored, "plain") {
		t.Fatalf("backfill result: %s", stored)
	}
	headers, err := st.TestCaseSensitiveHeaders(ctx, ws, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(headers) != 2 || headers[0].Value != "LEGACY-SEKRET" || headers[1].Value != "CUSTOM-LEGACY" {
		t.Fatalf("sealed headers: %+v", headers)
	}
	if n, err = st.MigrateTestCaseSensitiveHeaders(ctx, delivery.IsSensitiveHeader); err != nil || n != 0 {
		t.Fatalf("backfill must be idempotent: n=%d err=%v", n, err)
	}
}

func TestCancelDuringFlightDoesNotFreeTheConcurrencySlot(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	sink.setHandler(func(n int, r received) (int, string, time.Duration) {
		if n == 1 {
			return 200, `{"ok":true}`, 1500 * time.Millisecond
		}
		return 200, `{"ok":true}`, 0
	})
	epID, epURL := f.endpoint(nil)
	dest := f.destination("slow", sink.URL, map[string]any{"max_concurrency": 1, "timeout_ms": 5000})
	f.route(epID, []string{dest}, nil)

	send(t, epURL, `{"n":1}`, nil)
	testutil.Eventually(t, 10*time.Second, "attempt 1 to reach the destination", func() bool { return sink.Count() >= 1 })
	running := f.waitDeliveries("&destination_id="+dest, "running", 1, 5*time.Second)
	send(t, epURL, `{"n":2}`, nil)

	f.c.Post("/deliveries/"+running[0]["id"].(string)+"/cancel", nil).Want(200)
	f.waitDeliveries("&destination_id="+dest, "succeeded", 1, 15*time.Second)
	if got := sink.maxInFlight.Load(); got != 1 {
		t.Fatalf("the destination saw %d concurrent requests; a cancel must not free the slot while the request is in flight", got)
	}
}

func makeLatestEventUnreadable(t *testing.T, f *fixture) {
	t.Helper()
	tag, err := f.env.App.Pool.Exec(t.Context(), `UPDATE events SET headers = '{}'::jsonb WHERE id = (SELECT id FROM events ORDER BY id DESC LIMIT 1)`)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("prepare unreadable event: %s, %v", tag, err)
	}
}

func TestExportEndMarker(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, epURL := f.endpoint(nil)
	const n = 150
	for i := 0; i < n; i++ {
		send(t, epURL, `{"n":`+strconv.Itoa(i)+`}`, nil)
	}

	lines := strings.Split(strings.TrimSpace(string(f.c.Get("/export?type=events").Want(200).Raw)), "\n")
	last := lines[len(lines)-1]
	var end struct {
		Kind     string `json:"kind"`
		Complete bool   `json:"complete"`
		Count    int    `json:"count"`
	}
	if err := json.Unmarshal([]byte(last), &end); err != nil || end.Kind != "end" || !end.Complete || end.Count != n || len(lines) != n+1 {
		t.Fatalf("last line must be a complete end marker with count %d, got %q (%d lines, err %v)", n, last, len(lines), err)
	}

	makeLatestEventUnreadable(t, f)
	lines = strings.Split(strings.TrimSpace(string(f.c.Get("/export?type=events").Want(200).Raw)), "\n")
	if len(lines) != 102 {
		t.Fatalf("expected data, an error line and an end line, got %d lines", len(lines))
	}
	var errLine struct {
		Kind string `json:"kind"`
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-2]), &errLine); err != nil || errLine.Kind != "error" || errLine.Code != "export_failed" {
		t.Fatalf("the second to last line must be the error marker, got %q", lines[len(lines)-2])
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &end); err != nil || end.Kind != "end" || end.Complete || end.Count != len(lines)-2 {
		t.Fatalf("after a failure the end line must report complete false and the emitted count, got %q", lines[len(lines)-1])
	}
}
