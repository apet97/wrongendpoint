package integration

import (
	"bytes"
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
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

func TestLegacyAttemptDisclosurePassThroughProtectedSource(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	const hidden = "fixture-private-customer-value"
	const body = `{"private_customer":"` + hidden + `"}`
	sink.setHandler(func(_ int, r received) (int, string, time.Duration) {
		if string(r.Body) != body {
			t.Error("pass-through changed the authorized wire body")
		}
		return http.StatusAccepted, `{"ordinary_field":"` + hidden + `"}`, 0
	})
	dest := f.destination("pass-through", sink.URL, nil)
	ep, ingress := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"private_customer"}}})
	f.route(ep, []string{dest}, nil)
	_, event := send(t, ingress, body, nil)
	d := f.waitDeliveries("&event_id="+event, "succeeded", 1, 10*time.Second)[0]["id"].(string)
	token := f.c.Post("/tokens", map[string]any{"name": "delivery-only reader", "scopes": []string{"deliveries:read"}}).Want(201).Str("secret")
	response := f.c.WithToken(token).Get("/deliveries/" + d).Want(200)
	if sink.Count() != 1 || bytes.Contains(response.Raw, []byte(hidden)) || bytes.Contains(response.Raw, []byte(`"response_status":202`)) {
		t.Fatal("delivery-only reader received protected receiver output")
	}
}

func TestSynchronousIntentRecoversPersistedTestResult(t *testing.T) {
	for _, protected := range []bool{false, true} {
		name := "passed"
		if protected {
			name = "protected"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, testutil.Options{})
			sink := newSink(t)
			var config map[string]any
			if protected {
				config = map[string]any{"auth": map[string]string{"type": "bearer", "token": "synthetic-recovery-credential"}}
			}
			dest := f.destination("saved test result", sink.URL, config)
			tc := f.c.Post("/test-cases", map[string]any{
				"name": "recover stored test result", "target": api.TestTarget{Type: "destination", ID: dest},
				"request":    map[string]string{"method": "POST"},
				"assertions": []map[string]string{{"type": "status", "value": "2xx"}},
			}).Want(201).Str("id")
			client := *f.c
			client.Headers = map[string]string{"Idempotency-Key": ids.New()}
			path := "/test-cases/" + tc + "/run"
			var first, read, recovered api.TestRun
			client.Post(path, map[string]any{}).Want(200).JSON(&first)
			f.c.Get("/test-runs/" + first.ID).Want(200).JSON(&read)
			client.Post(path, map[string]any{}).Want(200).JSON(&recovered)
			if first.ResponseProtected != protected || !protected && (first.Status != "passed" || len(first.Results) != 1) {
				t.Fatal("fixture did not persist the expected run")
			}
			if !reflect.DeepEqual(first, read) || !reflect.DeepEqual(read, recovered) || sink.Count() != 1 {
				t.Fatal("same-key recovery did not return the stored run, or repeated the receiver request")
			}
		})
	}
}

func TestSynchronousIntentReportsOperationWhenTestResultWasLost(t *testing.T) {
	for _, history := range []bool{true, false} {
		name := "write-only"
		if history {
			name = "with-history"
		}
		t.Run(name, func(t *testing.T) {
			assertLostTestResultRecovery(t, history)
		})
	}
}

func assertLostTestResultRecovery(t *testing.T, history bool) {
	t.Helper()
	f := newFixture(t, testutil.Options{})
	runner := f.c
	if !history {
		token := f.c.Post("/tokens", map[string]any{"name": "write-only runner", "scopes": []string{"tests:write"}}).Want(201).Str("secret")
		runner = f.c.WithToken(token)
	}
	var sends atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer sink.Close()
	tc := destinationCase(f, f.destination("lost test result", sink.URL, nil))
	path := "/test-cases/" + tc + "/run"
	suite := api.TestSuiteInput{TestCaseIDs: []string{tc}}
	sqlExec(f, `ALTER TABLE stored_test_runs ADD CONSTRAINT deny_test_run_storage CHECK(false) NOT VALID`)
	runner.Post(path, map[string]any{}).Want(500)
	sqlExec(f, `ALTER TABLE stored_test_runs DROP CONSTRAINT deny_test_run_storage`)

	held := f.c.Get("/effects/held").Want(200).Items()
	if len(held) != 1 || sends.Load() != 1 {
		t.Fatal("fixture did not leave one held operation after losing the test result")
	}
	id := held[0]["id"].(string)
	f.c.Get("/test-runs/" + id).Want(404)
	if !history {
		runner.Get("/test-runs/" + id).Want(403)
	}
	result := runner.Post(path, map[string]any{}).Want(200).Map()
	if len(result) != 2 ||
		result["test_case_id"] != tc || !reflect.DeepEqual(result["receiver_operation"], held[0]) {
		t.Fatal("recovery must return the held operation without inventing a test result")
	}
	summary := runner.Post("/test-runs", suite).Want(200).Map()
	recoveries, _ := summary["recoveries"].([]any)
	if summary["status"] != "incomplete" || len(summary["runs"].([]any)) != 0 || summary["errors"] != float64(0) ||
		len(recoveries) != 1 || !reflect.DeepEqual(recoveries[0], result) || sends.Load() != 1 {
		t.Fatal("suite recovery treated an unavailable result as a test error or repeated the request")
	}
}

func TestSynchronousIntentWriteOnlyRecoveryOmitsStoredResult(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	const resultMarker = "stored-receiver-output"
	sink.setHandler(func(_ int, _ received) (int, string, time.Duration) {
		return http.StatusOK, resultMarker, 0
	})
	tc := destinationCase(f, f.destination("write-only recovery", sink.URL, nil))
	token := f.c.Post("/tokens", map[string]any{"name": "write-only runner", "scopes": []string{"tests:write"}}).Want(201).Str("secret")
	runner := f.c.WithToken(token)
	runner.Headers = map[string]string{"Idempotency-Key": ids.New()}
	path := "/test-cases/" + tc + "/run"
	body := map[string]any{}
	fresh := runner.Post(path, body).Want(200)
	var run api.TestRun
	fresh.JSON(&run)
	if run.Status != "passed" || run.ReceiverOperation == nil || !bytes.Contains(fresh.Raw, []byte(resultMarker)) {
		t.Fatal("fixture did not persist the receiver result")
	}
	runner.Get("/test-runs/" + run.ID).Want(403)
	f.c.Get("/test-runs/" + run.ID).Want(200)
	recovered := runner.Post(path, body).Want(200)
	var recovery api.TestRunRecovery
	recovered.JSON(&recovery)
	want := api.TestRunRecovery{TestCaseID: tc, ReceiverOperation: *run.ReceiverOperation}
	if len(recovered.Map()) != 2 || !reflect.DeepEqual(recovery, want) || sink.Count() != 1 {
		t.Fatal("write-only recovery disclosed history, changed operation, or sent another request")
	}
}

func TestSynchronousIntentRecoversOrdinaryAndSavedTests(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.EffectReceiptKey = pub }})
	var sends atomic.Int32
	var wire atomic.Value
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		wire.Store(r.Header.Clone())
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = c.Close()
	}))
	defer sink.Close()
	dest := f.destination("one receiver operation", sink.URL, nil)
	tc := f.c.Post("/test-cases", map[string]any{"name": "saved synchronous test", "target": map[string]string{"type": "destination", "id": dest},
		"request": map[string]string{"method": "POST"}, "assertions": []any{}}).Want(201).Str("id")
	other := f.destination("other binding", sink.URL, nil)
	for i, path := range []string{"/destinations/" + dest + "/test", "/test-cases/" + tc + "/run"} {
		client := *f.c
		client.Headers = map[string]string{"Idempotency-Key": ids.New()}
		var payload any
		if i == 1 {
			payload = map[string]any{}
		}
		read := func(r *testutil.Resp) api.ReceiverOperation {
			t.Helper()
			var body struct {
				ReceiverOperation api.ReceiverOperation `json:"receiver_operation"`
			}
			r.Want(200).JSON(&body)
			return body.ReceiverOperation
		}
		op := read(client.Post(path, payload))
		if op.Status != "held" || op.TransmissionID == nil || op.Generation == "" {
			t.Fatal("the lost acknowledgement did not expose a held receipt identity")
		}
		if held := f.c.Get("/effects/held").Want(200).Items(); len(held) != 1 || held[0]["id"] != op.ID {
			t.Fatal("an operator could not discover the hold independently of its initiating response")
		}
		header := wire.Load().(http.Header)
		if header.Get("X-Wrongendpoint-Effect-Id") != op.ID || header.Get("X-Wrongendpoint-Transmission-Id") != *op.TransmissionID || header.Get("X-Wrongendpoint-Effect-Generation") != op.Generation {
			t.Fatal("the receiver did not get the same operation identity")
		}
		recovered := read(client.Post(path, payload))
		if recovered.ID != op.ID || recovered.Status != "held" || sends.Load() != int32(i+1) {
			t.Fatal("same-key recovery sent a second request")
		}
		client.Post("/destinations/"+other+"/test", nil).Want(409)
		receipt := store.EffectReceipt{WorkspaceID: f.c.Workspace, EffectID: op.ID, TransmissionID: *op.TransmissionID, Generation: op.Generation,
			Action: op.Action, Disposition: "applied", ExpiresAt: time.Now().Add(time.Minute)}
		reconcile := "/effects/" + op.ID + "/reconcile"
		input := map[string]string{"evidence": string(signFixtureDocument(t, key, receipt))}
		sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_sync_settlement CHECK(action<>'effect.reconcile') NOT VALID`)
		f.c.Post(reconcile, input).Want(503)
		if f.c.Get("/effects/"+op.ID).Want(200).Str("status") != "held" {
			t.Fatal("failed audit changed the hold")
		}
		sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_sync_settlement`)
		f.c.Post(reconcile, input).Want(200)
		if held := f.c.Get("/effects/held").Want(200).Items(); len(held) != 0 {
			t.Fatal("settled operation remains in the holds list")
		}
		if final := read(client.Post(path, payload)); final.ID != op.ID || final.Status != "settled" || sends.Load() != int32(i+1) {
			t.Fatal("audited reconciliation repeated or lost the original effect")
		}
	}
	runSuite := func() api.ReceiverOperation {
		var suite api.TestSuiteResult
		f.c.Post("/test-runs", map[string][]string{"test_case_ids": {tc}}).Want(200).JSON(&suite)
		if len(suite.Runs) != 1 || suite.Runs[0].ReceiverOperation == nil {
			t.Fatal("the suite lost the held case's operation")
		}
		return *suite.Runs[0].ReceiverOperation
	}
	suiteOp := runSuite()
	if recovered := runSuite(); recovered.ID != suiteOp.ID || recovered.Status != "held" || sends.Load() != 3 {
		t.Fatal("the repeated test suite did not recover its already held destination operation")
	}
}

func TestSynchronousIntentChecksAuthorityAfterAuditWait(t *testing.T) {
	for _, mode := range []string{"revoked token", "required workspace MFA"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, testutil.Options{})
			sink := newSink(t)
			d := f.destination("receiver must see nothing", sink.URL, nil)
			client := f.c
			restrict := func() {
				sqlExec(f, `UPDATE workspaces SET require_mfa=true WHERE id=$1`, client.Workspace)
			}
			if mode == "revoked token" {
				token := f.c.Post("/tokens", map[string]any{"name": "revocable tester", "scopes": []string{"destinations:write"}}).Want(201)
				client = f.c.WithToken(token.Str("secret"))
				restrict = func() {
					sqlExec(f, `UPDATE api_tokens SET revoked_at=clock_timestamp() WHERE id=$1`, token.Str("id"))
				}
			}
			tx, err := f.env.App.Pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(t.Context()) //nolint:errcheck
			if _, err := tx.Exec(t.Context(), `LOCK TABLE audit_log IN SHARE MODE`); err != nil {
				t.Fatal(err)
			}
			done := make(chan *testutil.Resp, 1)
			go func() { done <- client.Post("/destinations/"+d+"/test", nil) }()
			testutil.Eventually(t, 5*time.Second, "destination test waiting at mandatory audit", func() bool {
				return countRows(f, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
					AND $1::int=ANY(pg_blocking_pids(pid)) AND query ILIKE '%INSERT INTO audit_log%'`, tx.Conn().PgConn().PID()) == 1
			})
			restrict()
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			(<-done).Want(403)
			if sink.Count() != 0 || countRows(f, `SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL`) != 0 {
				t.Fatal("a synchronous actor without current authority reached the receiver or consumed a send")
			}
		})
	}
}

func TestSynchronousIntentReconciledHeaderlessTestCanStartAgain(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, disposition := range []string{"applied", "no_effect"} {
		t.Run(disposition, func(t *testing.T) {
			f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.EffectReceiptKey = pub }})
			var sends atomic.Int32
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if sends.Add(1) > 1 {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
			}))
			defer sink.Close()
			dest := f.destination("headerless reconciliation", sink.URL, nil)
			path := "/destinations/" + dest + "/test"
			send := func() api.ReceiverOperation {
				t.Helper()
				var body struct {
					ReceiverOperation api.ReceiverOperation `json:"receiver_operation"`
				}
				f.c.Post(path, nil).Want(200).JSON(&body)
				return body.ReceiverOperation
			}
			first := send()
			if first.Status != "held" || first.TransmissionID == nil {
				t.Fatal("fixture did not leave an ambiguous transmission")
			}
			receipt := store.EffectReceipt{WorkspaceID: f.c.Workspace, EffectID: first.ID, TransmissionID: *first.TransmissionID,
				Generation: first.Generation, Action: first.Action, Disposition: disposition, ExpiresAt: time.Now().Add(time.Minute)}
			settle := "/effects/" + first.ID + "/reconcile"
			body := map[string]string{"evidence": string(signFixtureDocument(t, key, receipt))}
			sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT deny_headerless_settlement CHECK(action<>'effect.reconcile') NOT VALID`)
			f.c.Post(settle, body).Want(503)
			if retry := send(); retry.ID != first.ID || retry.Status != "held" || sends.Load() != 1 {
				t.Fatal("failed audit allowed a new headerless operation")
			}
			sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT deny_headerless_settlement`)
			f.c.Post(settle, body).Want(200)
			if status := f.c.Get("/effects/" + first.ID).Want(200).Str("status"); status != "settled" && status != "cancelled" {
				t.Fatal("receipt did not settle the original operation")
			}
			next := send()
			if next.ID == first.ID || next.TransmissionID == nil || *next.TransmissionID == *first.TransmissionID ||
				next.Status != "settled" || sends.Load() != 2 {
				t.Fatal("a deliberate headerless request did not start exactly one new operation")
			}
		})
	}
}
