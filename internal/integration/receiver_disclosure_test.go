package integration

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestDestinationTestDisclosureIgnoresOmittedResponseHeaders(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Request-Id", "receiver-private-correlation")
		w.Header().Set("X-Wrongendpoint-Event-Id", "omitted-receiver-value")
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	}))
	defer sink.Close()
	d := f.destination("receiver returning correlations", sink.URL, nil)
	r := f.c.Post("/destinations/"+d+"/test", nil).Want(200)
	if r.Map()["status"] != float64(http.StatusOK) || !bytes.Contains(r.Raw, []byte("accepted")) ||
		bytes.Contains(r.Raw, []byte("receiver-private-correlation")) || bytes.Contains(r.Raw, []byte("omitted-receiver-value")) {
		t.Fatal("discarded response headers changed the public result or escaped the projection")
	}
}

func TestLegacyAttemptDisclosureAfterCredentialRemoval(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	const credential = "legacy-receiver-credential"
	d := f.destination("historical receiver", sink.URL, map[string]any{"auth": map[string]string{"type": "bearer", "token": credential}})
	ep, capture := f.endpoint(nil)
	f.route(ep, []string{d}, nil)
	_, ev := send(t, capture, `{}`, nil)
	delivery := f.waitDeliveries("&event_id="+ev, "succeeded", 1, 10*time.Second)[0]["id"].(string)
	detail := "/deliveries/" + delivery
	attempt := f.c.Get(detail).Want(200).Map()["attempts"].([]any)[0].(map[string]any)["id"].(string)
	fixtureResponse := []byte(`{"metadata":{"message":"` + credential + `"}}`)
	// A baseline writer kept receiver data without recording provenance.
	sqlExec(f, `UPDATE delivery_attempts SET transmission_reserved_at=NULL,transmission_revision=NULL,transmission_protected=NULL,
		request_headers='[]',response_status=209,response_headers=$2,response_body=$3,error_message=$4 WHERE id=$1`, attempt,
		`[{"name":"X-Result","value":"`+credential+`"}]`, fixtureResponse, credential)
	sqlExec(f, `UPDATE deliveries SET last_status_code=209,last_error='the destination responded with HTTP 209' WHERE id=$1`, delivery)
	f.c.Patch("/destinations/"+d, map[string]any{"auth": map[string]string{"type": "none"}}).Want(200)
	for _, path := range []string{detail, "/deliveries?event_id=" + ev, "/export?type=deliveries"} {
		r := f.c.Get(path).Want(200)
		if bytes.Contains(r.Raw, []byte(credential)) || bytes.Contains(r.Raw, []byte(`"response_status":209`)) ||
			bytes.Contains(r.Raw, []byte(`"last_status_code":209`)) || bytes.Contains(r.Raw, []byte("HTTP 209")) {
			t.Fatalf("default %s disclosed historical receiver evidence", path)
		}
	}
	path := detail + "/attempts/" + attempt + "/receiver"
	token := f.c.Post("/tokens", map[string]any{"name": "delivery reader", "scopes": []string{"deliveries:read", "events:read", "events:reveal"}}).Want(201).Str("secret")
	f.c.WithToken(token).Get(path).Want(403)
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT fail_attempt_reveal CHECK(action<>'delivery.receiver_reveal') NOT VALID`)
	if r := f.c.Get(path).Want(503); bytes.Contains(r.Raw, []byte(credential)) || bytes.Contains(r.Raw, []byte(`"status":209`)) {
		t.Fatal("receiver evidence escaped before mandatory audit")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT fail_attempt_reveal`)
	if r := f.c.Get(path).Want(200); !bytes.Contains(r.Raw, []byte(credential)) || !bytes.Contains(r.Raw, []byte(`"status":209`)) {
		t.Fatalf("audited receiver evidence is missing: %s", r.Raw)
	}
	if countRows(f, `SELECT count(*) FROM audit_log WHERE action='delivery.receiver_reveal' AND target_id=$1`, delivery) != 1 {
		t.Fatal("receiver disclosure was not audited")
	}
	sqlExec(f, `UPDATE delivery_attempts SET finished_at=now()-interval '25 hours' WHERE id=$1`, attempt)
	f.c.Get(path).Want(409)
}

func TestDestinationTestDisclosureRequiresSeparateGrantAndAudit(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	const credential = "destination-result-credential"
	sink.setHandler(func(_ int, r received) (int, string, time.Duration) {
		return http.StatusAccepted, `{"result":{"recorded":"` + r.Header.Get("X-Example") + `"}}`, 0
	})
	d := f.destination("echo receiver", sink.URL, map[string]any{"auth": map[string]string{"type": "header", "header": "X-Example", "value": credential}})
	path := "/destinations/" + d + "/test"
	token := f.c.Post("/tokens", map[string]any{"name": "use-only destination", "scopes": []string{"destinations:write", "destinations:read"}}).Want(201).Str("secret")
	use := f.c.WithToken(token)
	if r := use.Post(path, nil).Want(200); r.Str("error_kind") != "protected_response" || bytes.Contains(r.Raw, []byte(credential)) {
		t.Fatal("use-only actor saw receiver-controlled fields")
	}
	use.Post(path+"?reveal=true", nil).Want(403)
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT fail_test_reveal CHECK(action<>'destination.receiver_reveal') NOT VALID`)
	if r := f.c.Post(path+"?reveal=true", nil).Want(503); bytes.Contains(r.Raw, []byte(credential)) || sink.Count() != 1 {
		t.Fatal("missing audit permitted a reveal or dispatch")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT fail_test_reveal`)
	if r := f.c.Post(path+"?reveal=true", nil).Want(200); !bytes.Contains(r.Raw, []byte(credential)) || sink.Count() != 2 {
		t.Fatal("authorized receiver response was not returned")
	}
	if countRows(f, `SELECT count(*) FROM audit_log WHERE action='destination.receiver_reveal' AND target_id=$1`, d) != 1 {
		t.Fatal("destination response disclosure was not audited")
	}
}
