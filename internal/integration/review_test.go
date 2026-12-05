package integration

// Regression tests for the defects found by the independent review (December 2026).
// Each test failed on commit 3dd81b5.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

// An administrator must not be able to take over the API token of another user by
// rotating it. Rotation returns the new secret, and the token acts with the role of its
// owner: an administrator who rotates the token of an owner acts as an owner.
func TestRotateTokenOfAnotherUserIsRefused(t *testing.T) {
	env := testutil.Start(t, testutil.Options{})
	owner := env.Setup()
	admin := invite(t, env, owner, "admin@example.com", "admin")
	tok := owner.Post("/tokens", map[string]any{"name": "owner ci", "scopes": []string{"*"}}).Want(201).Map()

	// The administrator can see and revoke the token (documented), but not rotate it.
	r := admin.Post("/tokens/"+tok["id"].(string)+"/rotate", nil)
	if r.Status == 200 {
		stolen := owner.WithToken(r.Str("secret"))
		members := stolen.Get("/workspace/members").Want(200).List()
		for _, m := range members {
			if m["role"] == "admin" {
				// With the owner's token the administrator can promote itself.
				stolen.Patch("/workspace/members/"+m["user_id"].(string), map[string]any{"role": "owner"})
			}
		}
		t.Fatalf("an administrator rotated the token of an owner and received its secret")
	}
	r.Want(404)
	// The owner's original secret still works.
	owner.WithToken(tok["secret"].(string)).Get("/endpoints").Want(200)
	// Rotating one's own token still works.
	own := admin.Post("/tokens", map[string]any{"name": "admin ci", "scopes": []string{"endpoints:read"}}).Want(201).Str("id")
	admin.Post("/tokens/"+own+"/rotate", nil).Want(200)
}

// A token with a narrow set of scopes must not obtain a broader token by rotating a
// sibling token of the same user. Creation already enforces this rule.
func TestRotateCannotWidenScopes(t *testing.T) {
	env := testutil.Start(t, testutil.Options{})
	owner := env.Setup()
	wide := owner.Post("/tokens", map[string]any{"name": "wide", "scopes": []string{"*"}}).Want(201).Map()
	narrow := owner.Post("/tokens", map[string]any{"name": "narrow", "scopes": []string{"workspace:admin"}}).Want(201).Str("secret")
	n := owner.WithToken(narrow)
	n.Post("/tokens", map[string]any{"name": "x", "scopes": []string{"*"}}).Want(403)
	r := n.Post("/tokens/"+wide["id"].(string)+"/rotate", nil)
	if r.Status == 200 {
		t.Fatalf("a token with scope workspace:admin rotated a token with scope * and received its secret")
	}
	r.Want(403)
}

// Every response that carries a request derived from a captured event must mask the
// same values that the event detail masks: credential-like query parameters, the
// endpoint's configured headers and body fields, and credential headers.
func TestDeliveryAttemptsPreviewsAndTestCasesAreRedacted(t *testing.T) {
	env := testutil.Start(t, testutil.Options{})
	owner := env.Setup()
	viewer := invite(t, env, owner, "viewer@example.com", "viewer")
	f := &fixture{t: t, env: env, c: owner}

	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "session=SEKRET-COOKIE; HttpOnly")
		w.WriteHeader(200)
	}))
	t.Cleanup(dest.Close)
	epID, epURL := f.endpoint(map[string]any{"redaction": map[string]any{"headers": []string{"X-Customer-Key"}, "json_fields": []string{"card"}}})
	destID := f.destination("d", dest.URL+"/hook", nil)
	routeID := f.route(epID, []string{destID}, map[string]any{"transform": map[string]any{"forward_query": true}})
	_, eventID := send(t, epURL+"?token=SEKRET-QUERY&page=2", `{"card":"SEKRET-BODY","n":1}`,
		map[string]string{"X-Customer-Key": "SEKRET-HEADER", "Authorization": "Bearer SEKRET-AUTH"})
	if eventID == "" {
		t.Fatal("the event was not accepted")
	}
	d := f.waitDeliveries("&event_id="+eventID, "succeeded", 1, 10*time.Second)[0]
	deliveryID := d["id"].(string)

	secrets := []string{"SEKRET-QUERY", "SEKRET-HEADER", "SEKRET-BODY", "SEKRET-AUTH", "SEKRET-COOKIE"}
	check := func(what string, body []byte) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(string(body), s) {
				t.Errorf("%s returns %s: %.400s", what, s, body)
			}
		}
	}
	// The event detail is the reference: it masks all of them.
	check("event detail", viewer.Get("/events/"+eventID).Want(200).Raw)
	check("delivery detail", viewer.Get("/deliveries/"+deliveryID).Want(200).Raw)
	check("delivery request preview", viewer.Get("/deliveries/"+deliveryID+"/request").Want(200).Raw)
	check("route preview", viewer.Post("/routes/preview", map[string]any{"event_id": eventID, "route_id": routeID}).Want(200).Raw)
	check("replay preview", owner.Post("/replays/preview", map[string]any{"event_ids": []string{eventID}}).Want(200).Raw)

	// A test case created without include_sensitive_headers must not copy credential query
	// parameters or the configured headers. Viewers can read every test case.
	tc := owner.Post("/events/"+eventID+"/test-case", map[string]any{"name": "from event"}).Want(201).Str("id")
	got := viewer.Get("/test-cases/" + tc).Want(200).Raw
	for _, s := range []string{"SEKRET-QUERY", "SEKRET-HEADER", "SEKRET-AUTH"} {
		if strings.Contains(string(got), s) {
			t.Errorf("test case created without include_sensitive_headers contains %s: %.400s", s, got)
		}
	}
	// A test run against the destination records the destination's response headers.
	dtc := owner.Post("/test-cases", map[string]any{"name": "to destination", "target": map[string]any{"type": "destination", "id": destID},
		"request": map[string]any{"method": "POST", "path": "/"}, "assertions": []map[string]any{{"type": "status", "op": "equals", "value": "2xx"}}}).Want(201).Str("id")
	owner.Post("/test-cases/"+dtc+"/run", map[string]any{}).Want(200)
	check("test run", viewer.Get("/test-runs?test_case_id="+dtc).Want(200).Raw)
}

// A retention pass must never delete a delivery that an operator retried. The retention
// query decides from a snapshot that the delivery is dead; the operator retry commits
// before the cascade delete reaches the row. Before the fix the retried delivery
// disappeared although the retry call had succeeded.
func TestRetentionDoesNotDeleteARetriedDelivery(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	ctx := context.Background()
	st, pool, ws := f.env.App.Store, f.env.App.Pool, f.c.Workspace
	sink := newSink(t)
	ep, _ := f.endpoint(nil)
	dest := f.destination("d", sink.URL, nil)
	deliveryID := ids.New()
	eventID := insertOldEvent(t, st, ws, ep, 40*24*time.Hour, 1,
		store.NewDelivery{ID: deliveryID, DestinationID: dest, Trigger: "route", MaxAttempts: 1, DeadlineAt: time.Now().Add(time.Hour)})
	if _, err := pool.Exec(ctx, `UPDATE deliveries SET status = 'dead', attempt_count = 1, completed_at = now() WHERE id = $1`, deliveryID); err != nil {
		t.Fatal(err)
	}

	// A third transaction holds the delivery row, so that both the retry and the
	// retention pass must wait for it. This makes the interleaving deterministic.
	hold, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(ctx) //nolint:errcheck
	if _, err := hold.Exec(ctx, `SELECT 1 FROM deliveries WHERE id = $1 FOR NO KEY UPDATE`, deliveryID); err != nil {
		t.Fatal(err)
	}
	waitBlocked := func(prefix string) {
		t.Helper()
		testutil.Eventually(t, 5*time.Second, prefix+" to wait for a lock", func() bool {
			var n int
			pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE $1`, prefix+"%").Scan(&n) //nolint:errcheck
			return n > 0
		})
	}
	retryErr := make(chan error, 1)
	go func() { retryErr <- st.RetryDelivery(ctx, ws, deliveryID) }()
	waitBlocked("UPDATE deliveries")

	type result struct {
		n   int
		err error
	}
	retention := make(chan result, 1)
	go func() {
		n, _, err := st.DeleteExpiredEvents(ctx, store.RetentionTarget{WorkspaceID: ws, RetentionDays: 30}, time.Now().Add(-30*24*time.Hour), 100)
		retention <- result{n, err}
	}()
	// Let the retention pass take its snapshot and reach the row (or skip it).
	time.Sleep(500 * time.Millisecond)
	if err := hold.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-retryErr; err != nil {
		t.Fatalf("retry: %v", err)
	}
	if r := <-retention; r.err != nil {
		t.Fatalf("retention: %v", r.err)
	}
	var status string
	err = pool.QueryRow(ctx, `SELECT status FROM deliveries WHERE id = $1`, deliveryID).Scan(&status)
	if err != nil {
		t.Fatalf("the retried delivery was deleted by the retention pass (event %s): %v", eventID, err)
	}
	if status != "pending" {
		t.Fatalf("the retried delivery is %s, want pending", status)
	}
}

// Ownership verification takes up to 20 seconds. It must not write back a stale copy of
// the destination: a pause or an archive made while it runs must survive.
func TestVerificationDoesNotUndoAConcurrentPause(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.DestinationVerification = "required" }})
	var code atomic.Value
	code.Store("")
	release := make(chan struct{})
	var once sync.Once
	entered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			once.Do(func() { close(entered) })
			<-release
			w.Header().Set("X-Wrongendpoint-Verification", code.Load().(string))
		}
		w.WriteHeader(200)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	created := f.c.Post("/destinations", map[string]any{"name": "d", "url": srv.URL + "/hook"}).Want(201).Map()
	id := created["id"].(string)
	code.Store(created["verification_code"].(string))

	done := make(chan map[string]any, 1)
	go func() { done <- f.c.Post("/destinations/"+id+"/verify", nil).Want(200).Map() }()
	<-entered
	f.c.Patch("/destinations/"+id, map[string]any{"paused": true}).Want(200)
	close(release)
	if res := <-done; res["verified"] != true {
		t.Fatalf("verification failed: %v", res)
	}
	d := f.c.Get("/destinations/" + id).Want(200).Map()
	if d["paused"] != true {
		t.Fatalf("the verification wrote back a stale copy: the destination is no longer paused")
	}
	if d["verified"] != true {
		t.Fatalf("the destination is not verified: %v", d)
	}
}

// CompleteAttempt and CancelDelivery (and the reaper) lock the same two rows. Before the
// fix CompleteAttempt locked the attempt row first and the delivery row second, and the
// other two used the opposite order, so PostgreSQL could abort one of them with a
// deadlock. The second transaction below uses exactly the statements of CancelDelivery.
func TestCompleteAttemptAndCancelDoNotDeadlock(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	sink := newSink(t)
	epID, epURL := f.endpoint(nil)
	destID := f.destination("d", sink.URL, map[string]any{"timeout_ms": 5000})
	f.route(epID, []string{destID}, nil)
	_, eventID := send(t, epURL, `{}`, nil)
	ctx := context.Background()
	st, pool, ws := f.env.App.Store, f.env.App.Pool, f.c.Workspace
	claim, err := st.ClaimForDestination(ctx, destID, "worker-a", 1, time.Minute)
	if err != nil || len(claim) != 1 {
		t.Fatalf("claim: %v %d", err, len(claim))
	}
	_ = eventID

	// The cancel transaction locks the delivery row first.
	cancelTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelTx.Rollback(ctx) //nolint:errcheck
	if _, err := cancelTx.Exec(ctx, `UPDATE deliveries SET status = 'cancelled', lease_owner = NULL, lease_expires_at = NULL,
		completed_at = now(), updated_at = now() WHERE workspace_id = $1 AND id = $2 AND status IN ('pending', 'running')`, ws, claim[0].ID); err != nil {
		t.Fatal(err)
	}
	// The worker reports its outcome meanwhile.
	ok := 200
	completeErr := make(chan error, 1)
	go func() {
		_, err := st.CompleteAttempt(ctx, &claim[0], "worker-a", store.AttemptOutcome{Status: "succeeded", NextStatus: "succeeded", ResponseStatus: &ok})
		completeErr <- err
	}()
	testutil.Eventually(t, 5*time.Second, "the completion to wait for a lock", func() bool {
		var n int
		pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n) //nolint:errcheck
		return n > 0
	})
	// The cancel transaction then closes the attempt rows, as CancelDelivery does.
	_, err = cancelTx.Exec(ctx, `UPDATE delivery_attempts a SET status = 'lost', finished_at = now() WHERE a.status = 'running'
		AND a.workspace_id = $1 AND a.delivery_id = $2`, ws, claim[0].ID)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
		t.Fatalf("deadlock between CompleteAttempt and CancelDelivery: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := cancelTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-completeErr; err != nil {
		if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
			t.Fatalf("deadlock between CompleteAttempt and CancelDelivery: %v", err)
		}
		t.Fatal(err)
	}
	// Cancelled is final; the attempt row keeps the real outcome.
	var status, attempt string
	pool.QueryRow(ctx, `SELECT d.status, a.status FROM deliveries d JOIN delivery_attempts a ON a.delivery_id = d.id WHERE d.id = $1`, claim[0].ID).Scan(&status, &attempt) //nolint:errcheck
	if status != "cancelled" || attempt != "succeeded" {
		t.Fatalf("delivery %s, attempt %s; want cancelled and succeeded", status, attempt)
	}
}

// The configuration export must contain every resource, not the first page of 200.
func TestConfigurationExportIsComplete(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ctx := context.Background()
	st, ws := f.env.App.Store, f.c.Workspace
	epID, _ := f.endpoint(nil)
	const n = 205
	for i := 0; i < n; i++ {
		tc := &api.TestCase{Name: fmt.Sprintf("case %d", i), Target: api.TestTarget{Type: "endpoint", ID: epID},
			Request: api.TestRequest{Method: "POST", Path: "/"}, Assertions: []api.Assertion{{Type: "status", Op: "equals", Value: "2xx"}}}
		if _, err := st.CreateTestCase(ctx, ws, tc); err != nil {
			t.Fatal(err)
		}
	}
	raw := f.c.Get("/export?type=configuration").Want(200).Raw
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("export line is not JSON: %v", err)
		}
		if m["kind"] == "test_case" {
			count++
		}
	}
	if count != n {
		t.Fatalf("the configuration export has %d of %d test cases", count, n)
	}
}
