package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/ingest"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestExchangeFidelityAndSharedProjection(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	id, u := f.endpoint(map[string]any{"response_status": 201, "response_body": "response value", "response_headers": map[string]string{"X-Reply": "confirmed"}})
	payload := []byte{0, 255, 22, 'b'}
	req, err := http.NewRequest(http.MethodPost, u+"/section/a%2Fb?tag=%2B&tag=x+y", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = -1
	req.Header.Add("X-Repeated", "one")
	req.Header.Add("X-Repeated", "two")
	req.Trailer = http.Header{"X-End": {"three", "four"}, "X-Wrongendpoint-Share": {"fixture-credential"}}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	event := resp.Header.Get("X-Wrongendpoint-Event-Id")
	if resp.StatusCode != 201 || event == "" {
		t.Fatalf("capture response: %d", resp.StatusCode)
	}
	testutil.Eventually(t, 3*time.Second, "successful response flush recorded", func() bool {
		return countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND exchange_response_state='available'`, event) == 1
	})
	var detail api.EventDetail
	f.c.Get("/events/" + event + "?reveal=true").Want(200).JSON(&detail)
	if detail.Path != "/section/a%2Fb" || detail.Query != "tag=%2B&tag=x+y" ||
		detail.Body.Data != base64.StdEncoding.EncodeToString(payload) || len(detail.Exchange.RequestTrailers) != 2 ||
		detail.Exchange.RequestTrailers[1].Value != "four" || detail.Exchange.OmittedFields != 1 {
		t.Fatalf("observable request changed: %+v %+v", detail.Event, detail.Exchange)
	}
	var repeat []string
	for _, h := range detail.Headers {
		if h.Name == "X-Repeated" {
			repeat = append(repeat, h.Value)
		}
	}
	if strings.Join(repeat, ",") != "one,two" {
		t.Fatal("repeated fields lost")
	}
	if detail.Exchange.ResponseState != "available" || detail.Exchange.ResponseBody.Data != "response value" {
		t.Fatal("response was not retained")
	}
	capturedHeaders := http.Header{}
	for _, h := range detail.Exchange.ResponseHeaders {
		capturedHeaders.Add(h.Name, h.Value)
	}
	for _, name := range []string{"Content-Type", "Cache-Control", "Content-Security-Policy", "X-Reply", "X-Wrongendpoint-Event-Id"} {
		if got := capturedHeaders.Get(name); got == "" || got != resp.Header.Get(name) {
			t.Fatalf("response header %s differed: %q vs %q", name, got, resp.Header.Get(name))
		}
	}
	for _, suffix := range []string{"", "/"} {
		exact, _ := sendSignedCapture(t, u+suffix, "")
		detail = api.EventDetail{}

		f.c.Get("/events/" + exact).Want(200).JSON(&detail)
		if detail.Exchange.TokenOnlyPath != (suffix == "") {
			t.Fatal("capture conflated token-only and trailing slash targets")
		}
	}
	protected := f.c.Get("/events/" + event).Want(200)
	if bytes.Contains(protected.Raw, []byte("response value")) {
		t.Fatal("unrevealed view included response")
	}
	share := f.c.Post("/events/"+event+"/shares", map[string]int{"lifetime_seconds": 60}).Want(201)
	sharedPath := "/event-shares/" + share.Str("id")
	reader := *f.c
	reader.Headers = map[string]string{"X-WrongEndpoint-Share": share.Str("token")}
	shared := reader.Get(sharedPath).Want(200)
	if bytes.Contains(shared.Raw, []byte("response value")) || bytes.Contains(shared.Raw, []byte("fixture-credential")) {
		t.Fatal("share exposed non-request evidence")
	}
	reader.Headers["X-WrongEndpoint-Share"] = "wrong"
	reader.Get(sharedPath).Want(404)
	reader.Headers["X-WrongEndpoint-Share"] = share.Str("token")
	f.c.Delete(sharedPath).Want(204)
	reader.Get(sharedPath).Want(404)
	newShare := f.c.Post("/events/"+event+"/shares", map[string]int{"lifetime_seconds": 60}).Want(201)
	sqlExec(f, `UPDATE capture_shares SET expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, newShare.Str("id"))
	reader.Headers["X-WrongEndpoint-Share"] = newShare.Str("token")
	reader.Get("/event-shares/" + newShare.Str("id")).Want(404)
	f.c.Get("/events?endpoint_id=" + id + "&origin=ingest&response_status=201&limit=1").Want(200)
}

func TestDisposableEndpointStopsWarmIngress(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	id, u := f.endpoint(map[string]any{"lifetime_seconds": 60})
	if f.c.Get("/endpoints/"+id).Want(200).Str("expires_at") == "" {
		t.Fatal("missing expiry")
	}
	res, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("before expiry: %d", res.StatusCode)
	}
	sqlExec(f, `UPDATE endpoints SET expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, id)
	res, err = http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 410 {
		t.Fatalf("after expiry: %d", res.StatusCode)
	}
}

func observer(f *fixture, endpoint string, unsigned bool) *testutil.Resp {
	return f.c.Post("/capture-observers", map[string]any{"endpoint_id": endpoint, "name": "Observer", "enabled": true, "allow_unsigned": unsigned}).Want(200)
}

func sendSignedCapture(t *testing.T, u, key string) (string, int) {
	t.Helper()
	body := []byte(`{"origin":"test-fixture"}`)
	req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		for k, v := range githubSignature(t, key, body) {
			req.Header.Set(k, v)
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if _, err := io.Copy(io.Discard, res.Body); err != nil {
		t.Fatalf("read capture response: %v", err)
	}
	return res.Header.Get("X-Wrongendpoint-Event-Id"), res.StatusCode
}

func TestCaptureEligibilityTrustedCaptureOriginAndAdmissionKeyFreshness(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	id, u := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"}, "secret": "producer-key-fixture", "reject_invalid": true})
	o := observer(f, id, true)
	ev, status := sendSignedCapture(t, u, "producer-key-fixture")
	if status != 200 || countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND capture_eligibility='signed' AND accepted
		AND verification_revision IS NOT NULL AND verification->>'matched_secret_use_class'='verification_only'`, ev) != 1 {
		t.Fatal("signed producer did not receive eligible admission")
	}
	if countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1 AND observer_id=$2 AND revision=1`, ev, o.Str("id")) != 2 {
		t.Fatal("work was not committed for both directions")
	}
	rejected, status := sendSignedCapture(t, u, "unmatched-key")
	if status != 401 || countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND capture_eligibility='rejected' AND NOT accepted`, rejected) != 1 {
		t.Fatal("401 did not retain the rejected exchange")
	}
	f.c.Post("/endpoints/"+id+"/secrets", map[string]string{"label": "test-only", "secret": "test-only-key", "use_class": "test_signing"}).Want(201)
	probe, status := sendSignedCapture(t, u, "test-only-key")
	if status != 200 || countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND capture_eligibility='diagnostic' AND verification_status='valid'`, probe) != 1 ||
		countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, probe) != 0 {
		t.Fatal("test signing conferred external authority")
	}
	tc := f.c.Post("/test-cases", map[string]any{
		"name": "Stored-key diagnostic", "target": map[string]string{"type": "endpoint", "id": id},
		"request":    map[string]string{"method": "POST", "body": "signed diagnostic"},
		"signing":    map[string]any{"provider": "none", "use_endpoint_policy": true},
		"assertions": []map[string]string{{"type": "status", "value": "200"}},
	}).Want(201).Str("id")
	run := f.c.Post("/test-cases/"+tc+"/run", map[string]any{}).Want(200)
	var diagnostic api.TestRun
	run.JSON(&diagnostic)
	if diagnostic.Response == nil {
		t.Fatal("saved test produced no response")
	}
	eventID := diagnostic.Response.EventID
	if eventID == "" || countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND origin='test' AND initiating_actor_kind='user'
		AND verification_status='valid' AND capture_eligibility='diagnostic'`, eventID) != 1 ||
		countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, eventID) != 0 {
		t.Fatal("stored signing lost its diagnostic source or actor stamp")
	}
	sqlExec(f, `UPDATE endpoint_secrets SET expires_at=clock_timestamp()-interval '1 second' WHERE endpoint_id=$1 AND use_class='verification_only'`, id)
	expired, status := sendSignedCapture(t, u, "producer-key-fixture")
	if status != 401 || countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, expired) != 0 {
		t.Fatal("expired key still admitted work")
	}
	uncertain, uncertainURL := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"}})
	observer(f, uncertain, true)
	unknown, status := sendSignedCapture(t, uncertainURL, "")
	if status != 200 || countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND accepted AND capture_eligibility='indeterminate'`, unknown) != 1 ||
		countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, unknown) != 0 {
		t.Fatal("accepted indeterminate signature acquired unsigned authority")
	}
	unsigned, uu := f.endpoint(nil)
	observer(f, unsigned, false)
	before, _ := sendSignedCapture(t, uu, "")
	observer(f, unsigned, true)
	after, _ := sendSignedCapture(t, uu, "")
	if countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, before) != 0 ||
		countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, after) != 2 {
		t.Fatal("unsigned grant was not explicit")
	}
}

func TestCaptureHandoffConsumerRetention(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	id, u := f.endpoint(nil)
	o := observer(f, id, true)
	e, _ := sendSignedCapture(t, u, "")
	f.c.Post("/capture-observers", map[string]any{"endpoint_id": id, "id": o.Str("id"), "revision": 1, "name": "Changed", "enabled": false, "allow_unsigned": true}).Want(200)
	f.c.Delete("/events/" + e).Want(204)
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := f.env.App.Store.ConsumeCaptureObservations(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	if countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1 AND revision=1 AND disposition='evidence_unavailable' AND observed_at IS NOT NULL`, e) != 2 {
		t.Fatal("stable revision or tombstone was lost on deletion")
	}
	after, _ := sendSignedCapture(t, u, "")
	if countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, after) != 0 {
		t.Fatal("disabled revision admitted work")
	}
}

func TestProtectedMappingReopenPinnedRevision(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	id, _ := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"hidden"}}})
	ev := func(v string) string {
		return f.c.Post("/endpoints/"+id+"/send", map[string]string{"method": "POST", "body": `{"visible":"same","hidden":"` + v + `"}`}).Want(200).Str("event_id")
	}
	a, b := ev("alpha"), ev("beta")
	def := map[string]any{"input_format": "json", "output_format": "json", "fields": []map[string]string{{"name": "hidden", "expression": "body.hidden"}, {"name": "visible", "expression": "body.visible"}}}
	mapping := f.c.Post("/mapping-profiles", map[string]any{"name": "Receipt", "definition": def}).Want(201)
	path := "/mapping-profiles/" + mapping.Str("id")
	f.c.Do("PUT", path, map[string]any{"name": "Receipt", "revision": 1, "definition": map[string]any{
		"input_format": "json", "output_format": "json", "expression": "body.visible",
	}}).Want(200)
	f.c.Get(path + "?revision=1").Want(200)
	preview := func(client *testutil.Client, e string, original bool) *testutil.Resp {
		return client.Post("/previews/mapping", map[string]any{"profile_id": mapping.Str("id"), "revision": 1, "event_id": e, "original": original})
	}
	token := f.c.Post("/tokens", map[string]any{"name": "mapping use", "scopes": []string{"routes:read", "events:read"}}).Want(201).Str("secret")
	projected := f.c.WithToken(token)
	left, right := preview(projected, a, false).Want(200), preview(projected, b, false).Want(200)
	if left.Str("output") != right.Str("output") || strings.Contains(left.Str("output"), "alpha") {
		t.Fatal("protected field changed use-only result")
	}
	preview(projected, a, true).Want(403)
	full := preview(f.c, a, true).Want(200)
	if !strings.Contains(full.Str("output"), "alpha") {
		t.Fatal("audited diagnostic did not distinguish the original")
	}
}

func TestMappingXMLRoundTripPinnedRevision(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	profileID := f.c.Post("/mapping-profiles", map[string]any{"name": "XML identity", "definition": map[string]string{
		"input_format": "xml", "output_format": "xml", "expression": "body", "grouping_key": "body.content[1].element.name",
	}}).Want(201).Str("id")
	f.c.Get("/mapping-profiles/" + profileID + "?revision=1").Want(200)
	preview := func(data string) *testutil.Resp {
		t.Helper()
		res := f.c.Post("/previews/mapping", map[string]any{"profile_id": profileID, "revision": 1, "data": data})
		if res.Status != 200 {
			t.Fatalf("XML preview returned %d: %s", res.Status, res.Str("detail"))
		}
		return res
	}
	first := preview(`<doc xmlns="urn:doc">before<![CDATA[ & during]]><item xmlns="">value</item></doc>`)
	const expected = `<doc xmlns="urn:doc">before &amp; during<item xmlns="">value</item></doc>`
	if first.Str("output") != expected || first.Str("grouping_key") != "item" {
		t.Fatalf("unexpected XML output or grouping key: %s", first.Raw)
	}
	second := preview(first.Str("output"))
	if second.Str("output") != expected || second.Str("grouping_key") != "item" {
		t.Fatalf("XML output or grouping key changed on re-import: %s", second.Raw)
	}

	var attrs strings.Builder
	for i := range 128 {
		fmt.Fprintf(&attrs, ` a%d="value"`, i)
	}
	first = preview(`<p:doc xmlns:p="urn:doc">before<item` + attrs.String() + `>value</item></p:doc>`)
	want := `<doc xmlns="urn:doc">before<item xmlns=""` + attrs.String() + `>value</item></doc>`
	if first.Str("output") != want || first.Str("grouping_key") != "item" {
		t.Fatal("XML preview changed the attributes, namespace reset, or grouping key")
	}
	second = preview(first.Str("output"))
	if second.Str("output") != want || second.Str("grouping_key") != "item" {
		t.Fatal("XML preview changed on re-import at the attribute limit")
	}
}

func TestAdmissionKeyFreshnessMissedWakeDuringUpload(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		rejectInvalid bool
		status        int
		eligibility   string
	}{
		{"reject", true, 401, "rejected"},
		{"retain diagnostic", false, 200, "indeterminate"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			assertAdmissionKeyFreshnessDuringUpload(t, scenario.rejectInvalid, scenario.status, scenario.eligibility)
		})
	}
}

func assertAdmissionKeyFreshnessDuringUpload(t *testing.T, rejectInvalid bool, failedStatus int, eligibility string) {
	f := newFixture(t, testutil.Options{})
	id, liveURL := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"}, "secret": "key-before-upload", "reject_invalid": rejectInvalid})
	observer(f, id, false)
	sink := newSink(t)
	f.route(id, []string{f.destination("legacy upload receiver", sink.URL, nil)}, nil)
	stale := ingest.New(f.env.Cfg, f.env.App.Store, f.env.App.Notifier, f.env.App.Log)
	server := httptest.NewServer(stale.Handler(func(context.Context) (string, bool) { return "127.0.0.1", false }, func(context.Context, http.Header) int { return 0 }))
	defer server.Close()
	staleURL := server.URL + liveURL[strings.LastIndex(liveURL, "/in/"):]
	for _, target := range []string{liveURL, staleURL} {
		if _, status := sendSignedCapture(t, target, "key-before-upload"); status != 200 {
			t.Fatal("warm signed capture failed")
		}
	}
	body := []byte("signed upload contents")
	h, err := signature.Sign(signature.Policy{Provider: signature.GitHub}, "key-before-upload", signature.SignInput{Body: body})
	if err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	defer writer.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, staleURL, reader)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range h {
		req.Header.Set(key, value)
	}
	type result struct {
		res *http.Response
		err error
	}
	done := make(chan result, 1)
	go func() { res, err := http.DefaultClient.Do(req); done <- result{res, err} }()
	if _, err := writer.Write(body[:2]); err != nil {
		t.Fatal(err)
	}
	sqlExec(f, `UPDATE endpoint_secrets SET expires_at=clock_timestamp()-interval '1 second' WHERE endpoint_id=$1`, id)
	if _, err := writer.Write(body[2:]); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal(r.err)
		}
		defer r.res.Body.Close()
		ev := r.res.Header.Get("X-Wrongendpoint-Event-Id")
		if r.res.StatusCode != failedStatus || countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1`, ev) != 0 || countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, ev) != 0 ||
			countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND admitted_at IS NOT NULL AND capture_eligibility=$2 AND route_count=0`, ev, eligibility) != 1 {
			t.Fatal("stale signed upload passed locked admission")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not settle")
	}
	f.c.Post("/endpoints/"+id+"/secrets", map[string]string{"label": "rotated", "secret": "rotated-fixture-key", "use_class": "verification_only"}).Want(201)
	warm, status := sendSignedCapture(t, staleURL, "rotated-fixture-key")
	if status != 200 || countRows(f, `SELECT count(*) FROM events e JOIN endpoint_secrets k
		ON k.id=(e.verification->>'matched_secret_id')::uuid AND k.generation=(e.verification->>'matched_secret_generation')::bigint
		WHERE e.id=$1 AND e.capture_eligibility='signed' AND e.verification_revision IS NOT NULL AND k.label='rotated'`, warm) != 1 {
		t.Fatal("missed wake did not load and attest the new active generation")
	}
	sqlExec(f, `DELETE FROM endpoint_secrets WHERE endpoint_id=$1 AND label='rotated'`, id)
	revoked, status := sendSignedCapture(t, staleURL, "rotated-fixture-key")
	if status != failedStatus || countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1`, revoked) != 0 || countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, revoked) != 0 {
		t.Fatal("stale replica admitted a revoked generation")
	}
}

func TestExchangeFidelityPendingUnknownAndTruncated(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.MaxBodyBytes = 2 << 20 }})
	id, u := f.endpoint(map[string]any{"response_body": "pending body", "response_delay_ms": 10000})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	body := bytes.Repeat([]byte{0x80}, (1<<20)+7)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u+"/path?", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	reqDone := make(chan error, 1)
	go func() {
		res, err := http.DefaultClient.Do(req)
		if res != nil {
			res.Body.Close()
		}
		reqDone <- err
	}()
	var event string
	testutil.Eventually(t, 5*time.Second, "committed capture with response pending", func() bool {
		return f.env.App.Pool.QueryRow(t.Context(), `SELECT id FROM events WHERE endpoint_id=$1 AND exchange_response_state='pending'`, id).Scan(&event) == nil
	})
	var first api.EventDetail
	f.c.Get("/events/" + event).Want(200).JSON(&first)
	if first.Exchange.ResponseState != "pending" || !first.Exchange.ForceQuery || !first.Body.Truncated ||
		first.Exchange.RequestBodyState != "truncated" || first.Body.Size != len(body) {
		t.Fatal("pending or truncated wire evidence was misclassified")
	}
	cancel()
	select {
	case <-reqDone:
	case <-time.After(3 * time.Second):
		t.Fatal("capture client did not cancel")
	}
	testutil.Eventually(t, 5*time.Second, "client response unknown after cancellation", func() bool {
		return countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND exchange_response_state='unknown'`, event) == 1
	})
	var detail api.EventDetail
	f.c.Get("/events/" + event + "?reveal=true").Want(200).JSON(&detail)
	if detail.Exchange.ResponseBody != nil || detail.Exchange.ResponseBodyState != "unknown" {
		t.Fatal("an abandoned response was presented as sent")
	}
}

func TestDisposableEndpointInboxFiltersAcrossPages(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	id, target := f.endpoint(map[string]any{"lifetime_seconds": 3600, "response_status": 202})
	for range 3 {
		if code, _ := send(t, target, "{}", nil); code != 202 {
			t.Fatalf("unexpected endpoint response %d", code)
		}
		f.c.Post("/endpoints/"+id+"/send", map[string]string{"body": "{}"}).Want(200)
	}
	path := "/events?limit=1&origin=ingest&response_status=202&endpoint_id=" + id
	var total int
	for cursor := ""; ; {
		var page api.Page[api.Event]
		f.c.Get(path + "&cursor=" + cursor).Want(200).JSON(&page)
		if len(page.Items) != 1 || page.Items[0].Origin != "ingest" || page.Items[0].ResponseStatus != 202 {
			t.Fatal("inbox filter did not apply before pagination")
		}
		total++
		if !page.HasMore {
			break
		}
		if page.NextCursor == "" || page.NextCursor == cursor || total >= 3 {
			t.Fatal("inbox did not advance the filtered cursor")
		}
		cursor = page.NextCursor
	}
	if total != 3 {
		t.Fatal("filtered cursor missed matching captures")
	}
}

func TestCaptureHandoffSerializesDefinitionEdit(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	endpoint, target := f.endpoint(nil)
	watch := observer(f, endpoint, true)
	tx, err := f.env.App.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(t.Context()))
	var locked string
	if err := tx.QueryRow(t.Context(), `SELECT id FROM endpoints WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`,
		f.c.Workspace, endpoint).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `UPDATE capture_observers SET revision=revision+1,allow_unsigned=false
		WHERE workspace_id=$1 AND id=$2`, f.c.Workspace, watch.Str("id")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader("admission raced observer edit"))
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		id  string
		err error
	}
	complete := make(chan result, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			complete <- result{err: err}
			return
		}
		resp.Body.Close()
		complete <- result{id: resp.Header.Get("X-Wrongendpoint-Event-Id")}
	}()
	testutil.Eventually(t, 5*time.Second, "admission waiting at the observer revision boundary", func() bool {
		return countRows(f, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE 'WITH policy AS MATERIALIZED (%'`) != 0
	})
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := <-complete
	if got.err != nil || got.id == "" || countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, got.id) != 0 {
		t.Fatal("capture acquired the superseded unsigned grant")
	}
	f.c.Post("/capture-observers", map[string]any{"endpoint_id": endpoint, "id": watch.Str("id"), "revision": 2,
		"name": "Revised observer", "enabled": true, "allow_unsigned": true}).Want(200)
	next, _ := sendSignedCapture(t, target, "")
	if countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1 AND revision=3`, next) != 2 {
		t.Fatal("eligible capture did not pin the new revision")
	}
}

type captureFlushFailure struct{ *httptest.ResponseRecorder }

func (captureFlushFailure) FlushError() error { return io.ErrClosedPipe }

func TestExchangeFidelityFlushFailure(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, target := f.endpoint(map[string]any{"response_body": "buffered but never flushed"})
	service := ingest.New(f.env.Cfg, f.env.App.Store, f.env.App.Notifier, f.env.App.Log)
	h := service.Handler(func(context.Context) (string, bool) { return "127.0.0.1", false }, func(context.Context, http.Header) int { return 0 })
	writer := captureFlushFailure{httptest.NewRecorder()}
	h.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, target, nil))
	event := writer.Header().Get("X-Wrongendpoint-Event-Id")
	if writer.Body.Len() == 0 || event == "" || countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND exchange_response_state='unknown'`, event) != 1 {
		t.Fatal("a successful buffered write with a failed flush was classified as delivered")
	}
}

func TestAdmissionKeyFreshnessAfterStorageWait(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	id, target := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"}, "secret": "key-through-budget", "reject_invalid": true})
	observer(f, id, false)
	if _, status := sendSignedCapture(t, target, "key-through-budget"); status != 200 {
		t.Fatal("positive control failed")
	}
	var expiry time.Time
	if err := f.env.App.Pool.QueryRow(t.Context(), `UPDATE endpoint_secrets SET expires_at=clock_timestamp()+interval '2 seconds'
		WHERE endpoint_id=$1 RETURNING expires_at`, id).Scan(&expiry); err != nil {
		t.Fatal(err)
	}
	tx, err := f.env.App.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(t.Context()))
	if _, err := tx.Exec(t.Context(), `SELECT workspace_id FROM workspace_usage WHERE workspace_id=$1 FOR UPDATE`, f.c.Workspace); err != nil {
		t.Fatal(err)
	}
	data := []byte("blocked admission")
	headers, err := signature.Sign(signature.Policy{Provider: signature.GitHub}, "key-through-budget", signature.SignInput{Body: data})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	type result struct {
		response *http.Response
		err      error
	}
	done := make(chan result, 1)
	go func() { r, err := http.DefaultClient.Do(req); done <- result{r, err} }()
	testutil.Eventually(t, time.Second, "event insert waiting on budget", func() bool {
		return countRows(f, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
			AND wait_event_type='Lock' AND query LIKE '%INSERT INTO events%'`) > 0
	})
	time.Sleep(max(0, time.Until(expiry)+10*time.Millisecond))
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		defer got.response.Body.Close()
		ev := got.response.Header.Get("X-Wrongendpoint-Event-Id")
		if got.response.StatusCode != 401 || countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, ev) != 0 ||
			countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND NOT accepted AND capture_eligibility='rejected' AND admitted_at >= $2`, ev, expiry) != 1 {
			t.Fatal("key expiring during the budget wait admitted production work")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("capture failed to leave the transaction")
	}
}

func TestCaptureEligibilityMissedEndpointStateInvalidation(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	stale := ingest.New(f.env.Cfg, f.env.App.Store, f.env.App.Notifier, f.env.App.Log)
	server := httptest.NewServer(stale.Handler(func(context.Context) (string, bool) { return "127.0.0.1", false }, func(context.Context, http.Header) int { return 0 }))
	defer server.Close()
	for _, tc := range []struct {
		query  string
		status int
	}{
		{`UPDATE endpoints SET paused=true WHERE id=$1`, 503},
		{`UPDATE endpoints SET archived_at=clock_timestamp() WHERE id=$1`, 410},
		{`UPDATE workspaces SET expires_at=clock_timestamp()-interval '1 second' WHERE id=(SELECT workspace_id FROM endpoints WHERE id=$1)`, 410},
	} {
		id, target := f.endpoint(nil)
		observer(f, id, true)
		target = server.URL + target[strings.LastIndex(target, "/in/"):]
		if _, status := sendSignedCapture(t, target, ""); status != 200 {
			t.Fatal("warmup failed")
		}
		sqlExec(f, tc.query, id)
		ev, status := sendSignedCapture(t, target, "")
		if status != tc.status || ev != "" || countRows(f, `SELECT count(*) FROM events WHERE endpoint_id=$1`, id) != 1 {
			t.Fatalf("stale admission wrote an exchange: status %d, event %q", status, ev)
		}
	}
}

func TestProtectedMappingPinnedDelivery(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	sink.setHandler(func(_ int, r received) (int, string, time.Duration) { return 200, string(r.Body), 0 })
	dest := f.destination("Mapping receiver", sink.URL, nil)
	id, target := f.endpoint(map[string]any{"redaction": map[string][]string{"json_fields": {"hidden"}}})
	def := func(expression string) map[string]any {
		return map[string]any{"input_format": "json", "output_format": "json", "expression": expression}
	}
	mapping := f.c.Post("/mapping-profiles", map[string]any{"name": "invoice", "definition": def(`{"mapped": body.visible, "mask": body.hidden}`)}).Want(201).Str("id")
	f.c.Post("/routes", map[string]any{"name": "Mapped dispatch", "endpoint_id": id, "destination_ids": []string{dest},
		"transform": map[string]any{"mapping": map[string]any{"id": mapping, "revision": 1}}}).Want(201)
	f.c.Do("PUT", "/mapping-profiles/"+mapping, map[string]any{"name": "invoice", "revision": 1, "definition": def(`{"edited": true}`)}).Want(200)
	_, ev := send(t, target, `{"visible":"mapped-fixture-canary","hidden":"hidden-fixture-canary"}`, map[string]string{"Content-Type": "application/json"})
	testutil.Eventually(t, 5*time.Second, "mapped delivery settled", func() bool {
		return countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1 AND status='succeeded'`, ev) == 1
	})
	body := string(sink.Requests()[0].Body)
	if !strings.Contains(body, `"mapped":"mapped-fixture-canary"`) || strings.Contains(body, "hidden-fixture-canary") || strings.Contains(body, "edited") {
		t.Fatalf("delivery used the wrong mapping input or revision: %s", body)
	}
	var deliveryID string
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT id FROM deliveries WHERE event_id=$1`, ev).Scan(&deliveryID); err != nil {
		t.Fatal(err)
	}
	history := f.c.Get("/deliveries/" + deliveryID).Want(200)
	if bytes.Contains(history.Raw, []byte("mapped-fixture-canary")) {
		t.Fatal("ordinary history disclosed mapped content")
	}
	var detail api.DeliveryDetail
	history.JSON(&detail)
	if len(detail.Attempts) != 1 || detail.Attempts[0].ResponseBody != nil {
		t.Fatal("mapped receiver result should require audited reveal")
	}
	if response := f.c.Get("/deliveries/" + deliveryID + "/attempts/" + detail.Attempts[0].ID + "/receiver").Want(409); response.Code() != "evidence_unavailable" {
		t.Fatal("unretained mapped response did not report evidence_unavailable")
	}
}

func TestCaptureHandoffWorkerDrainsBacklog(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	id, target := f.endpoint(nil)
	for range 8 {
		observer(f, id, true)
	}
	for range 64 {
		if _, status := sendSignedCapture(t, target, ""); status != 200 {
			t.Fatalf("capture status %d", status)
		}
	}
	want := 64 * 8 * 2
	if found := countRows(f, `SELECT count(*) FROM capture_observations WHERE observed_at IS NULL`); found != want {
		t.Fatalf("want %d durable entries, found %d", want, found)
	}
	workers := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	defer workers.Stop()
	testutil.Eventually(t, 4*time.Second, "worker drained more than one observer batch", func() bool {
		return countRows(f, `SELECT count(*) FROM capture_observations WHERE disposition='observed'`) == want
	})
}

func TestCaptureEligibilityFailedLegacySignatureCannotDispatch(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, target := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"}, "secret": "legacy-producer", "reject_invalid": false})
	sink := newSink(t)
	f.route(ep, []string{f.destination("legacy receiver", sink.URL, nil)}, nil)
	observer(f, ep, true)
	control, status := sendSignedCapture(t, target, "legacy-producer")
	if status != 200 {
		t.Fatalf("valid ingress: %d", status)
	}
	f.waitDeliveries("&event_id="+control, "succeeded", 1, 5*time.Second)

	// The cached endpoint remains warm after a key is expired without a wake.
	sqlExec(f, `UPDATE endpoint_secrets SET expires_at=clock_timestamp()-interval '1 second' WHERE endpoint_id=$1`, ep)
	for _, key := range []string{"legacy-producer", "different-key", ""} {
		event, status := sendSignedCapture(t, target, key)
		if status != 200 ||
			countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND accepted AND capture_eligibility='indeterminate' AND route_count=0`, event) != 1 ||
			countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1`, event) != 0 ||
			countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, event) != 0 {
			t.Fatalf("a failed signature acquired legacy dispatch authority: event %q status %d", event, status)
		}
	}
	unsigned, url := f.endpoint(nil)
	f.route(unsigned, []string{f.destination("explicit unsigned receiver", sink.URL, nil)}, nil)
	event, status := sendSignedCapture(t, url, "")
	if status != 200 {
		t.Fatalf("unsigned ingress: %d", status)
	}
	f.waitDeliveries("&event_id="+event, "succeeded", 1, 5*time.Second)
}

func TestExchangeFidelityResponseDeadlineStartsAtAdmission(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	ep, target := f.endpoint(map[string]any{"response_delay_ms": 1500, "response_body": "delayed but flushed"})
	observer(f, ep, true)
	// Represent a request received well before admission without a minute of
	// wall-clock sleep. The storage row lock below really blocks the write.
	sqlExec(f, `CREATE FUNCTION fixture_old_received_at() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN NEW.received_at=clock_timestamp()-interval '2 minutes'; RETURN NEW; END $$;
		CREATE TRIGGER fixture_old_received_at BEFORE INSERT ON events
		FOR EACH ROW EXECUTE FUNCTION fixture_old_received_at()`)
	tx, err := f.env.App.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(t.Context()))
	if _, err := tx.Exec(t.Context(), `SELECT workspace_id FROM workspace_usage WHERE workspace_id=$1 FOR UPDATE`, f.c.Workspace); err != nil {
		t.Fatal(err)
	}
	type result struct {
		r   *http.Response
		err error
	}
	done := make(chan result, 1)
	go func() { r, err := http.Get(target); done <- result{r, err} }()
	testutil.Eventually(t, 3*time.Second, "capture blocked on storage", func() bool {
		return countRows(f, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
			AND wait_event_type='Lock' AND query LIKE '%INSERT INTO events%'`) > 0
	})
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	var event string
	testutil.Eventually(t, 3*time.Second, "committed response awaiting flush", func() bool {
		return f.env.App.Pool.QueryRow(t.Context(), `SELECT id FROM events WHERE endpoint_id=$1 AND response_settle_by=admitted_at+interval '1 minute'
			AND received_at<clock_timestamp()-interval '1 minute'`, ep).Scan(&event) == nil
	})
	var pending api.EventDetail
	f.c.Get("/events/" + event + "?reveal=true").Want(200).JSON(&pending)
	if pending.Exchange.ResponseState != "pending" {
		t.Fatalf("response before flush: %s", pending.Exchange.ResponseState)
	}
	if err := f.env.App.Store.ConsumeCaptureObservations(t.Context()); err != nil {
		t.Fatal(err)
	}
	if countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1 AND direction='response' AND observed_at IS NOT NULL`, event) != 0 {
		t.Fatal("response observer settled before the admission-relative deadline")
	}
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		defer got.r.Body.Close()
		body, err := io.ReadAll(got.r.Body)
		if err != nil || string(body) != "delayed but flushed" {
			t.Fatalf("wire response: %q (%v)", body, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("capture response did not flush")
	}
	testutil.Eventually(t, 3*time.Second, "successful response settlement", func() bool {
		return countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND exchange_response_state='available'`, event) == 1
	})
	if err := f.env.App.Store.ConsumeCaptureObservations(t.Context()); err != nil {
		t.Fatal(err)
	}
	if countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1 AND disposition='observed'`, event) != 2 {
		t.Fatal("observer lost availability after successful flush")
	}
}
