package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestDeliverySuccessTransformAndHistory(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	sink.setHandler(func(_ int, r received) (int, string, time.Duration) {
		return 200, fmt.Sprintf(`{"outcome":{"detail":%q}}`, r.Header.Get("Authorization")+r.Header.Get("Webhook-Signature")), 0
	})
	epID, epURL := f.endpoint(nil)
	plain := f.destination("plain", sink.URL+"/plain", map[string]any{"auth": map[string]any{"type": "bearer", "token": "s3cr3t-token-value"}})
	shaped := f.destination("shaped", sink.URL+"/shaped", map[string]any{"auth": map[string]any{"type": "hmac", "secret": "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"}})
	f.route(epID, []string{plain}, nil)
	f.route(epID, []string{shaped}, map[string]any{
		"filter":    map[string]any{"body": []map[string]any{{"name": "type", "op": "equals", "value": "order.created"}}},
		"transform": map[string]any{"method": "PUT", "set_headers": map[string]string{"X-Order": "{{ body.id }}"}, "body_expression": `{"order": body.id, "cents": body.total}`}})

	body := `{"type":"order.created","id":"ord_1","total":4250}`
	status, eventID := send(t, epURL+"/sub/path?x=1", body, map[string]string{"X-Custom": "kept", "Authorization": "Bearer inbound"})
	if status != 200 || eventID == "" {
		t.Fatalf("ingest: %d %q", status, eventID)
	}
	done := f.waitDeliveries("&event_id="+eventID, "succeeded", 2, 10*time.Second)

	var gotPlain, gotShaped *received
	for _, r := range sink.Requests() {
		r := r
		if strings.HasPrefix(r.Path, "/plain") {
			gotPlain = &r
		} else {
			gotShaped = &r
		}
	}
	if gotPlain == nil || gotShaped == nil {
		t.Fatalf("both destinations must receive the event: %+v", sink.Requests())
	}
	if string(gotPlain.Body) != body || gotPlain.Method != "POST" || gotPlain.Header.Get("X-Custom") != "kept" {
		t.Errorf("plain forward altered the request: %s %q", gotPlain.Method, gotPlain.Body)
	}
	if gotPlain.Header.Get("Authorization") != "Bearer s3cr3t-token-value" {
		t.Errorf("destination auth must replace the inbound Authorization header, got %q", gotPlain.Header.Get("Authorization"))
	}
	if gotPlain.Header.Get("X-Wrongendpoint-Event-Id") != eventID || gotPlain.DeliveryID == "" || gotPlain.Attempt != "1" {
		t.Errorf("identity headers missing: %v", gotPlain.Header)
	}
	var shapedBody map[string]any
	json.Unmarshal(gotShaped.Body, &shapedBody) //nolint:errcheck
	if gotShaped.Method != "PUT" || shapedBody["order"] != "ord_1" || shapedBody["cents"] != float64(4250) || gotShaped.Header.Get("X-Order") != "ord_1" {
		t.Errorf("transform not applied: %s %s %v", gotShaped.Method, gotShaped.Body, gotShaped.Header)
	}
	if gotShaped.Header.Get("Webhook-Id") != gotShaped.DeliveryID || !strings.HasPrefix(gotShaped.Header.Get("Webhook-Signature"), "v1,") {
		t.Errorf("standard webhooks signature missing: %v", gotShaped.Header)
	}

	for _, d := range done {
		detail := f.c.Get("/deliveries/" + d["id"].(string)).Want(200).Map()
		attempts := detail["attempts"].([]any)
		if len(attempts) != 1 {
			t.Fatalf("want 1 attempt, got %d", len(attempts))
		}
		a := attempts[0].(map[string]any)
		if a["status"] != "succeeded" || a["response_status"] != nil || a["response_body"] != nil {
			t.Errorf("attempt record: %v", a)
		}
		raw, _ := json.Marshal(a["request_headers"])
		if strings.Contains(string(raw), "s3cr3t-token-value") || strings.Contains(string(raw), "Bearer inbound") {
			t.Errorf("credentials leaked into the attempt record: %s", raw)
		}
	}
}

func TestRetryBackoffThenSuccess(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	sink.setHandler(func(n int, _ received) (int, string, time.Duration) {
		if n < 3 {
			return 503, "busy", 0
		}
		return 200, "ok", 0
	})
	epID, epURL := f.endpoint(nil)
	f.route(epID, []string{f.destination("flaky", sink.URL, map[string]any{"retry_policy": fastRetry(5)})}, nil)
	_, eventID := send(t, epURL, `{}`, nil)
	d := f.waitDeliveries("&event_id="+eventID, "succeeded", 1, 10*time.Second)[0]
	if d["attempt_count"] != float64(3) {
		t.Fatalf("want 3 attempts, got %v", d["attempt_count"])
	}
	detail := f.c.Get("/deliveries/" + d["id"].(string)).Want(200).Map()
	attempts := detail["attempts"].([]any)
	var starts []time.Time
	for i, raw := range attempts {
		a := raw.(map[string]any)
		ts, _ := time.Parse(time.RFC3339Nano, a["started_at"].(string))
		starts = append(starts, ts)
		wantStatus, wantRetry := "failed", true
		if i == 2 {
			wantStatus, wantRetry = "succeeded", false
		}
		if a["status"] != wantStatus || a["will_retry"] != wantRetry {
			t.Errorf("attempt %d: %v", i+1, a)
		}
	}
	if gap := starts[1].Sub(starts[0]); gap < 100*time.Millisecond {
		t.Errorf("second attempt came %s after the first; backoff is 100 ms", gap)
	}
	if gap := starts[2].Sub(starts[1]); gap < 200*time.Millisecond {
		t.Errorf("third attempt came %s after the second; backoff is 200 ms", gap)
	}
	reqs := sink.Requests()
	if reqs[0].DeliveryID != reqs[2].DeliveryID || reqs[0].Attempt != "1" || reqs[2].Attempt != "3" {
		t.Errorf("identity across retries: %+v", reqs)
	}
}

func TestDeadLetterManualRetryAndCancel(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	var mu sync.Mutex
	healthy := false
	sink.setHandler(func(int, received) (int, string, time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		if healthy {
			return 200, "ok", 0
		}
		return 500, "boom", 0
	})
	epID, epURL := f.endpoint(nil)
	f.route(epID, []string{f.destination("down", sink.URL, nil)}, nil)
	_, eventID := send(t, epURL, `{"n":1}`, nil)
	dead := f.waitDeliveries("&event_id="+eventID, "dead", 1, 10*time.Second)[0]
	id := dead["id"].(string)
	if dead["attempt_count"] != float64(3) || dead["last_status_code"] != float64(500) || !strings.Contains(dead["last_error"].(string), "maximum number of attempts") {
		t.Fatalf("dead letter: %v", dead)
	}
	if n := sink.Count(); n != 3 {
		t.Fatalf("destination must see exactly max_attempts requests, got %d", n)
	}
	sink404 := newSink(t)
	sink404.setHandler(func(int, received) (int, string, time.Duration) { return 404, "no", 0 })
	ep2, ep2URL := f.endpoint(nil)
	f.route(ep2, []string{f.destination("gone", sink404.URL, nil)}, nil)
	_, ev2 := send(t, ep2URL, `{}`, nil)
	d404 := f.waitDeliveries("&event_id="+ev2, "dead", 1, 10*time.Second)[0]
	if d404["attempt_count"] != float64(1) || sink404.Count() != 1 {
		t.Fatalf("404 must not be retried: %v", d404)
	}
	if code := f.c.Post("/deliveries/"+id+"/cancel", nil).Want(409).Code(); code != "not_cancellable" {
		t.Fatalf("cancel dead: %s", code)
	}
	mu.Lock()
	healthy = true
	mu.Unlock()
	f.c.Post("/deliveries/"+id+"/retry", nil).Want(200)
	ok := f.waitDeliveries("&event_id="+eventID, "succeeded", 1, 10*time.Second)[0]
	if ok["id"] != id || ok["attempt_count"] != float64(4) || ok["manual_retries"] != float64(1) {
		t.Fatalf("manual retry must continue the same delivery: %v", ok)
	}
	if code := f.c.Post("/deliveries/"+id+"/retry", nil).Want(409).Code(); code != "not_retryable" {
		t.Fatalf("retry succeeded: %s", code)
	}

	mu.Lock()
	healthy = false
	mu.Unlock()
	slowID := f.destination("slow-retry", sink.URL, map[string]any{"retry_policy": map[string]any{"max_attempts": 5, "initial_backoff_ms": 60000, "max_backoff_ms": 60000,
		"multiplier": 1, "jitter": 0, "max_age_seconds": 3600, "retry_on_status": []string{"5xx"}, "retry_on_network_error": true}})
	ep3, ep3URL := f.endpoint(nil)
	f.route(ep3, []string{slowID}, nil)
	before := sink.Count()
	_, ev3 := send(t, ep3URL, `{}`, nil)
	testutil.Eventually(t, 10*time.Second, "first failed attempt", func() bool {
		d := f.deliveries("&event_id=" + ev3)
		return len(d) == 1 && d[0]["status"] == "pending" && d[0]["attempt_count"] == float64(1)
	})
	pending := f.deliveries("&event_id=" + ev3)[0]["id"].(string)
	f.c.Post("/deliveries/"+pending+"/cancel", nil).Want(200)
	time.Sleep(400 * time.Millisecond)
	if d := f.c.Get("/deliveries/" + pending).Want(200).Map(); d["status"] != "cancelled" || sink.Count() != before+1 {
		t.Fatalf("cancelled delivery must stay cancelled without new attempts: %v (requests %d -> %d)", d["status"], before, sink.Count())
	}
}

func TestPauseResumeAndConcurrencyLimit(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	sink.setHandler(func(int, received) (int, string, time.Duration) { return 200, "ok", 120 * time.Millisecond })
	epID, epURL := f.endpoint(nil)
	dest := f.destination("limited", sink.URL, map[string]any{"max_concurrency": 2})
	f.route(epID, []string{dest}, nil)

	f.c.Patch("/destinations/"+dest, map[string]any{"paused": true}).Want(200)
	const n = 12
	for i := 0; i < n; i++ {
		send(t, epURL, fmt.Sprintf(`{"i":%d}`, i), nil)
	}
	time.Sleep(500 * time.Millisecond)
	if sink.Count() != 0 {
		t.Fatalf("a paused destination must receive nothing, got %d requests", sink.Count())
	}
	if d := f.c.Get("/destinations/" + dest).Want(200).Map(); d["health"].(map[string]any)["state"] != "paused" || d["health"].(map[string]any)["pending"] != float64(n) {
		t.Fatalf("paused health: %v", d["health"])
	}
	f.c.Patch("/destinations/"+dest, map[string]any{"paused": false}).Want(200)
	f.waitDeliveries("&destination_id="+dest, "succeeded", n, 15*time.Second)
	if max := sink.maxInFlight.Load(); max > 2 {
		t.Fatalf("per-destination concurrency limit 2 was exceeded: %d in flight", max)
	}
	if sink.Count() != n {
		t.Fatalf("want %d requests, got %d", n, sink.Count())
	}
}

func TestDestinationRateLimit(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	epID, epURL := f.endpoint(nil)
	dest := f.destination("rated", sink.URL, map[string]any{"rate_limit_per_sec": 5, "max_concurrency": 50})
	f.route(epID, []string{dest}, nil)
	const n = 20
	start := time.Now()
	for i := 0; i < n; i++ {
		send(t, epURL, `{}`, nil)
	}
	f.waitDeliveries("&destination_id="+dest, "succeeded", n, 20*time.Second)
	elapsed := time.Since(start)
	if elapsed < 2800*time.Millisecond {
		t.Fatalf("rate limit of 5/s not honored: %d deliveries in %s", n, elapsed)
	}
}

func TestConcurrentEnginesDoNotDuplicate(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	sink.setHandler(func(int, received) (int, string, time.Duration) { return 200, "ok", 15 * time.Millisecond })
	epID, epURL := f.endpoint(nil)
	destA := f.destination("a", sink.URL+"/a", map[string]any{"max_concurrency": 3})
	destB := f.destination("b", sink.URL+"/b", map[string]any{"max_concurrency": 3})
	f.route(epID, []string{destA, destB}, nil)

	for i := 0; i < 3; i++ {
		testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }, Quiet: true})
	}
	const n = 150
	var wg sync.WaitGroup
	for w := 0; w < 10; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < n/10; i++ {
				send(t, epURL, `{}`, nil)
			}
		}()
	}
	wg.Wait()
	f.waitDeliveries("", "succeeded", 200, 30*time.Second)
	testutil.Eventually(t, 30*time.Second, "all deliveries", func() bool {
		var total int
		f.env.App.Pool.QueryRow(context.Background(), `SELECT count(*) FROM deliveries WHERE status = 'succeeded'`).Scan(&total) //nolint:errcheck
		return total == 2*n
	})
	per := sink.PerDelivery()
	if len(per) != 2*n {
		t.Fatalf("want %d distinct deliveries at the destination, got %d", 2*n, len(per))
	}
	for id, count := range per {
		if count != 1 {
			t.Fatalf("delivery %s was sent %d times", id, count)
		}
	}
	if max := sink.maxInFlight.Load(); max > 6 {
		t.Fatalf("concurrency limits were exceeded across engines: %d in flight", max)
	}
	var attempts, workers int
	f.env.App.Pool.QueryRow(context.Background(), `SELECT count(*), count(DISTINCT worker_id) FROM delivery_attempts`).Scan(&attempts, &workers) //nolint:errcheck
	if attempts != 2*n {
		t.Fatalf("want %d attempts, got %d", 2*n, attempts)
	}
	if workers < 2 {
		t.Logf("note: only %d engine(s) claimed work in this run", workers)
	}
}

func TestWorkerCrashAfterDestinationProcessedRequest(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	var once sync.Once
	crashed := make(chan struct{})
	f.env.App.Engine.CrashBeforeRecord = func(*store.ClaimedDelivery) bool {
		crash := false
		once.Do(func() { crash = true; close(crashed) })
		return crash
	}
	epID, epURL := f.endpoint(nil)
	f.route(epID, []string{f.destination("d", sink.URL, map[string]any{"timeout_ms": 500})}, nil)
	_, eventID := send(t, epURL, `{"important":true}`, nil)
	<-crashed
	d := f.deliveries("&event_id=" + eventID)[0]
	if d["status"] != "running" {
		t.Fatalf("delivery should still be leased, got %v", d["status"])
	}
	done := f.waitDeliveries("&event_id="+eventID, "succeeded", 1, 15*time.Second)[0]
	if done["attempt_count"] != float64(2) {
		t.Fatalf("want 2 attempts, got %v", done["attempt_count"])
	}
	attempts := f.c.Get("/deliveries/" + done["id"].(string)).Want(200).Map()["attempts"].([]any)
	first, second := attempts[0].(map[string]any), attempts[1].(map[string]any)
	if first["status"] != "lost" || first["will_retry"] != true || !strings.Contains(first["error_message"].(string), "may have received") {
		t.Fatalf("first attempt must be recorded as lost: %v", first)
	}
	if second["status"] != "succeeded" {
		t.Fatalf("second attempt: %v", second)
	}
	reqs := sink.Requests()
	if len(reqs) != 2 || reqs[0].DeliveryID != reqs[1].DeliveryID || reqs[0].Attempt != "1" || reqs[1].Attempt != "2" {
		t.Fatalf("the destination must see the duplicate with the same delivery id: %+v", reqs)
	}
}

func TestPoisonDeliveryDeadLetters(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	f.env.App.Engine.CrashBeforeRecord = func(*store.ClaimedDelivery) bool { return true }
	epID, epURL := f.endpoint(nil)
	f.route(epID, []string{f.destination("d", sink.URL, map[string]any{"timeout_ms": 200, "retry_policy": fastRetry(2)})}, nil)
	_, eventID := send(t, epURL, `{}`, nil)
	dead := f.waitDeliveries("&event_id="+eventID, "dead", 1, 20*time.Second)[0]
	if dead["attempt_count"] != float64(2) || dead["last_error_kind"] != "lost" {
		t.Fatalf("poison delivery: %v", dead)
	}
}

func TestWorkerCannotStartARequestAfterItsAttemptLease(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	sink := newSink(t)
	ep, url := f.endpoint(nil)
	f.route(ep, []string{f.destination("lease", sink.URL, map[string]any{"timeout_ms": 100, "retry_policy": fastRetry(3)})}, nil)
	_, event := send(t, url, `{}`, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	tx, err := f.env.App.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "LOCK TABLE events IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	e := delivery.NewEngine(delivery.Config{Concurrency: 1, WorkerID: "delayed-before-send", LeaseMargin: 300 * time.Millisecond, PollInterval: time.Hour, ReapInterval: time.Hour}, f.env.App.Store, f.env.App.Outbound, slog.Default())
	worker, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- e.Run(worker) }()
	for {
		var expired bool
		if err := f.env.App.Pool.QueryRow(ctx, `SELECT coalesce(lease_expires_at<now(),false) FROM deliveries WHERE event_id=$1`, event).Scan(&expired); err != nil {
			t.Fatal(err)
		}
		if expired {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := sink.Count(); n != 0 {
		t.Fatalf("expired attempt sent %d requests", n)
	}
	testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	f.waitDeliveries("&event_id="+event, "succeeded", 1, 8*time.Second)
	if sink.Count() != 1 {
		t.Fatal("fresh claim did not send exactly once")
	}
}

func TestPendingDeliveriesSurviveRestart(t *testing.T) {
	dbURL := testutil.NewDatabase(t)
	sink := newSink(t)
	env1 := testutil.Start(t, testutil.Options{DBURL: dbURL, Config: func(c *testutilConfig) { c.Role = "api" }})
	c := env1.Setup()
	f := &fixture{t: t, env: env1, c: c}
	epID, epURL := f.endpoint(nil)
	f.route(epID, []string{f.destination("d", sink.URL, nil)}, nil)
	var eventIDs []string
	for i := 0; i < 5; i++ {
		status, id := send(t, epURL, fmt.Sprintf(`{"i":%d}`, i), nil)
		if status != 200 {
			t.Fatalf("ingest status %d", status)
		}
		eventIDs = append(eventIDs, id)
	}
	if n := len(f.deliveries("&status=pending")); n != 5 || sink.Count() != 0 {
		t.Fatalf("want 5 pending deliveries and no requests, got %d and %d", n, sink.Count())
	}
	env1.Stop()

	env2 := testutil.Start(t, testutil.Options{DBURL: dbURL})
	c2 := env2.NewClient()
	c2.Post("/auth/login", map[string]any{"email": "owner@example.com", "password": "correct horse battery"}).Want(200)
	c2.Workspace = c.Workspace
	f2 := &fixture{t: t, env: env2, c: c2}
	f2.waitDeliveries("", "succeeded", 5, 15*time.Second)
	for _, id := range eventIDs {
		ev := c2.Get("/events/" + id).Want(200).Map()
		if ev["body"].(map[string]any)["size"] == float64(0) {
			t.Fatalf("event %s lost its body", id)
		}
	}
	if sink.Count() != 5 {
		t.Fatalf("want 5 requests after restart, got %d", sink.Count())
	}
}

func TestGracefulShutdownFinishesInFlight(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	started := make(chan struct{}, 1)
	sink.setHandler(func(int, received) (int, string, time.Duration) {
		select {
		case started <- struct{}{}:
		default:
		}
		return 200, "ok", 700 * time.Millisecond
	})
	epID, epURL := f.endpoint(nil)
	f.route(epID, []string{f.destination("slow", sink.URL, nil)}, nil)
	_, eventID := send(t, epURL, `{}`, nil)
	<-started
	pool, st := f.env.App.Pool, f.env.App.Store
	_ = st
	stopped := make(chan struct{})
	go func() { f.env.Stop(); close(stopped) }()
	<-stopped
	_ = pool
	env2 := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "api" }})
	var status string
	var attempts int
	if err := env2.App.Pool.QueryRow(context.Background(), `SELECT status, attempt_count FROM deliveries WHERE event_id = $1`, eventID).Scan(&status, &attempts); err != nil {
		t.Fatal(err)
	}
	if status != "succeeded" || attempts != 1 {
		t.Fatalf("in-flight attempt must complete during graceful shutdown: status %s, attempts %d", status, attempts)
	}
}

func TestStaleWorkerCannotOverwriteDelivery(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	sink := newSink(t)
	epID, epURL := f.endpoint(nil)
	destID := f.destination("d", sink.URL, map[string]any{"timeout_ms": 100, "retry_policy": fastRetry(5)})
	f.route(epID, []string{destID}, nil)
	_, eventID := send(t, epURL, `{}`, nil)
	ctx := context.Background()
	st := f.env.App.Store

	claimA, err := st.ClaimForDestination(ctx, destID, "worker-a", 5, 50*time.Millisecond)
	if err != nil || len(claimA) != 1 {
		t.Fatalf("claim a: %v %d", err, len(claimA))
	}
	if again, _ := st.ClaimForDestination(ctx, destID, "worker-b", 5, time.Second); len(again) != 0 {
		t.Fatal("a leased delivery was claimed twice")
	}
	time.Sleep(300 * time.Millisecond)
	reaped, err := st.ReapExpiredLeases(ctx, 10)
	if err != nil || len(reaped) != 1 || reaped[0].Status != "pending" {
		t.Fatalf("reap: %v %+v", err, reaped)
	}
	if _, err := f.env.App.Pool.Exec(ctx, `UPDATE deliveries SET next_attempt_at = now() WHERE event_id = $1`, eventID); err != nil {
		t.Fatal(err)
	}
	claimB, err := st.ClaimForDestination(ctx, destID, "worker-b", 5, 10*time.Second)
	if err != nil || len(claimB) != 1 || claimB[0].Attempt != 2 {
		t.Fatalf("claim b: %v %+v", err, claimB)
	}
	applied, err := st.CompleteAttempt(ctx, &claimA[0], "worker-a", store.AttemptOutcome{Status: "failed", NextStatus: "dead", ErrorKind: "timeout", ErrorMessage: "late"})
	if err != nil || applied {
		t.Fatalf("stale completion must not apply: applied=%v err=%v", applied, err)
	}
	var status, owner string
	f.env.App.Pool.QueryRow(ctx, `SELECT status, lease_owner FROM deliveries WHERE event_id = $1`, eventID).Scan(&status, &owner) //nolint:errcheck
	if status != "running" || owner != "worker-b" {
		t.Fatalf("worker b must keep its lease: %s %s", status, owner)
	}
	code := 200
	applied, err = st.CompleteAttempt(ctx, &claimB[0], "worker-b", store.AttemptOutcome{Status: "succeeded", NextStatus: "succeeded", ResponseStatus: &code})
	if err != nil || !applied {
		t.Fatalf("owner completion must apply: %v %v", applied, err)
	}
	var a1 string
	f.env.App.Pool.QueryRow(ctx, `SELECT status FROM delivery_attempts WHERE delivery_id = $1 AND attempt = 1`, claimA[0].ID).Scan(&a1) //nolint:errcheck
	if a1 != "failed" {
		t.Fatalf("attempt 1 should carry the late outcome, got %s", a1)
	}
}

func TestLateSuccessFromStaleWorkerIsFinal(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	sink := newSink(t)
	epID, epURL := f.endpoint(nil)
	destID := f.destination("d", sink.URL, map[string]any{"timeout_ms": 100, "retry_policy": fastRetry(2)})
	f.route(epID, []string{destID}, nil)
	ctx := context.Background()
	st := f.env.App.Store
	pool := f.env.App.Pool
	ok := 200
	state := func(eventID string) (status string, attempts int, owner *string) {
		if err := pool.QueryRow(ctx, `SELECT status, attempt_count, lease_owner FROM deliveries WHERE event_id = $1`, eventID).Scan(&status, &attempts, &owner); err != nil {
			t.Fatal(err)
		}
		return
	}
	staleClaim := func(eventID string) store.ClaimedDelivery {
		t.Helper()
		claim, err := st.ClaimForDestination(ctx, destID, "worker-a", 1, 50*time.Millisecond)
		if err != nil || len(claim) != 1 {
			t.Fatalf("claim a: %v %d", err, len(claim))
		}
		time.Sleep(300 * time.Millisecond)
		if reaped, err := st.ReapExpiredLeases(ctx, 10); err != nil || len(reaped) != 1 {
			t.Fatalf("reap: %v %+v", err, reaped)
		}
		if _, err := pool.Exec(ctx, `UPDATE deliveries SET next_attempt_at = now() WHERE event_id = $1`, eventID); err != nil {
			t.Fatal(err)
		}
		return claim[0]
	}

	_, ev1 := send(t, epURL, `{"case":1}`, nil)
	a := staleClaim(ev1)
	b, err := st.ClaimForDestination(ctx, destID, "worker-b", 1, 10*time.Second)
	if err != nil || len(b) != 1 || b[0].Attempt != 2 {
		t.Fatalf("claim b: %v %+v", err, b)
	}
	applied, err := st.CompleteAttempt(ctx, &a, "worker-a", store.AttemptOutcome{Status: "succeeded", NextStatus: "succeeded", ResponseStatus: &ok})
	if err != nil || applied {
		t.Fatalf("the stale worker does not hold the lease: applied=%v err=%v", applied, err)
	}
	if status, _, owner := state(ev1); status != "succeeded" || owner != nil {
		t.Fatalf("a late success must finish the delivery and drop the lease: %s %v", status, owner)
	}
	applied, err = st.CompleteAttempt(ctx, &b[0], "worker-b", store.AttemptOutcome{Status: "failed", NextStatus: "dead", ErrorKind: "timeout", ErrorMessage: "late failure"})
	if err != nil || applied {
		t.Fatalf("the newer attempt lost its lease to the success: applied=%v err=%v", applied, err)
	}
	if status, attempts, _ := state(ev1); status != "succeeded" || attempts != 2 {
		t.Fatalf("succeeded is final: %s after %d attempts", status, attempts)
	}
	if again, _ := st.ClaimForDestination(ctx, destID, "worker-c", 5, time.Second); len(again) != 0 {
		t.Fatal("a succeeded delivery was claimed again")
	}
	var a1, a2 string
	pool.QueryRow(ctx, `SELECT (SELECT status FROM delivery_attempts WHERE delivery_id = $1 AND attempt = 1),
		(SELECT status FROM delivery_attempts WHERE delivery_id = $1 AND attempt = 2)`, a.ID).Scan(&a1, &a2) //nolint:errcheck
	if a1 != "succeeded" || a2 != "failed" {
		t.Fatalf("each attempt row keeps its own outcome: %s %s", a1, a2)
	}

	_, ev1b := send(t, epURL, `{"case":"1b"}`, nil)
	a = staleClaim(ev1b)
	if b, err = st.ClaimForDestination(ctx, destID, "worker-b", 1, 10*time.Second); err != nil || len(b) != 1 {
		t.Fatalf("claim b: %v %+v", err, b)
	}
	if _, err := st.CompleteAttempt(ctx, &a, "worker-a", store.AttemptOutcome{Status: "succeeded", NextStatus: "succeeded", ResponseStatus: &ok}); err != nil {
		t.Fatal(err)
	}
	pool.QueryRow(ctx, `SELECT status FROM delivery_attempts WHERE delivery_id = $1 AND attempt = 2`, a.ID).Scan(&a2) //nolint:errcheck
	if status, _, _ := state(ev1b); status != "succeeded" || a2 != "lost" {
		t.Fatalf("the abandoned attempt must be closed: delivery %s, attempt 2 %s", status, a2)
	}

	_, ev2 := send(t, epURL, `{"case":2}`, nil)
	a = staleClaim(ev2)
	b, err = st.ClaimForDestination(ctx, destID, "worker-b", 1, 10*time.Second)
	if err != nil || len(b) != 1 {
		t.Fatalf("claim b: %v %+v", err, b)
	}
	if applied, err := st.CompleteAttempt(ctx, &b[0], "worker-b", store.AttemptOutcome{Status: "failed", NextStatus: "dead", ErrorKind: "http", ErrorMessage: "500"}); err != nil || !applied {
		t.Fatalf("owner completion: %v %v", applied, err)
	}
	if _, err := st.CompleteAttempt(ctx, &a, "worker-a", store.AttemptOutcome{Status: "succeeded", NextStatus: "succeeded", ResponseStatus: &ok}); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := state(ev2); status != "dead" {
		t.Fatalf("a late success must not re-open a dead delivery: %s", status)
	}

	_, ev3 := send(t, epURL, `{"case":3}`, nil)
	a = staleClaim(ev3)
	var ws string
	if err := pool.QueryRow(ctx, `SELECT workspace_id FROM deliveries WHERE id = $1`, a.ID).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	if err := st.CancelDelivery(ctx, ws, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CompleteAttempt(ctx, &a, "worker-a", store.AttemptOutcome{Status: "succeeded", NextStatus: "succeeded", ResponseStatus: &ok}); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := state(ev3); status != "cancelled" {
		t.Fatalf("a late success must not re-open a cancelled delivery: %s", status)
	}

	_, ev4 := send(t, epURL, `{"case":4}`, nil)
	c4, err := st.ClaimForDestination(ctx, destID, "worker-a", 1, 10*time.Second)
	if err != nil || len(c4) != 1 {
		t.Fatalf("claim: %v %d", err, len(c4))
	}
	if err := st.CancelDelivery(ctx, ws, c4[0].ID); err != nil {
		t.Fatal(err)
	}
	var open int
	pool.QueryRow(ctx, `SELECT count(*) FROM delivery_attempts WHERE status = 'running'`).Scan(&open) //nolint:errcheck
	if status, _, _ := state(ev4); status != "cancelled" || open != 0 {
		t.Fatalf("cancel must close the open attempt: delivery %s, %d attempt rows still running", status, open)
	}
}

var _ = delivery.MaxHops
