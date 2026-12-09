package integration

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func customerDocument(method, path string, status int, media string) string {
	return fmt.Sprintf(`openapi: 3.1.0
paths:
  %s:
    %s:
      requestBody:
        content:
          application/json:
            schema: {type: object}
      responses:
        %d:
          description: Recorded response
          content:
            %s:
              schema:
                type: object
                properties:
                  ok: {type: boolean}
                required: [ok]
`, path, strings.ToLower(method), status, media)
}

func importCustomer(t *testing.T, f *fixture, document string) string {
	t.Helper()
	id := f.c.Post("/contracts", api.ContractInput{Name: "Customer orders", Document: document}).Want(201).Str("id")
	f.c.Post("/contracts/"+id+"/approve", map[string]int{"revision": 1}).Want(200)
	return id
}

func bindCustomer(f *fixture, id, source, sourceID string) {
	f.t.Helper()
	f.c.Do("PUT", "/contracts/"+id+"/binding", api.ContractBindingInput{Kind: source, SourceID: sourceID, AllowUnsigned: source == "capture"}).Want(200)
}

func contractHistory(f *fixture, id, source string, n int) []api.ContractObservation {
	f.t.Helper()
	var page api.Page[api.ContractObservation]
	testutil.Eventually(f.t, 4*time.Second, "directional observation settles", func() bool {
		f.c.Get("/contracts/" + id + "/observations?source=" + source).Want(200).JSON(&page)
		return len(page.Items) == n
	})
	return page.Items
}

func findObservation(t *testing.T, rows []api.ContractObservation, ev, direction string) api.ContractObservation {
	t.Helper()
	for _, row := range rows {
		if row.EvidenceID == ev && row.Direction == direction {
			return row
		}
	}
	t.Fatalf("missing %s finding for %s", direction, ev)
	return api.ContractObservation{}
}

func TestObservedDriftPinsCustomerRevision(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, target := f.endpoint(map[string]any{"response_status": 201, "response_body": `{"ok":true}`, "response_headers": map[string]string{"Content-Type": "application/json"}})
	doc := customerDocument("POST", "/orders/{id}", 201, "application/json")
	id := importCustomer(t, f, doc)
	bindCustomer(f, id, "capture", ep)
	_, first := send(t, target+"/orders/123", `{"item":4}`, nil)
	firstHistory := contractHistory(f, id, "capture", 2)
	for _, row := range firstHistory {
		if row.Revision != 1 || row.Finding.Outcome != "compatible" || row.Finding.Operation != "POST /orders/{id}" || row.EvidenceID != first {
			t.Fatal(row)
		}
	}
	// A draft cannot affect an exchange. A later approval does not rewrite it.
	f.c.Do("PUT", "/contracts/"+id+"?revision=1", api.ContractInput{Name: "Customer orders", Document: customerDocument("POST", "/orders/{id}", 202, "application/json")}).Want(200)
	_, second := send(t, target+"/orders/456", `{"item":5}`, nil)
	f.c.Post("/contracts/"+id+"/approve", map[string]int{"revision": 2}).Want(200)
	_, third := send(t, target+"/orders/789", `{"item":6}`, nil)
	rows := contractHistory(f, id, "capture", 6)
	if r := findObservation(t, rows, second, "response"); r.Revision != 1 || r.Finding.Outcome != "compatible" {
		t.Fatal(r)
	}
	if r := findObservation(t, rows, third, "response"); r.Revision != 2 || r.Finding.Outcome != "violation" || r.Finding.Issues[0].Code != "undeclared_status" {
		t.Fatal(r)
	}
	f.c.WithToken(proxyToken(f, "contracts:read")).Get("/contracts/" + id + "/observations?source=capture").Want(403)

	rejected, target := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"}, "secret": "contract-fixture-only", "reject_invalid": true})
	bindCustomer(f, id, "capture", rejected)
	status, ev := send(t, target+"/orders/10", `{"item":16}`, nil)
	if status < 400 || ev == "" {
		t.Fatalf("rejected event: status %d, event %s", status, ev)
	}
	if countRows(f, "SELECT count(*) FROM customer_contract_observations WHERE evidence_id=$1", ev) != 0 {
		t.Fatal("rejected evidence produced observations")
	}
}

func TestObservationHandoffAndDeletedEvidence(t *testing.T) {
	f := newFixture(t, testutil.Options{HandlerOnly: true})
	ep, target := f.endpoint(map[string]any{"response_status": 204})
	id := importCustomer(t, f, `{"openapi":"3.1.0","paths":{"/":{"post":{"responses":{"204":{}}}}}}`)
	bindCustomer(f, id, "capture", ep)
	_, deleted := send(t, target, "", nil)
	_, kept := send(t, target, "", nil)
	if n := countRows(f, "SELECT count(*) FROM customer_contract_observations WHERE contract_id=$1 AND observed_at IS NULL", id); n != 4 {
		t.Fatal(n)
	}
	f.c.Delete("/events/" + deleted).Want(204)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for range 2 {
		go f.env.App.Server.RunContractObservations(ctx)
	}
	rows := contractHistory(f, id, "capture", 4)
	for _, direction := range []string{"request", "response"} {
		if r := findObservation(t, rows, deleted, direction); r.Finding.Outcome != "evidence_unavailable" {
			t.Fatal(r)
		}
		if r := findObservation(t, rows, kept, direction); r.Finding.Outcome != "compatible" {
			t.Fatal(r)
		}
	}
	f.c.Get("/events/" + deleted).Want(404)
	if n := countRows(f, "SELECT count(*) FROM customer_contract_observations WHERE contract_id=$1", id); n != 4 {
		t.Fatal(n)
	}
}

func TestProtectedInferenceAndOriginalContractDiagnostic(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, target := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"private"}}})
	doc := strings.Replace(customerDocument("POST", "/orders", 201, "application/json"), "schema: {type: object}", "schema: {type: object, properties: {private: {type: integer}}}", 1)
	id := importCustomer(t, f, doc)
	_, a := send(t, target+"/orders", `{"private":7,"visible":"yes"}`, nil)
	_, b := send(t, target+"/orders", `{"private":{"hidden_key":"hidden_value"},"visible":"yes"}`, nil)
	_, absent := send(t, target+"/orders", `{"visible":"yes"}`, nil)
	client := f.c.WithToken(proxyToken(f, "contracts:read", "tests:read", "events:read"))
	preview := func(ev string) []byte {
		return client.Post("/contracts/"+id+"/preview", map[string]any{"event_id": ev, "revision": 1}).Want(200).Raw
	}
	infer := func(ev string) []byte {
		return client.Post("/schema/infer", map[string]string{"event_id": ev}).Want(200).Raw
	}
	if !bytes.Equal(preview(a), preview(b)) || !bytes.Equal(preview(a), preview(absent)) ||
		!bytes.Equal(infer(a), infer(b)) || !bytes.Equal(infer(a), infer(absent)) || bytes.Contains(infer(b), []byte("private")) {
		t.Fatal("the visible projection distinguished private input")
	}
	batch := client.Post("/schema/infer", map[string]any{"event_ids": []string{a, b}}).Want(200).Raw
	if !bytes.Equal(batch, infer(a)) {
		t.Fatal("batch inference differed solely because of hidden sample fields")
	}
	deny := f.c.WithToken(proxyToken(f, "contracts:read", "tests:read"))
	deny.Post("/contracts/"+id+"/preview", map[string]any{"event_id": a, "revision": 1}).Want(403)
	deny.Post("/schema/infer", map[string]string{"event_id": a}).Want(403)
	client.Post("/schema/infer-original", map[string]string{"event_id": a}).Want(403)
	for ev, want := range map[string]string{a: "compatible", b: "violation"} {
		if got := f.c.Post("/contracts/"+id+"/diagnose", map[string]any{"event_id": ev, "revision": 1}).Want(200).Str("outcome"); got != want {
			t.Fatal(got)
		}
	}
	f.c.Post("/schema/infer-original", map[string]string{"event_id": b}).Want(200)
	if n := countRows(f, "SELECT count(*) FROM audit_log WHERE action='event.diagnose' AND target_id IN ($1,$2)", a, b); n != 3 {
		t.Fatal(n)
	}
}

func verifiedFixtureReceiver(t *testing.T, f *fixture, path string, settings map[string]any, h http.HandlerFunc) (string, *httptest.Server) {
	t.Helper()
	var code atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", code.Load().(string))
			w.WriteHeader(204)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	dest := f.destination("Proven fixture receiver", srv.URL+path, settings)
	code.Store(f.c.Get("/destinations/" + dest).Want(200).Str("verification_code"))
	if f.c.Post("/destinations/"+dest+"/verify", nil).Want(200).Str("method") != "challenge" {
		t.Fatal("fixture proof missing")
	}
	return dest, srv
}

func TestConsumerContractVerifiesPinnedProvider(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var hits atomic.Int32
	d, _ := verifiedFixtureReceiver(t, f, "/orders", nil, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("provider method %s", r.Method)
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	id := importCustomer(t, f, customerDocument("POST", "/orders", 201, "application/json"))
	f.c.Do("PUT", "/contracts/"+id+"?revision=1", api.ContractInput{Name: "Different draft", Document: customerDocument("POST", "/orders", 202, "application/json")}).Want(200)
	client := *f.c
	client.Headers = map[string]string{"Idempotency-Key": "contract-verification"}
	input := map[string]any{"revision": 1, "destination_id": d, "method": "POST", "json": `{"test":true}`}
	run := client.Post("/contracts/"+id+"/verify", input).Want(200).Str("id")
	if again := client.Post("/contracts/"+id+"/verify", input).Want(200).Str("id"); run != again || hits.Load() != 1 {
		t.Fatalf("provider hits: %d", hits.Load())
	}
	for _, row := range contractHistory(f, id, "consumer", 2) {
		if row.Revision != 1 || row.EvidenceID != run || row.SourceID != d || row.Finding.Outcome != "compatible" {
			t.Fatal(row)
		}
	}
	input["revision"] = 2
	client.Headers = map[string]string{"Idempotency-Key": "contract-unapproved"}
	if got := client.Post("/contracts/"+id+"/verify", input).Status; got != 409 || hits.Load() != 1 {
		t.Fatalf("unapproved run hit provider: %d, status %d", hits.Load(), got)
	}
}

func TestProxyCustomerOpenAPIUsesUpstream(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var mode atomic.Int32
	d, _ := verifiedFixtureReceiver(t, f, "/orders", nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		status := 201
		if mode.Load() == 1 {
			status = 202
		}
		if mode.Load() == 2 {
			w.Header().Set("Content-Type", "text/plain")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	route := createProxy(f, api.ProxySettings{DestinationID: d, Reply: &api.ProxyOverride{Status: 200, Body: "fixed client reply"}})
	id := importCustomer(t, f, customerDocument("POST", "/orders", 201, "application/json"))
	bindCustomer(f, id, "proxy", route.Str("id"))
	key := proxyToken(f, "proxy:forward", "proxy:mutate")
	for i, want := range []string{"", "undeclared_status", "undeclared_media_type"} {
		mode.Store(int32(i))
		h := proxyHeaders(key, ids.New(), "mutate")
		h["Content-Type"] = "application/json"
		r, b := raw(t, "POST", route.Str("url"), []byte(`{"available":true}`), h)
		if r.StatusCode != 200 || string(b) != "fixed client reply" {
			t.Fatalf("client override changed: %s", b)
		}
		found := findObservation(t, contractHistory(f, id, "proxy", (i+1)*2), proxyOperation(r), "response")
		if want == "" {
			if found.Finding.Outcome != "compatible" {
				t.Fatal(found)
			}
		} else if found.Finding.Outcome != "violation" || found.Finding.Issues[0].Code != want {
			t.Fatal(found)
		}
	}
	use := f.c.WithToken(proxyToken(f, "contracts:read", "proxy:read"))
	var protected api.Page[api.ContractObservation]
	use.Get("/contracts/" + id + "/observations?source=proxy").Want(200).JSON(&protected)
	for _, row := range protected.Items {
		if row.Finding.Operation != "" || row.Finding.Outcome != "indeterminate" || row.Finding.Issues[0].Code != "protected" {
			t.Fatal("protected audit decision was disclosed")
		}
	}
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT require_contract_history_audit CHECK (action<>'customer_contract.proxy_findings') NOT VALID`)
	f.c.Get("/contracts/" + id + "/observations?source=proxy").Want(503)

}

func TestRecordingToMockWithProvenance(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	const body = `{"ok":true,"source":"provider"}`
	d, _ := verifiedFixtureReceiver(t, f, "/orders", nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Provider", "fixture")
		w.WriteHeader(201)
		_, _ = io.WriteString(w, body)
	})
	route := createProxy(f, api.ProxySettings{DestinationID: d})
	bearer := proxyToken(f, "proxy:forward")
	r, _ := raw(t, "POST", route.Str("url"), []byte("{}"), proxyHeaders(bearer, "convert-complete"))
	id := proxyOperation(r)
	m := f.c.Post("/mocks", api.MockInput{Name: "Recording copy"}).Want(201)
	endpoint := "/proxy/exchanges/" + id + "/mock-rule"
	input := map[string]any{"approved": true, "mock_id": m.Str("id"), "name": "Order response"}
	f.c.WithToken(proxyToken(f, "proxy:read", "proxy:raw", "mocks:read")).Post(endpoint, input).Want(403)
	result := f.c.Post(endpoint, input).Want(201)
	ruleID := result.Str("rule_id")
	path := "/mocks/" + m.Str("id") + "/rules/" + ruleID
	f.c.Get(path + "/recording").Want(200)
	rule := f.c.Get(path).Want(200)
	if rule.Str("method") != "POST" || rule.Str("path") != "/orders" || rule.Map()["enabled"] != false {
		t.Fatal("incorrect request match")
	}
	f.c.Patch(path, map[string]any{"enabled": true}).Want(200)
	dbURL := f.env.DBURL
	f.env.Stop()
	f.env = testutil.Start(t, testutil.Options{DBURL: dbURL})
	f.c = f.env.NewClient()
	me := f.c.Post("/auth/login", map[string]string{"email": "owner@example.com", "password": "correct horse battery"}).Want(200).Map()
	f.c.Workspace = me["workspaces"].([]any)[0].(map[string]any)["id"].(string)
	mockURL := f.c.Get("/mocks/" + m.Str("id")).Want(200).Str("url")
	resp, actual := raw(t, "POST", mockURL+"/orders", []byte("{}"), nil)
	if resp.StatusCode != 201 || resp.Header.Get("X-Provider") != "fixture" || string(actual) != body {
		t.Fatalf("converted mock response %d %s", resp.StatusCode, actual)
	}
	wrong, _ := raw(t, "GET", mockURL+"/orders", nil, nil)
	if wrong.StatusCode == 201 {
		t.Fatal("wrong method matched mock")
	}
	sqlExec(f, "UPDATE proxy_exchanges SET expires_at=now()-interval '1 second' WHERE id=$1", id)
	f.c.Post(endpoint, input).Want(409)
	if f.c.Get(path+"/recording").Want(200).Str("exchange_id") != id {
		t.Fatal("lost conversion provenance")
	}
}

func TestObservedDriftCaptureResponseRequiresAuditedReveal(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	id := importCustomer(t, f, customerDocument("POST", "/orders", 201, "application/json"))
	for _, body := range []string{`{"ok":true}`, `{"ok":"private receiver state"}`} {
		ep, target := f.endpoint(map[string]any{"response_status": 201, "response_body": body,
			"response_headers": map[string]string{"Content-Type": "application/json"}})
		bindCustomer(f, id, "capture", ep)
		send(t, target+"/orders", `{"visible":true}`, nil)
	}
	rows := contractHistory(f, id, "capture", 4)
	seen := map[string]bool{}
	for _, row := range rows {
		if row.Direction == "response" {
			seen[row.Finding.Outcome] = true
		}
	}
	if !seen["violation"] || !seen["compatible"] {
		t.Fatal(rows)
	}
	use := f.c.WithToken(proxyToken(f, "contracts:read", "events:read"))
	var protected api.Page[api.ContractObservation]
	path := "/contracts/" + id + "/observations?source=capture"
	use.Get(path).Want(200).JSON(&protected)
	for _, row := range protected.Items {
		if row.Direction == "response" && (row.Finding.Operation != "" || row.Finding.Outcome != "indeterminate" ||
			len(row.Finding.Issues) != 1 || row.Finding.Issues[0].Code != "protected") {
			t.Fatal("response-derived predicates escaped the reveal grant", row)
		}
		if row.Direction == "request" && row.Finding.Outcome != "compatible" {
			t.Fatal("visible request finding was lost", row)
		}
	}
	reveal := f.c.WithToken(proxyToken(f, "contracts:read", "events:read", "events:reveal"))
	reveal.Get(path).Want(200)
	if n := countRows(f, `SELECT count(*) FROM audit_log WHERE action='customer_contract.capture_response_findings'`); n == 0 {
		t.Fatal("reveal was not audited")
	}
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT require_capture_finding_audit CHECK (action<>'customer_contract.capture_response_findings') NOT VALID`)
	reveal.Get(path).Want(503)
	use.Get(path).Want(200)
}

func TestObservationHandoffSkipsInvalidLegacyRevision(t *testing.T) {
	f := newFixture(t, testutil.Options{HandlerOnly: true})
	base := `{"openapi":"3.1.0","paths":{"/":{"post":{"responses":{"204":{}}}}}`
	var numbers strings.Builder
	for i := range 1200 {
		if i > 0 {
			numbers.WriteByte(',')
		}
		fmt.Fprintf(&numbers, "%q:%s", fmt.Sprintf("value%d", i), `{"type":"number","maximum":1e250}`)
	}
	document := base + `,"components":{"schemas":{"Bounded":{"type":"object","properties":{` + numbers.String() + `}}}}}`
	ep, target := f.endpoint(map[string]any{"response_status": 204})
	id := importCustomer(t, f, document)
	retained := f.c.Get("/contracts/" + id).Want(200).Str("document")
	if strings.Count(retained, "1e250") != 1200 || len(retained) >= 256<<10 {
		t.Fatal("numeric semantics or compact representation changed on reload")
	}
	bindCustomer(f, id, "capture", ep)
	_, poisoned := send(t, target, "", nil)
	// Reproduce a revision retained by the previous JSONB storage format.
	sqlExec(f, `UPDATE customer_contract_revisions SET document=document::jsonb::text WHERE contract_id=$1`, id)
	f.c.Post("/contracts/"+id+"/approve", map[string]int{"revision": 1}).Want(422)

	original := f.c.Workspace
	f.c.Workspace = f.c.Post("/workspaces", map[string]string{"name": "Independent observation queue"}).Want(201).Str("id")
	other := f.c.Workspace
	ep, target = f.endpoint(map[string]any{"response_status": 204})
	good := importCustomer(t, f, base+"}")
	bindCustomer(f, good, "capture", ep)
	_, accepted := send(t, target, "", nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go f.env.App.Server.RunContractObservations(ctx)
	if row := findObservation(t, contractHistory(f, good, "capture", 2), accepted, "response"); row.Finding.Outcome != "compatible" {
		t.Fatal(other, row)
	}
	f.c.Workspace = original
	for _, row := range contractHistory(f, id, "capture", 2) {
		if row.EvidenceID != poisoned || row.Finding.Outcome != "indeterminate" || row.Finding.Issues[0].Code != "invalid_revision" {
			t.Fatal(row)
		}
	}
}

func TestRecordingToMockRefusesCredentialAndIncompleteExports(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, captureURL := f.endpoint(nil)
	token := captureURL[strings.LastIndexByte(captureURL, '/')+1:]
	headerName := "X-Export-" + strings.ToUpper(token)
	var mode atomic.Int32
	d, _ := verifiedFixtureReceiver(t, f, "/orders", nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch mode.Load() {
		case 0:
			_, _ = io.WriteString(w, `{"items":[{"api\u004bey":"fixture-private-key"},{"password":"fixture-hidden-password"}]}`)
		case 1:
			_, _ = io.WriteString(w, `{"note":"Bea\u0072er this-is-sensitive-fixture-token"}`)
		case 2:
			_, _ = io.WriteString(w, `{"large":"`+strings.Repeat("a", 200_000)+`"}`)
		case 3:
			w.Header().Set(headerName, "ordinary value")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}
	})
	route := createProxy(f, api.ProxySettings{DestinationID: d})
	bearer := proxyToken(f, "proxy:forward")
	mock := f.c.Post("/mocks", api.MockInput{Name: "Protected recording"}).Want(201)
	input := map[string]any{"approved": true, "mock_id": mock.Str("id"), "name": "Refused fixture"}
	for i, code := range []string{"unrepresentable_recording", "unrepresentable_recording", "incomplete_recording", "unrepresentable_recording"} {
		mode.Store(int32(i))
		resp, _ := raw(t, "POST", route.Str("url"), []byte("{}"), proxyHeaders(bearer, ids.New()))
		id := proxyOperation(resp)
		if id == "" {
			t.Fatalf("missing recording receipt for %d: HTTP %d", i, resp.StatusCode)
		}
		if i == 3 {
			evidence := decodeProxyEvidence(t, f, id)
			if evidence.Upstream == nil || !slices.ContainsFunc(evidence.Upstream.Headers, func(field api.Header) bool {
				return strings.EqualFold(field.Name, headerName)
			}) {
				t.Fatal("the fixture did not retain the case-normalized header name")
			}
		}
		if got := f.c.Post("/proxy/exchanges/"+id+"/mock-rule", input).Want(409).Code(); got != code {
			t.Fatalf("recording %d: expected %q, got %q", i, code, got)
		}
	}
	use := f.c.WithToken(proxyToken(f, "mocks:read"))
	var rules []api.MockRule
	use.Get("/mocks/" + mock.Str("id") + "/rules").Want(200).JSON(&rules)
	if len(rules) != 0 {
		t.Fatal("refused conversions created readable rules")
	}
	if response, _ := raw(t, "POST", mock.Str("url")+"/orders", nil, nil); response.StatusCode < 400 {
		t.Fatal("the mock served a refused recording")
	}
}
