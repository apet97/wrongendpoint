package integration

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestBoundApprovalWorkerCompatibility(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	_, url := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"private"}}})
	_, event := send(t, url, `{"private":"fixture-marker","visible":true}`, nil)
	sink := newSink(t)
	d := f.destination("pinned", sink.URL, nil)
	replay := f.c.Post("/replays", api.ReplayInput{EventIDs: []string{event}, DestinationID: d}).Want(201).Str("id")
	// The UPDATE ... RETURNING used by the a7be870 worker. Only returned rows
	// can acquire attempt records or reach that worker's executor.
	rows, err := f.env.App.Pool.Query(t.Context(), `UPDATE deliveries d SET status = 'running', attempt_count = d.attempt_count + 1,
			lease_owner = $2, lease_expires_at = now() + $3::interval, updated_at = now()
			WHERE d.id IN (
				SELECT id FROM deliveries WHERE destination_id = $1 AND status = 'pending' AND next_attempt_at <= now()
				ORDER BY next_attempt_at, id LIMIT $4 FOR NO KEY UPDATE SKIP LOCKED)
			RETURNING d.id, d.workspace_id, d.event_id, d.attempt_count, d.max_attempts, d.deadline_at, d.created_at, d.transform,
				d.request_override, d.body_override`, d, "previous-worker", "1 minute", 10)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("previous worker acquired a reviewed replay")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	f.waitDeliveries("&replay_id="+replay, "succeeded", 1, 5*time.Second)
	r := sink.Requests()
	if len(r) != 1 || bytes.Contains(r[0].Body, []byte("fixture-marker")) || !bytes.Contains(r[0].Body, []byte("visible")) {
		t.Fatal("current worker did not send the reviewed projection")
	}
}

func TestProtectedComputationSuiteRelease(t *testing.T) {
	for _, change := range []string{"policy", "principal"} {
		t.Run(change, func(t *testing.T) {
			f := newFixture(t, testutil.Options{})
			first, second := newSink(t), newSink(t)
			ep, url := f.endpoint(nil)
			_, event := send(t, url, `{"private":"fixture-marker"}`, nil)
			first.setHandler(func(_ int, r received) (int, string, time.Duration) { return 200, string(r.Body), 0 })
			tc := f.c.Post("/events/"+event+"/test-case", map[string]any{"target": api.TestTarget{Type: "destination", ID: f.destination("first", first.URL, nil)}}).Want(201).Str("id")
			last := destinationCase(f, f.destination("last", second.URL, nil))
			token := f.c.Post("/tokens", map[string]any{"name": "runner", "scopes": []string{"tests:write"}}).Want(201)
			second.setHandler(func(_ int, _ received) (int, string, time.Duration) {
				var err error
				if change == "policy" {
					_, err = f.env.App.Pool.Exec(t.Context(), `UPDATE endpoints SET redaction='{"json_fields":["private"]}' WHERE id=$1`, ep)
				} else {
					_, err = f.env.App.Pool.Exec(t.Context(), `UPDATE api_tokens SET revoked_at=now() WHERE id=$1`, token.Str("id"))
				}
				if err != nil {
					t.Error(err)
				}
				return 200, "ok", 0
			})
			r := f.c.WithToken(token.Str("secret")).Post("/test-runs", api.TestSuiteInput{TestCaseIDs: []string{tc, last}})
			if first.Count() != 1 || second.Count() != 1 || bytes.Contains(r.Raw, []byte("fixture-marker")) || bytes.Contains(r.Raw, []byte(`"passed":`)) {
				t.Fatal("suite released stale bytes or aggregate results")
			}
			if change == "policy" {
				r.Want(403)
			} else {
				r.Want(401)
			}
		})
	}
}

func TestProtectedComputationDeletedSourceReveal(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, url := f.endpoint(nil)
	_, event := send(t, url, "fixture-marker", nil)
	sink := newSink(t)
	sink.setHandler(func(_ int, r received) (int, string, time.Duration) { return 200, string(r.Body), 0 })
	tc := f.c.Post("/events/"+event+"/test-case", map[string]any{"target": api.TestTarget{Type: "destination", ID: f.destination("echo", sink.URL, nil)}}).Want(201).Str("id")
	run := f.c.Post("/test-cases/"+tc+"/run", map[string]any{}).Want(200)
	if !bytes.Contains(run.Raw, []byte("fixture-marker")) {
		t.Fatal("missing visible fixture")
	}
	sqlExec(f, `DELETE FROM events WHERE id=$1`, event)
	for _, path := range []string{"/test-runs/" + run.Str("id"), "/test-cases/" + tc + "?reveal=true"} {
		r := f.c.Get(path)
		if bytes.Contains(r.Raw, []byte("fixture-marker")) {
			t.Fatal("deleted source revealed at " + path)
		}
		r.Want(404)
	}
}

func TestProtectedComputationDestinationEcho(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	const marker = "fixture-test-credential"
	sink.setHandler(func(_ int, r received) (int, string, time.Duration) {
		if r.Header.Get("X-Ordinary") != marker {
			t.Error("fixture credential missing")
		}
		return 209, r.Header.Get("X-Ordinary"), 0
	})
	d := f.destination("echo", sink.URL, map[string]any{"auth": map[string]string{"type": "header", "header": "X-Ordinary", "value": marker}})
	tc := destinationCase(f, d)
	direct := f.c.Post("/destinations/"+d+"/test", nil).Want(200)
	run := f.c.Post("/test-cases/"+tc+"/run", map[string]any{}).Want(200)
	reader := f.c.WithToken(f.c.Post("/tokens", map[string]any{"name": "reader", "scopes": []string{"tests:read"}}).Want(201).Str("secret"))
	f.c.Patch("/destinations/"+d, map[string]any{"auth": map[string]string{"type": "none"}}).Want(200)
	for _, r := range []*testutil.Resp{direct, run, reader.Get("/test-runs/" + run.Str("id")).Want(200), reader.Get("/test-runs").Want(200), reader.Get("/test-cases/" + tc).Want(200)} {
		if strings.Contains(string(r.Raw), marker) || bytes.Contains(r.Raw, []byte(`"status":209`)) {
			t.Fatal("receiver-controlled data escaped")
		}
	}
	if direct.Str("error_kind") != "protected_response" || run.Map()["response_protected"] != true ||
		len(run.Map()["results"].([]any)) != 0 || run.Map()["status"] != "error" || sink.Count() != 2 {
		t.Fatal("protected response influenced assertions")
	}
	if countRows(f, `SELECT count(*) FROM test_runs WHERE response_protected AND response IS NULL AND results='[]' AND duration_ms=0`) != 1 {
		t.Fatal("stored receiver result contains observations")
	}
	sink.setHandler(func(_ int, _ received) (int, string, time.Duration) { return 209, marker, 0 })
	f.c.Patch("/destinations/"+d, map[string]any{"url": sink.URL + "?api_key=" + marker}).Want(200)
	if r := f.c.Post("/destinations/"+d+"/test", nil).Want(200); r.Str("error_kind") != "protected_response" || bytes.Contains(r.Raw, []byte(marker)) {
		t.Fatal("credential-bearing query did not protect the receiver response")
	}
}

func TestPrincipalSigningKeyBudget(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, _ := f.endpoint(nil)
	path := "/endpoints/" + ep + "/secrets"
	for i := 0; i < 4; i++ {
		f.c.Post(path, map[string]any{"secret": fmt.Sprint("key-", i), "expire_others_in_hours": 24}).Want(201)
	}
	const writers = 6
	start := make(chan struct{})
	out := make(chan *testutil.Resp, writers)
	for i := 0; i < writers; i++ {
		go func() {
			<-start
			secret := map[string]any{"secret": fmt.Sprint("concurrent-", i)}
			if i%2 == 0 {
				secret["expire_others_in_hours"] = 24
			}
			out <- f.c.Post(path, secret)
		}()
	}
	close(start)
	created := 0
	for range writers {
		r := <-out
		if r.Status == 201 {
			created++
		} else {
			r.Want(422)
			if r.Code() != "limit_exceeded" {
				t.Fatal("missing limit error")
			}
		}
	}
	if created != 1 {
		t.Fatalf("accepted %d additions with one slot", created)
	}
	f.c.Post(path, map[string]any{"secret": "immediate", "expire_others_in_hours": 0}).Want(201)
	if n := countRows(f, `SELECT count(*) FROM endpoint_secrets WHERE endpoint_id=$1 AND (expires_at IS NULL OR expires_at>now())`, ep); n != 1 {
		t.Fatal("immediate rotation did not retire active keys")
	}
}

func TestBoundApprovalConcurrentRetry(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	sink := newSink(t)
	ep, url := f.endpoint(nil)
	f.route(ep, []string{f.destination("target", sink.URL, nil)}, nil)
	_, event := send(t, url, "{}", nil)
	id := f.deliveries("&event_id=" + event)[0]["id"].(string)
	f.c.Post("/deliveries/"+id+"/cancel", nil).Want(200)

	// Hold the event until both requests have passed the initial HTTP status
	// check and reached the retry transaction.
	ctx := t.Context()
	tx, err := f.env.App.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT id FROM events WHERE id=$1 FOR UPDATE`, event); err != nil {
		t.Fatal(err)
	}
	out := make(chan *testutil.Resp, 2)
	for range 2 {
		go func() { out <- f.c.Post("/deliveries/"+id+"/retry", nil) }()
	}
	testutil.Eventually(t, 5*time.Second, "both retry transactions", func() bool {
		n, err := testutil.BlockedQueries(ctx, f.env.App.Pool, tx, "%FOR KEY SHARE OF ev%")
		if err != nil {
			t.Fatal(err)
		}
		return n == 2
	})
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	queued := 0
	for range 2 {
		r := <-out
		if r.Status == 200 {
			queued++
		} else if r.Want(409).Code() != "not_retryable" || bytes.Contains(r.Raw, []byte("replay")) {
			t.Errorf("unexpected retry conflict: %s", r.Raw)
		}
	}
	if queued != 1 || countRows(f, `SELECT manual_retries FROM deliveries WHERE id=$1 AND status='pending'`, id) != 1 ||
		countRows(f, `SELECT count(*) FROM audit_log WHERE action='delivery.retry' AND target_id=$1`, id) != 1 {
		t.Fatal("expected one queued and audited retry")
	}
}
