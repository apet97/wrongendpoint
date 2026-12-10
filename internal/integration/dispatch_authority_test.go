package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func destinationCase(f *fixture, d string) string {
	return f.c.Post("/test-cases", map[string]any{"name": "probe", "target": api.TestTarget{Type: "destination", ID: d}, "request": api.TestRequest{Method: "POST"}, "assertions": []api.Assertion{{Type: "status", Value: "2xx"}}}).Want(201).Str("id")
}

func TestBoundApprovalCanonicalUser(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	admin := invite(t, f.env, f.c, "canonical@example.org", "admin")
	me := f.c.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	body := api.MockInput{Name: "explicit"}
	request, _ := json.Marshal(body)
	issue := map[string]any{"operation": "create-mock", "path": "/mocks", "actor_kind": "user", "actor_id": strings.ToUpper(me), "request_body": string(request), "budget": 1, "revision": f.c.Get("/agent-approvals/revision").Want(200).Map()["revision"]}
	f.c.Post("/agent-approvals", issue).Want(403)
	nonce := admin.Post("/agent-approvals", issue).Want(200).Str("nonce")
	if _, err := f.env.App.Pool.Exec(t.Context(), `UPDATE action_approvals SET approver_id=actor_id`); err == nil {
		t.Fatal("stored a self approval")
	}
	actor := *f.c
	actor.Headers = map[string]string{"X-WrongEndpoint-Approval": nonce}
	actor.Post("/mocks", body).Want(201)
}

func TestBoundApprovalDirectSendFreshRoutes(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	admin := invite(t, f.env, f.c, "fresh@example.org", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "sender", "scopes": []string{"events:write"}, "approval_required": true}).Want(201)
	ep, _ := f.endpoint(nil)
	route := f.route(ep, []string{f.destination("receiver", newSink(t).URL, nil)}, nil)
	path := "/endpoints/" + ep + "/send"
	body := api.SendInput{Method: "POST", Body: "{}"}
	if f.c.Post(path, body).Want(200).Map()["route_count"] != float64(1) {
		t.Fatal("route cache was not warmed")
	}
	sqlExec(f, `DELETE FROM routes WHERE id=$1`, route)
	actor := f.c.WithToken(token.Str("secret"))
	actor.Headers = map[string]string{"X-WrongEndpoint-Approval": authorizeAction(t, admin, "token", token.Str("id"), "send-to-endpoint", path, body, 1)}
	r := actor.Post(path, body).Want(200)
	if r.Map()["route_count"] != float64(0) || countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1`, r.Str("event_id")) != 0 {
		t.Fatal("approved direct send used stale routes")
	}
}

func TestBoundApprovalQueuedVersions(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	admin := invite(t, f.env, f.c, "queue@example.org", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "agent", "scopes": []string{"*"}, "approval_required": true}).Want(201)
	actor := f.c.WithToken(token.Str("secret"))
	first, next := newSink(t), newSink(t)
	d := f.destination("target", first.URL, nil)
	ep, url := f.endpoint(nil)
	f.route(ep, []string{d}, nil)
	_, id := send(t, url, "{}", nil)
	retry := f.deliveries("&event_id=" + id)[0]["id"].(string)
	f.c.Post("/deliveries/"+retry+"/cancel", nil).Want(200)
	path := "/deliveries/" + retry + "/retry"
	actor.Headers = map[string]string{"X-WrongEndpoint-Approval": authorizeAction(t, admin, "token", token.Str("id"), "retry-delivery", path, nil, 1)}
	actor.Post(path, nil).Want(200)
	body := api.ReplayInput{EventIDs: []string{id}, Target: "destination", DestinationID: d}
	actor.Headers = map[string]string{"X-WrongEndpoint-Approval": authorizeAction(t, admin, "token", token.Str("id"), "create-replay", "/replays", body, 1)}
	actor.Post("/replays", body).Want(201)
	sendPath := "/endpoints/" + ep + "/send"
	synthetic := api.SendInput{Method: "POST", Body: "{}"}
	actor.Headers = map[string]string{"X-WrongEndpoint-Approval": authorizeAction(t, admin, "token", token.Str("id"), "send-to-endpoint", sendPath, synthetic, 1)}
	direct := actor.Post(sendPath, synthetic).Want(200).Str("event_id")
	f.c.Patch("/destinations/"+d, map[string]any{"url": next.URL, "auth": map[string]string{"type": "bearer", "token": "fixture-rotation"}}).Want(200)
	testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	f.waitDeliveries("&event_id="+id, "cancelled", 2, 6*time.Second)
	cancelled := f.waitDeliveries("&event_id="+direct, "cancelled", 1, 6*time.Second)[0]
	limited := f.c.WithToken(f.c.Post("/tokens", map[string]any{"name": "retry", "scopes": []string{"deliveries:write"}}).Want(201).Str("secret"))
	if r := limited.Post("/deliveries/"+cancelled["id"].(string)+"/retry", nil).Want(409); r.Code() != "reviewed_replay_required" {
		t.Fatal("missing remediation for stale destination binding")
	}
	// Execute the retry UPDATE used by the previous (1edf527d) API.
	deliveryID := cancelled["id"].(string)
	pinned := countRows(f, `SELECT destination_version FROM deliveries WHERE id=$1`, deliveryID)
	live := countRows(f, `SELECT dispatch_version FROM destinations WHERE id=$1`, d)
	if pinned == live {
		t.Fatal("fixture requires a replaced destination")
	}
	tag, err := f.env.App.Pool.Exec(t.Context(), `UPDATE deliveries dl SET status = 'pending', next_attempt_at = now(), completed_at = NULL,
		max_attempts = dl.attempt_count + greatest(1, coalesce((ds.retry_policy->>'max_attempts')::int, 1)),
		deadline_at = now() + make_interval(secs => coalesce((ds.retry_policy->>'max_age_seconds')::int, 86400)),
		destination_version=ds.dispatch_version, manual_retries = dl.manual_retries + 1, updated_at = now()
		FROM destinations ds
		WHERE ds.id = dl.destination_id AND dl.workspace_id = $1 AND dl.id = $2 AND ($3::bigint=0 OR ds.dispatch_version=$3)
		AND (dl.trigger<>'replay' OR dl.replay_projection IS NOT NULL OR ($4 AND dl.release_original AND dl.destination_version=ds.dispatch_version))
		AND dl.status IN ('dead', 'cancelled')`, f.c.Workspace, deliveryID, live, false)
	if err != nil || tag.RowsAffected() != 0 || countRows(f, `SELECT destination_version FROM deliveries WHERE id=$1`, deliveryID) != pinned {
		t.Fatalf("previous API changed a pinned retry: rows=%d err=%v", tag.RowsAffected(), err)
	}
	if claims, err := f.env.App.Store.ClaimForDestination(t.Context(), d, "current-worker", 10, time.Second); err != nil || len(claims) != 0 {
		t.Fatalf("current worker acquired a stale retry: count=%d err=%v", len(claims), err)
	}
	if countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1 AND status='cancelled'`, direct) != 1 {
		t.Fatal("retry replaced the reviewed audience")
	}
	if first.Count()+next.Count() != 0 || countRows(f, `SELECT count(*) FROM delivery_attempts`) != 0 {
		t.Fatal("worker attempted a changed approved destination")
	}
}

func TestProtectedComputationReplayReceiver(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, url := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"secret"}, "headers": []string{"X-Private"}}})
	receiver := newSink(t)
	dest := f.destination("recipient", receiver.URL, nil)
	_, id := send(t, url, `{"secret":"body-private","keep":"visible"}`, map[string]string{"X-Private": "header-private"})
	body := api.ReplayInput{EventIDs: []string{id}, DestinationID: dest}
	actor := f.c.WithToken(f.c.Post("/tokens", map[string]any{"name": "replay", "scopes": []string{"replays:write", "events:read", "destinations:read", "events:reveal"}}).Want(201).Str("secret"))
	replay := actor.Post("/replays", body).Want(201).Str("id")
	f.waitDeliveries("&replay_id="+replay, "succeeded", 1, 5*time.Second)
	rec := receiver.Requests()[0]
	if bytes.Contains(rec.Body, []byte("private")) || rec.Header.Get("X-Private") == "header-private" || !bytes.Contains(rec.Body, []byte("visible")) {
		t.Fatal("projected receiver got an incorrect representation")
	}
	body.ReleaseOriginal = true
	actor.Post("/replays", body).Want(403)
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT refuse_release CHECK(action<>'replay.create') NOT VALID`)
	f.c.Post("/replays", body).Want(503)
	if countRows(f, `SELECT count(*) FROM replays`) != 1 || receiver.Count() != 1 {
		t.Fatal("unaudited original queued")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT refuse_release`)
	replay = f.c.Post("/replays", body).Want(201).Str("id")
	f.waitDeliveries("&replay_id="+replay, "succeeded", 1, 5*time.Second)
	rec = receiver.Requests()[1]
	if !bytes.Contains(rec.Body, []byte("body-private")) || rec.Header.Get("X-Private") != "header-private" {
		t.Fatal("authorized original did not reach reviewed receiver")
	}
	// A prior projected replay keeps its masks when replayed after relaxation.
	prior := f.deliveries("&event_id=" + id)[1]["id"].(string)
	f.c.Patch("/endpoints/"+ep, map[string]any{"redaction": map[string]any{}}).Want(200)
	replay = f.c.Post("/replays", api.ReplayInput{DeliveryIDs: []string{prior}}).Want(201).Str("id")
	f.waitDeliveries("&replay_id="+replay, "succeeded", 1, 5*time.Second)
	if bytes.Contains(receiver.Requests()[2].Body, []byte("body-private")) {
		t.Fatal("prior projected replay was elevated")
	}
}

func TestMandatoryAuditSavedDestination(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	tc := destinationCase(f, f.destination("audited", sink.URL, nil))
	for i, path := range []string{"/test-cases/" + tc + "/run", "/test-runs"} {
		var body any = map[string]any{}
		if i == 1 {
			body = api.TestSuiteInput{TestCaseIDs: []string{tc}}
		}
		sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT deny_test CHECK(action<>'destination.test') NOT VALID`)
		f.c.Post(path, body).Want(503)
		if sink.Count() != i || countRows(f, `SELECT count(*) FROM test_runs`) != i {
			t.Fatal("unaudited saved test dispatched")
		}
		sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT deny_test`)
		f.c.Post(path, body).Want(200)
		if sink.Count() != i+1 || countRows(f, `SELECT count(*) FROM audit_log WHERE action='destination.test' AND detail->>'test_case_id'=$1`, tc) != i+1 {
			t.Fatal("saved test retry was not audited once")
		}
	}
}

func TestPrincipalOrdinarySuiteRevocation(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	token := f.c.Post("/tokens", map[string]any{"name": "ordinary", "scopes": []string{"tests:write"}}).Want(201)
	first, second := newSink(t), newSink(t)
	body := api.TestSuiteInput{TestCaseIDs: []string{destinationCase(f, f.destination("first", first.URL, nil)), destinationCase(f, f.destination("second", second.URL, nil))}}
	first.setHandler(func(_ int, _ received) (int, string, time.Duration) {
		_, err := f.env.App.Pool.Exec(t.Context(), `UPDATE api_tokens SET revoked_at=now() WHERE id=$1`, token.Str("id"))
		if err != nil {
			t.Error(err)
		}
		return 200, "ok", 0
	})
	f.c.WithToken(token.Str("secret")).Post("/test-runs", body).Want(401)
	if first.Count() != 1 || second.Count() != 0 {
		t.Fatal("revoked principal continued dispatching")
	}
}

func TestProtectedComputationProjectedPolicyHistory(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	sink.setHandler(func(_ int, r received) (int, string, time.Duration) { return 200, string(r.Body), 0 })
	ep, url := f.endpoint(nil)
	sqlExec(f, `UPDATE endpoints SET redaction='{"headers":[]}' WHERE id=$1`, ep)
	_, id := send(t, url, `{"later":"historical-marker"}`, nil)
	tc := f.c.Post("/events/"+id+"/test-case", map[string]any{"target": api.TestTarget{Type: "destination", ID: f.destination("echo", sink.URL, nil)}}).Want(201).Str("id")
	reader := f.c.WithToken(f.c.Post("/tokens", map[string]any{"name": "reader", "scopes": []string{"tests:read"}}).Want(201).Str("secret"))
	runner := f.c.WithToken(f.c.Post("/tokens", map[string]any{"name": "runner", "scopes": []string{"tests:read", "tests:write"}}).Want(201).Str("secret"))
	runner.Headers = map[string]string{"Idempotency-Key": "projected-run-recovery"}
	path := "/test-cases/" + tc
	run := runner.Post(path+"/run", map[string]any{}).Want(200)
	if !bytes.Contains(run.Raw, []byte("historical-marker")) {
		t.Fatal("fixture did not echo original visible value")
	}
	f.c.Patch("/endpoints/"+ep, map[string]any{"redaction": map[string]any{"json_fields": []string{"later"}}}).Want(200)
	reader.Get("/test-runs/" + run.Str("id")).Want(403)
	if recovered := runner.Post(path+"/run", map[string]any{}).Want(403); bytes.Contains(recovered.Raw, []byte("historical-marker")) || sink.Count() != 1 {
		t.Fatal("same-key recovery bypassed the current source policy or sent a second request")
	}
	for _, p := range []string{"/test-runs", path, "/test-cases"} {
		if bytes.Contains(reader.Get(p).Want(200).Raw, []byte("historical-marker")) {
			t.Fatalf("historical result leaked on %s", p)
		}
	}
	next := f.c.Post(path+"/run", map[string]any{}).Want(200)
	if sink.Count() != 2 || bytes.Contains(sink.Requests()[1].Body, []byte("historical-marker")) || bytes.Contains(next.Raw, []byte("historical-marker")) {
		t.Fatal("newly masked input escaped via execution")
	}
	reader.Get("/test-runs/" + next.Str("id")).Want(200)
	if rows := reader.Get("/test-runs").Want(200).Items(); len(rows) != 1 || rows[0]["id"] != next.Str("id") {
		t.Fatal("history classification did not follow execution policy")
	}
}

func TestBoundApprovalCompleteRoutedSet(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	admin := invite(t, f.env, f.c, "set@example.org", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "replay", "approval_required": true, "scopes": []string{"*"}}).Want(201)
	ep, _ := f.endpoint(nil)
	sink := newSink(t)
	left, right := f.destination("left", sink.URL, nil), f.destination("right", sink.URL, nil)
	f.route(ep, []string{left}, map[string]any{"filter": map[string]string{"expression": "body.side == 'left'"}})
	f.route(ep, []string{right}, map[string]any{"filter": map[string]string{"expression": "body.side == 'right'"}})
	events := make([]string, 1000)
	for i := range events {
		events[i] = ids.New()
	}
	sqlExec(f, `INSERT INTO events(id,workspace_id,endpoint_id,source,received_at,method,path,headers,body,body_size)
        SELECT id,$1,$2,'endpoint',now(),'POST','/','[]','{"side":"left"}',15 FROM unnest($3::uuid[]) id`, f.c.Workspace, ep, events)
	// Pin this workspace's repair checkpoint before installing the probes. Every
	// payload and policy read during the preview then counts, including reads
	// introduced by rendering or by a new query shape.
	ctx := t.Context()
	checkpoint, err := f.env.App.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer checkpoint.Rollback(ctx)
	testutil.Eventually(t, 10*time.Second, "pin search repair checkpoint", func() bool {
		var pinned bool
		if err := checkpoint.QueryRow(ctx, `SELECT EXISTS(SELECT FROM idempotency_keys
			WHERE workspace_id=$1 AND actor='system:search-repair' FOR UPDATE)`, f.c.Workspace).Scan(&pinned); err != nil {
			t.Fatal(err)
		}
		return pinned
	})
	sqlExec(f, `CREATE TABLE reads(at timestamptz,id uuid);
        CREATE FUNCTION observe_body(id uuid,b bytea) RETURNS bytea LANGUAGE plpgsql AS $$ BEGIN
        INSERT INTO reads VALUES(statement_timestamp(),id); RETURN b; END $$;
        ALTER TABLE events RENAME TO source_events;
        DO $$ DECLARE cols text; BEGIN
        SELECT string_agg(CASE WHEN attname='body' THEN 'observe_body(id,body) AS body' ELSE quote_ident(attname) END,',' ORDER BY attnum)
        INTO cols FROM pg_attribute WHERE attrelid='source_events'::regclass AND attnum>0 AND NOT attisdropped;
        EXECUTE 'CREATE VIEW events AS SELECT '||cols||' FROM source_events'; END $$;
        CREATE TABLE policy_reads(at timestamptz);
        CREATE FUNCTION observe_policy(policy jsonb) RETURNS jsonb LANGUAGE plpgsql AS $$ BEGIN
        INSERT INTO policy_reads VALUES(statement_timestamp()); RETURN policy; END $$;
        ALTER TABLE endpoints RENAME TO source_endpoints;
        DO $$ DECLARE cols text; BEGIN
        SELECT string_agg(CASE WHEN attname='redaction' THEN 'observe_policy(redaction) AS redaction' ELSE quote_ident(attname) END,',' ORDER BY attnum)
        INTO cols FROM pg_attribute WHERE attrelid='source_endpoints'::regclass AND attnum>0 AND NOT attisdropped;
        EXECUTE 'CREATE VIEW endpoints AS SELECT '||cols||' FROM source_endpoints'; END $$`)
	body := api.ReplayInput{EventIDs: events}
	preview := admin.Post("/replays/preview", body).Want(200)
	if preview.Map()["items_truncated"] != true || preview.Map()["delivery_count"] != float64(1000) {
		t.Fatal("incomplete max-size preview")
	}
	var queries, rows, maxPage int
	if err := f.env.App.Pool.QueryRow(ctx, `SELECT count(*),coalesce(sum(n),0),coalesce(max(n),0)
		FROM (SELECT count(*) n FROM reads GROUP BY at) pages`).Scan(&queries, &rows, &maxPage); err != nil {
		t.Fatal(err)
	}
	policies := countRows(f, `SELECT count(DISTINCT at) FROM policy_reads`)
	if queries != 63 || policies != 63 || rows != len(events) || maxPage != 16 {
		t.Fatalf("replay read %d payloads in %d queries (largest page %d), with %d policy queries", rows, queries, maxPage, policies)
	}
	actor := f.c.WithToken(token.Str("secret"))
	actor.Headers = map[string]string{"X-WrongEndpoint-Approval": authorizeAction(t, admin, "token", token.Str("id"), "create-replay", "/replays", body, 1000)}
	// The source changed outside the displayed page, without editing any configuration.
	sqlExec(f, `UPDATE source_events SET body='{"side":"right"}' WHERE id=$1`, events[999])
	changed := admin.Post("/replays/preview", body).Want(200)
	if changed.Map()["delivery_count"] != float64(1000) || preview.Str("replay_set") == changed.Str("replay_set") {
		t.Fatal("same-count substitution missing from digest")
	}
	actor.Post("/replays", body).Want(403)
	if countRows(f, `SELECT count(*) FROM deliveries`) != 0 {
		t.Fatal("unreviewed substitution was queued")
	}
	for i := 0; i < 5; i++ {
		f.route(ep, []string{left}, map[string]any{"name": fmt.Sprint("extra", i)})
	}
	sqlExec(f, `TRUNCATE reads`)
	admin.Post("/replays/preview", body).Want(422)
	if countRows(f, `SELECT count(*) FROM reads`) > 848 {
		t.Fatal("planner read beyond the page containing the delivery limit")
	}
}

func TestProtectedComputationLiveSummaryScopes(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, url := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"hidden"}}, "request_schema": map[string]any{"properties": map[string]any{"hidden": map[string]string{"const": "one"}}}})
	_, a := send(t, url, `{"hidden":"one"}`, nil)
	_, b := send(t, url, `{"hidden":"two"}`, nil)
	token := f.c.Post("/tokens", map[string]any{"name": "events only", "scopes": []string{"events:read"}}).Want(201).Str("secret")
	for _, row := range f.c.WithToken(token).Get("/events").Want(200).Items() {
		if row["schema_status"] != "skipped" {
			t.Fatal("list disclosed protected schema verdict")
		}
	}
	for _, query := range []string{"", "?types=event,delivery"} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		req, _ := http.NewRequestWithContext(ctx, "GET", f.env.BaseURL+"/api/v1/stream"+query, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		// One connection and transaction orders the notifications before the event barrier.
		sqlExec(f, `SELECT pg_notify('we_deliveries',$1), pg_notify('we_events',$2)`, f.c.Workspace+"|"+ids.New()+":succeeded", f.c.Workspace+"|"+a+","+b)
		seen := map[string]bool{}
		scanner := bufio.NewScanner(resp.Body)
		for len(seen) < 2 && scanner.Scan() {
			line := scanner.Text()
			if line == "event: delivery" {
				t.Fatal("delivery disclosed to events-only stream")
			}
			if strings.HasPrefix(line, "data: ") {
				var ev api.Event
				if json.Unmarshal([]byte(line[6:]), &ev) == nil && (ev.ID == a || ev.ID == b) {
					if ev.SchemaStatus != "skipped" {
						t.Fatal("live schema verdict disclosed")
					}
					seen[ev.ID] = true
				}
			}
		}
		resp.Body.Close()
		cancel()
		if len(seen) != 2 {
			t.Fatal("event barrier missing")
		}
	}
}

func TestPrincipalProjectQuotaSmallPool(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api"; c.DBMaxConns = 3 }})
	start := make(chan struct{})
	results := make(chan *testutil.Resp, 6)
	for i := 0; i < 6; i++ {
		go func() { <-start; results <- f.c.Post("/projects", map[string]string{"name": fmt.Sprint("project", i)}) }()
	}
	close(start)
	for i := 0; i < 6; i++ {
		select {
		case r := <-results:
			r.Want(201)
		case <-time.After(7 * time.Second):
			t.Fatal("concurrent project creation exhausted pool")
		}
	}
}

func TestMandatoryAuditDestinationSnapshot(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	first, next := newSink(t), newSink(t)
	d := f.destination("reviewed", first.URL, map[string]any{"auth": map[string]string{"type": "bearer", "token": "first-fixture"}})
	// Pause the destination metadata read after its statement snapshot is fixed.
	sqlExec(f, `ALTER TABLE destination_state RENAME TO physical_state;
    CREATE FUNCTION pause_read(v integer) RETURNS integer LANGUAGE plpgsql AS $$ BEGIN
        PERFORM pg_advisory_xact_lock(1729,42); RETURN v; END $$;
    CREATE VIEW destination_state AS SELECT destination_id,workspace_id,rate_tat,
        pause_read(consecutive_failures) AS consecutive_failures,last_success_at,last_failure_at,last_error FROM physical_state`)
	ctx := t.Context()
	tx, err := f.env.App.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(1729,42)`); err != nil {
		t.Fatal(err)
	}
	result := make(chan *testutil.Resp, 1)
	go func() { result <- f.c.Post("/destinations/"+d+"/test", nil) }()
	testutil.Eventually(t, 5*time.Second, "destination snapshot", func() bool {
		return countRows(f, `SELECT count(*) FROM pg_locks WHERE database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND locktype='advisory' AND classid=1729 AND objid=42 AND NOT granted`) > 0
	})
	if _, err = tx.Exec(ctx, `UPDATE destinations SET url=$2,auth_type='none',auth_ciphertext=NULL WHERE id=$1`, d, next.URL); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	(<-result).Want(409)
	f.c.Post("/destinations/"+d+"/test", nil).Want(200)
	if first.Count() != 0 || next.Count() != 1 || next.Requests()[0].Header.Get("Authorization") != "" {
		t.Fatal("mixed destination and credential versions")
	}
	if countRows(f, `SELECT count(DISTINCT detail->>'dispatch_version') FROM audit_log WHERE action='destination.test'`) != 2 {
		t.Fatal("audit did not bind destination versions")
	}
}

func TestBoundApprovalHistoricalUpgrade(t *testing.T) {
	ctx := t.Context()
	dbURL := testutil.NewDatabase(t)
	pool, err := db.Connect(ctx, dbURL, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE schema_migrations(version integer PRIMARY KEY,name text NOT NULL,applied_at timestamptz NOT NULL DEFAULT now())`)
	migrations, err := db.Migrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.Version > 15 {
			break
		}
		exec(m.SQL)
		exec(`INSERT INTO schema_migrations(version,name) VALUES ($1,$2)`, m.Version, m.Name)
	}
	ws, user, tc, plain, run := ids.New(), ids.New(), ids.New(), ids.New(), ids.New()
	exec(`INSERT INTO workspaces(id,name) VALUES ($1,'upgrade')`, ws)
	exec(`INSERT INTO users(id,email,password_hash) VALUES($1,'upgrade@example.org','fixture')`, user)
	exec(`INSERT INTO action_approvals(nonce_hash,workspace_id,approver_id,actor_kind,actor_id,operation,path,body_hash,revision,budget,expires_at)
        VALUES ('old',$1,$2,'user',$2,'create-mock','/mocks','fixture',1,1,now()+interval '1 minute')`, ws, user)
	exec(`INSERT INTO test_cases(id,workspace_id,name,target,request,assertions,source_event_id) VALUES ($1,$2,'legacy','{}','{}','[{"type":"status","value":"204"}]',$3),
        ($4,$2,'plain','{}','{}','[]',NULL)`, tc, ws, ids.New(), plain)
	exec(`INSERT INTO test_runs(id,workspace_id,test_case_id,status) VALUES($1,$2,$3,'passed')`, run, ws, tc)
	ep, dest, event, dead, pending := ids.New(), ids.New(), ids.New(), ids.New(), ids.New()
	sink := newSink(t)
	exec(`UPDATE test_cases SET target=jsonb_build_object('type','destination','id',$2::text),request='{"method":"POST"}' WHERE id=$1`, plain, dest)
	exec(`INSERT INTO endpoints(id,workspace_id,name,token,verification) VALUES($1,$2,'legacy','legacy-token','{"provider":"github"}')`, ep, ws)
	exec(`INSERT INTO endpoint_secrets(id,workspace_id,endpoint_id,label,ciphertext)
		SELECT gen_random_uuid(),$1,$2,'legacy','legacy' FROM generate_series(1,6)`, ws, ep)
	exec(`INSERT INTO destinations(id,workspace_id,name,url,verification_code) VALUES($1,$2,'legacy',$3,'fixture')`, dest, ws, sink.URL)
	exec(`INSERT INTO destination_state(destination_id,workspace_id) VALUES($1,$2)`, dest, ws)
	exec(`INSERT INTO events(id,workspace_id,endpoint_id,source,received_at,method,path,headers,body,body_size)
		VALUES($1,$2,$3,'endpoint',now(),'POST','/','[]','{}',2)`, event, ws, ep)
	exec(`INSERT INTO deliveries(id,workspace_id,event_id,destination_id,trigger,status,max_attempts,next_attempt_at,deadline_at)
		VALUES($1,$2,$3,$4,'replay','dead',1,now(),now()+interval '1 day'),
		      ($5,$2,$3,$4,'replay','pending',1,now(),now()+interval '1 day')`, dead, ws, event, dest, pending)
	// Older writers recorded receiver bytes and assertions without credential provenance.
	oldReceiver := ids.New()
	exec(`INSERT INTO test_runs(id,workspace_id,test_case_id,status,target_label,duration_ms,results,response,error)
		VALUES($1,$2,$3,'passed','destination legacy',87,'[{"actual":"historical-echo"}]','{"status":209,"body":{"data":"historical-echo"}}','historical-echo')`, oldReceiver, ws, plain)
	// Keep a reader connection (and its cached statement) across the upgrade.
	reader, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Release()
	const readResponse = `SELECT response IS NULL FROM test_runs WHERE workspace_id=$1 AND id=$2`
	var hidden bool
	if err := reader.QueryRow(ctx, readResponse, ws, oldReceiver).Scan(&hidden); err != nil || hidden {
		t.Fatalf("missing receiver fixture: %v", err)
	}
	applied, err := db.Migrate(ctx, pool, testutil.BaseConfig("").SecretKey)
	var version int
	if queryErr := reader.QueryRow(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version); queryErr != nil ||
		version != 15 || !errors.Is(err, db.ErrCutoverClosed) || len(applied) != 0 {
		t.Fatalf("ordinary upgrade advanced the historical schema: %d, %v, %v, %v", version, applied, err, queryErr)
	}
	if err := reader.QueryRow(ctx, readResponse, ws, oldReceiver).Scan(&hidden); err != nil || hidden {
		t.Fatalf("refused upgrade changed the historical response: %v", err)
	}
	// Execute the historical migrations as fixture SQL to test cached-reader
	// compatibility. The Docker drill separately verifies their signed entry point.
	for _, m := range migrations[15:19] {
		exec(m.SQL)
		exec(`INSERT INTO schema_migrations(version,name) VALUES($1,$2)`, m.Version, m.Name)
	}
	if err := reader.QueryRow(ctx, readResponse, ws, oldReceiver).Scan(&hidden); err != nil || !hidden {
		t.Fatalf("cached previous reader did not protect the response: %v", err)
	}
	// Check the projection before the remaining execution migrations.
	var unclassified bool
	if err := reader.QueryRow(ctx, `SELECT source_event_id IS NOT NULL AND capture_input IS NULL
		AND assertions='[{"type":"status","value":"204"}]'::jsonb
		FROM test_cases WHERE workspace_id=$1 AND id=$2`, ws, tc).Scan(&unclassified); err != nil || !unclassified {
		t.Fatalf("historical capture classification or assertions lost: %v", err)
	}
	if err := reader.QueryRow(ctx, `SELECT capture_policy IS NULL FROM test_runs
		WHERE workspace_id=$1 AND id=$2`, ws, run).Scan(&unclassified); err != nil || !unclassified {
		t.Fatalf("historical run acquired a capture policy: %v", err)
	}
	var grants int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM action_approvals`).Scan(&grants); err != nil || grants != 0 {
		t.Fatal("historical self-approval survived")
	}
	// Advance the fixture so the assertions below can inspect the current API.
	for _, m := range migrations[19:] {
		exec(m.SQL)
		exec(`INSERT INTO schema_migrations(version,name) VALUES($1,$2)`, m.Version, m.Name)
	}
	exec(`UPDATE execution_cutover SET bootstrap_generation=gen_random_uuid()`)
	applied, err = db.Migrate(ctx, pool, testutil.BaseConfig("").SecretKey)
	if err != nil || len(applied) != 0 {
		t.Fatalf("reapplied on restart: %v %v", applied, err)
	}
	f := newFixture(t, testutil.Options{DBURL: dbURL})
	captured, err := f.env.App.Store.GetTestCase(ctx, ws, tc)
	if err != nil || captured.CaptureInput != "unknown" || len(captured.Assertions) != 0 {
		t.Fatalf("missing-source capture was not scrubbed: %v", err)
	}
	ordinary, err := f.env.App.Store.GetTestCase(ctx, ws, plain)
	if err != nil || ordinary.CaptureInput != "" {
		t.Fatalf("ordinary case reclassified: %v", err)
	}
	if _, err := f.env.App.Store.GetTestRun(ctx, ws, run); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing-source capture run was not removed: %v", err)
	}
	owner := f.c.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"]
	exec(`INSERT INTO memberships(workspace_id,user_id,role) VALUES($1,$2,'owner')`, ws, owner)
	f.c.Workspace = ws
	f.waitDeliveries("&event_id="+event, "cancelled", 1, 5*time.Second)
	reviewer := invite(t, f.env, f.c, "legacy-reviewer@example.org", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "retry", "scopes": []string{"deliveries:write"}, "approval_required": true}).Want(201)
	actor := f.c.WithToken(token.Str("secret"))
	for _, id := range []string{dead, pending} {
		path := "/deliveries/" + id + "/retry"
		actor.Headers = map[string]string{"X-WrongEndpoint-Approval": authorizeAction(t, reviewer, "token", token.Str("id"), "retry-delivery", path, nil, 1)}
		r := actor.Post(path, nil).Want(409)
		if r.Code() != "reviewed_replay_required" {
			t.Fatal("missing replay remediation")
		}
	}
	if sink.Count() != 0 || countRows(f, `SELECT count(*) FROM delivery_attempts`) != 0 {
		t.Fatal("unreviewed historical replay dispatched")
	}
	for _, path := range []string{"/test-runs/" + oldReceiver, "/test-runs?test_case_id=" + plain, "/test-cases/" + plain + "?reveal=true"} {
		r := f.c.Get(path).Want(200)
		if bytes.Contains(r.Raw, []byte("historical-echo")) || bytes.Contains(r.Raw, []byte(`"status":209`)) || !bytes.Contains(r.Raw, []byte("Historical receiver credentials are unknown")) {
			t.Fatal("historical receiver result was not protected")
		}
	}
	// The 1edf527d reader selects these fields directly from test_runs.
	const previousColumns = `id, test_case_id, test_name, status, runner, target_label, duration_ms, results, response, error, actor_label, created_at`
	const shared = `NOT EXISTS (SELECT 1 FROM test_cases c WHERE c.workspace_id=test_runs.workspace_id
		AND c.id=test_runs.test_case_id AND c.source_event_id IS NOT NULL AND (c.capture_input IS DISTINCT FROM 'projected'
		OR test_runs.capture_policy IS NULL OR test_runs.capture_policy IS DISTINCT FROM test_capture_policy(c)))`
	for _, q := range []struct{ name, query, id string }{
		{"detail", `SELECT ` + previousColumns + `, ` + shared + ` AS shared FROM test_runs WHERE workspace_id=$1 AND id=$2`, oldReceiver},
		{"history", `SELECT ` + previousColumns + ` FROM test_runs WHERE workspace_id=$1 AND test_case_id=$2 AND ` + shared + ` ORDER BY id DESC`, plain},
		{"latest", `SELECT DISTINCT ON (test_case_id) ` + previousColumns + ` FROM test_runs WHERE workspace_id=$1 AND test_case_id=$2 AND ` + shared + ` ORDER BY test_case_id,id DESC`, plain},
	} {
		var safe bool
		err := reader.QueryRow(ctx, `SELECT id=$3 AND status='error' AND duration_ms=0 AND results='[]' AND response IS NULL
			AND error LIKE 'Historical receiver credentials are unknown.%' FROM (`+q.query+`) previous_reader`, ws, q.id, oldReceiver).Scan(&safe)
		if err != nil || !safe {
			t.Errorf("previous %s reader did not return the protected history: %v", q.name, err)
		}
	}
	// A writer still using the old INSERT must receive the same projection
	// immediately. Retention must remove the underlying row as well.
	late := ids.New()
	err = reader.QueryRow(ctx, `INSERT INTO test_runs(id,workspace_id,test_case_id,status,target_label,results,response,error,created_at)
		VALUES ($1,$2,$3,'passed','destination legacy','[{"actual":"fixture-echo"}]','{"status":209}','fixture-echo',now()-interval '60 days')
		RETURNING response_protected AND status='error' AND duration_ms=0 AND results='[]' AND response IS NULL
			AND error LIKE 'Historical receiver credentials are unknown.%'`, late, ws, plain).Scan(&hidden)
	if err != nil || !hidden {
		t.Fatalf("previous writer received raw output: %v", err)
	}
	tag, err := reader.Exec(ctx, `DELETE FROM test_runs WHERE created_at < now()-interval '59 days'`)
	if err != nil || tag.RowsAffected() != 1 || countRows(f, `SELECT count(*) FROM stored_test_runs WHERE id=$1`, late) != 0 {
		t.Fatalf("retention failed to remove the expired result: %v", err)
	}
	if len(f.c.Get("/test-runs?test_case_id="+plain+"&status=passed").Want(200).Items()) != 0 {
		t.Fatal("historical status influenced the visible filter")
	}
	if _, err := f.env.App.Store.ActiveEndpointSecrets(ctx, ws, ep); !errors.Is(err, store.ErrActiveSecretLimit) {
		t.Fatal("over-limit installation did not fail closed before decryption")
	}
	if status, id := send(t, f.env.BaseURL+"/in/legacy-token", "{}", nil); status != 503 || id != "" {
		t.Fatal("over-limit source admitted a capture")
	}
	secretPath := "/endpoints/" + ep + "/secrets"
	before := f.c.Get(secretPath).Want(200).Raw
	overlap := f.c.Post(secretPath, map[string]any{"secret": "overlap", "expire_others_in_hours": 1}).Want(422)
	if overlap.Code() != "limit_exceeded" || !strings.Contains(overlap.Str("detail"), "zero hours of overlap") {
		t.Fatal("missing positive-overlap remediation")
	}
	if !bytes.Equal(before, f.c.Get(secretPath).Want(200).Raw) {
		t.Fatal("failed rotation changed the historical keys")
	}
	f.c.Post(secretPath, map[string]any{"secret": "new-key", "expire_others_in_hours": 0}).Want(201)
	keys, err := f.env.App.Store.ActiveEndpointSecrets(ctx, ws, ep)
	if err != nil || len(keys) != 1 || keys[0].Value != "new-key" {
		t.Fatal("immediate rotation did not restore bounded verification")
	}

}

func TestBoundApprovalVolatileRoutedSet(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	admin := invite(t, f.env, f.c, "clock-reviewer@example.org", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "clock", "approval_required": true, "scopes": []string{"*"}}).Want(201)
	ep, url := f.endpoint(nil)
	_, event := send(t, url, "{}", nil)
	sink := newSink(t)
	first, second := f.destination("before", sink.URL, nil), f.destination("after", sink.URL, nil)
	boundary := time.Now().UTC().Add(2 * time.Second)
	cutoff := fmt.Sprintf("timestamp(%q)", boundary.Format(time.RFC3339Nano))
	f.route(ep, []string{first}, map[string]any{"filter": map[string]string{"expression": "now() < " + cutoff}})
	f.route(ep, []string{second}, map[string]any{"filter": map[string]string{"expression": "now() >= " + cutoff}})
	body := api.ReplayInput{EventIDs: []string{event}, Target: "routes"}
	preview := admin.Post("/replays/preview", body).Want(200)
	if preview.Map()["delivery_count"] != float64(1) || !bytes.Contains(preview.Raw, []byte(first)) {
		t.Fatal("wrong destination in first plan")
	}
	request, _ := json.Marshal(body)
	rev := admin.Get("/agent-approvals/revision").Want(200).Map()["revision"]
	nonce := admin.Post("/agent-approvals", map[string]any{"revision": rev, "replay_set": preview.Str("replay_set"), "actor_kind": "token", "actor_id": token.Str("id"), "operation": "create-replay", "path": "/replays", "request_body": string(request), "budget": 1}).Want(200).Str("nonce")
	<-time.After(time.Until(boundary))
	after := admin.Post("/replays/preview", body).Want(200)
	if after.Map()["delivery_count"] != float64(1) || !bytes.Contains(after.Raw, []byte(second)) {
		t.Fatal("fixture did not substitute the receiver")
	}
	actor := f.c.WithToken(token.Str("secret"))
	actor.Headers = map[string]string{"X-WrongEndpoint-Approval": nonce}
	actor.Post("/replays", body).Want(403)
	if countRows(f, `SELECT count(*) FROM deliveries`) != 0 || sink.Count() != 0 || admin.Get("/agent-approvals/revision").Want(200).Map()["revision"] != rev {
		t.Fatal("changed resolved set escaped an unchanged revision")
	}
}

func TestProtectedComputationProjectedTargetPolicy(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, source := f.endpoint(nil)
	ep, _ := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"hidden"}}})
	_, event := send(t, source, `{"hidden":"target-private"}`, nil)
	tc := f.c.Post("/events/"+event+"/test-case", map[string]any{"target": api.TestTarget{Type: "endpoint", ID: strings.ToUpper(ep)}}).Want(201).Str("id")
	res := f.c.Post("/test-cases/"+tc+"/run", map[string]any{}).Want(200)
	echo := res.Map()["response"].(map[string]any)["event_id"].(string)
	captured := f.c.Get("/events/" + echo + "?reveal=true").Want(200).Raw
	if bytes.Contains(captured, []byte("target-private")) || !bytes.Contains(captured, []byte("[REDACTED]")) {
		t.Fatal("equivalent target ID bypassed the target input policy")
	}
}
