package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestDurableStartApprovedCaptureAndReplayWait(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	approver := invite(t, f.env, f.c, "m01-approval@example.org", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "approved agent", "scopes": []string{"*"}, "approval_required": true}).Want(201)
	actor := f.c.WithToken(token.Str("secret"))
	ep, _ := f.endpoint(nil)
	target := f.destination("receiver", newSink(t).URL, nil)
	f.route(ep, []string{target}, nil)
	path := "/endpoints/" + ep + "/send"
	send := api.SendInput{Method: "POST", Body: "pinned capture"}
	actor.Headers = map[string]string{"Idempotency-Key": "pinned-capture-fixture",
		"X-WrongEndpoint-Approval": authorizeAction(t, approver, "token", token.Str("id"), "send-to-endpoint", path, send, 1)}
	first := actor.Post(path, send).Want(200).Str("event_id")
	delete(actor.Headers, "X-WrongEndpoint-Approval")
	if retry := actor.Post(path, send).Want(200).Str("event_id"); retry != first {
		t.Fatal("a consumed approval produced a second capture")
	}
	if n := countRows(f, `SELECT count(*) FROM idempotency_keys WHERE capture_event_id=$1`, first); n != 1 {
		t.Fatal("capture was not linked to its durable identity")
	}
	replay := api.ReplayInput{EventIDs: []string{first}, Target: "destination", DestinationID: target}
	actor.Headers["Idempotency-Key"] = "pinned-replay-fixture"
	actor.Post("/replays", replay).Want(403)
	conflicting := replay
	conflicting.Note = "different fingerprint"
	actor.Post("/replays", conflicting).Want(409)
	if n := countRows(f, `SELECT count(*) FROM idempotency_keys WHERE awaiting_approval_until IS NOT NULL`); n != 1 {
		t.Fatal("waiting for approval lost the original fingerprint")
	}
	actor.Headers["X-WrongEndpoint-Approval"] = authorizeAction(t, approver, "token", token.Str("id"), "create-replay", "/replays", replay, 1)
	started := actor.Post("/replays", replay).Want(201).Str("id")
	delete(actor.Headers, "X-WrongEndpoint-Approval")
	if retry := actor.Post("/replays", replay).Want(201).Str("id"); retry != started {
		t.Fatal("replay wait did not bind to the approved operation")
	}
}

func TestExecutionBudgetSynchronousAndDetachedShareSlots(t *testing.T) {
	apiOnly := func(c *testutilConfig) { c.Role = "api" }
	f := newFixture(t, testutil.Options{Config: apiOnly})
	other := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: apiOnly})
	sqlExec(f, `UPDATE workspaces SET outbound_slots=1 WHERE id=$1`, f.c.Workspace)
	token := f.c.Post("/tokens", map[string]any{"name": "test replica", "scopes": []string{"destinations:write"}}).Want(201)
	first, second := f.c.WithToken(token.Str("secret")), other.NewClient().WithToken(token.Str("secret"))
	first.Headers = map[string]string{"Idempotency-Key": "first-slot-operation"}
	second.Headers = map[string]string{"Idempotency-Key": "independent-slot-operation"}
	second.Workspace = f.c.Workspace
	entered, release := make(chan struct{}), make(chan struct{})
	var hits atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			close(entered)
			<-release
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer sink.Close()
	dest := f.destination("shared slot", sink.URL, map[string]any{"max_concurrency": 1, "timeout_ms": 10000})
	path := "/destinations/" + dest + "/test"
	response := make(chan *testutil.Resp, 1)
	go func() { response <- first.Post(path, nil) }()
	select {
	case <-entered:
	case <-time.After(8 * time.Second):
		close(release)
		t.Fatal("synchronous owner did not enter the receiver")
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	second.Post(path, nil).Want(429)
	ep, ingest := f.endpoint(nil)
	f.route(ep, []string{dest}, nil)
	_, event := send(t, ingest, "queued", nil)
	for range 2 {
		testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	}
	if n := countRows(f, `SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL`); n != 1 {
		t.Fatalf("parallel workers and APIs reserved %d sends while one slot was occupied", n)
	}
	close(release)
	(<-response).Want(200)
	f.waitDeliveries("&event_id="+event, "succeeded", 1, 10*time.Second)
	if hits.Load() != 2 || countRows(f, `SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL`) != 2 {
		t.Fatal("receiver and PostgreSQL reservations did not reconcile")
	}
}

func TestProtectedComputationRouteTransformUsesProjectedInput(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	sink.setHandler(func(_ int, r received) (int, string, time.Duration) {
		return 200, r.Header.Get("X-Result"), 0
	})
	dest := f.destination("receiver", sink.URL, nil)
	ep, ingress := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"hidden"}}})
	f.route(ep, []string{dest}, map[string]any{"transform": map[string]any{
		"set_headers": map[string]string{"X-Result": "{{ body.hidden }}"}, "body_expression": `{"value": body.hidden}`,
	}})
	for _, secret := range []string{"hidden-alpha", "hidden-bravo"} {
		_, event := send(t, ingress, `{"hidden":"`+secret+`"}`, nil)
		d := f.waitDeliveries("&event_id="+event, "succeeded", 1, 10*time.Second)[0]["id"].(string)
		raw := f.c.Get("/deliveries/" + d).Want(200).Raw
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatal("a hidden field was copied into visible attempt data")
		}
	}
	requests := sink.Requests()
	if len(requests) != 2 || requests[0].Header.Get("X-Result") != requests[1].Header.Get("X-Result") ||
		!strings.Contains(requests[0].Header.Get("X-Result"), redact.Mask) {
		t.Fatal("a hidden-only change altered the transformed request")
	}
}

func TestHeldIdentityHousekeepingArchiveWhileReceiverAccepted(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) {
		c.DestinationVerification, c.EffectReceiptKey = "required", pub
	}})
	var code atomic.Value
	var hits atomic.Int32
	accepted, release := make(chan struct{}), make(chan struct{})
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", code.Load().(string))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if hits.Add(1) == 1 {
			close(accepted)
			<-release
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer sink.Close()
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	defer finish()
	dest := f.destination("archive race receiver", sink.URL, map[string]any{"timeout_ms": 10000})
	destPath := "/destinations/" + dest
	code.Store(f.c.Get(destPath).Want(200).Str("verification_code"))
	f.c.Post(destPath+"/verify", nil).Want(200)
	env := f.c.Post("/environments", map[string]any{"name": "archive race"}).Want(201).Str("id")
	secret := f.c.Post("/environment-secrets", map[string]any{"environment_id": env, "name": "fixture",
		"auth": map[string]string{"type": "bearer", "token": "fixture-archive-key"}}).Want(201).Str("id")
	profile := f.c.Post("/auth-profiles", map[string]any{"name": "receiver", "environment_id": env,
		"secret_id": secret, "origin": sink.URL, "secret_revision": 1}).Want(201).Str("id")
	path := "/auth-profiles/" + profile + "/test-destination"
	body := map[string]any{"revision": 1, "destination_id": dest}
	client := *f.c
	client.Headers = map[string]string{"Idempotency-Key": "archive-while-in-flight"}
	response := make(chan *testutil.Resp, 1)
	go func() { response <- client.Post(path, body) }()
	select {
	case <-accepted:
	case <-time.After(8 * time.Second):
		t.Fatal("receiver did not accept the reserved request")
	}
	f.c.Patch(destPath, map[string]any{"archived": true}).Want(200)
	finish()
	(<-response).Want(503)
	held := client.Post(path, body).Want(200)
	if held.Str("outcome") != "held" {
		t.Fatal("archival terminalized an already accepted effect")
	}
	id := held.Str("id")
	sqlExec(f, `UPDATE idempotency_keys SET created_at=now()-interval '2 days',finished_at=now()-interval '2 days' WHERE effect_id=$1`, id)
	if _, err := f.env.App.Store.Housekeeping(t.Context(), 48*time.Hour, 48*time.Hour); err != nil {
		t.Fatal(err)
	}
	var transmission, generation string
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT a.id::text,d.effect_generation::text FROM deliveries d
		JOIN delivery_attempts a ON a.delivery_id=d.id WHERE d.id=$1 AND a.transmission_reserved_at IS NOT NULL`, id).Scan(&transmission, &generation); err != nil {
		t.Fatal(err)
	}
	receipt := store.EffectReceipt{EffectID: id, WorkspaceID: f.c.Workspace, TransmissionID: transmission, Generation: generation,
		Action: "destination.test", Disposition: "applied", ExpiresAt: time.Now().Add(time.Minute)}
	do := func(receipt store.EffectReceipt) *testutil.Resp {
		return f.c.Post("/effects/"+id+"/reconcile", map[string]string{"evidence": string(signFixtureDocument(t, key, receipt))})
	}
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_archive_settlement CHECK(action<>'effect.reconcile') NOT VALID`)
	do(receipt).Want(503)
	if retry := client.Post(path, body).Want(200); retry.Str("id") != id || retry.Str("outcome") != "held" {
		t.Fatal("retention or a failed audit removed the held identity")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_archive_settlement`)
	do(receipt).Want(200)
	if retry := client.Post(path, body).Want(200); retry.Str("id") != id || retry.Str("outcome") != "protected" || hits.Load() != 1 {
		t.Fatal("settlement or recovery repeated the accepted send")
	}
}

func TestLegacyEffectUpgradeHoldNeedsIndependentSettlement(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role, c.EffectReceiptKey = "api", pub }})
	sink := newSink(t)
	dest := f.destination("upgrade receiver", sink.URL, nil)
	ep, ingest := f.endpoint(nil)
	f.route(ep, []string{dest}, nil)
	_, event := send(t, ingest, "historical receiver work", nil)
	id := f.deliveries("&event_id=" + event)[0]["id"].(string)
	attempt, generation := ids.New(), ids.New()
	sqlExec(f, `UPDATE deliveries SET attempt_count=1 WHERE id=$1`, id)
	sqlExec(f, `INSERT INTO delivery_attempts(workspace_id,delivery_id,id,status,attempt)
		VALUES($1,$2,$3,'lost',1)`, f.c.Workspace, id, attempt)
	sqlExec(f, `INSERT INTO delivery_upgrade_holds(workspace_id,delivery_id,generation) VALUES($1,$2,$3)`, f.c.Workspace, id, generation)
	detail := "/deliveries/" + id
	if row := f.c.Get(detail).Want(200); row.Str("status") != "held" {
		t.Fatal("upgrade work did not report a held status")
	}
	if rows := f.c.Get("/deliveries?status=held").Want(200).Items(); len(rows) != 1 || rows[0]["id"] != id {
		t.Fatal("held legacy work is absent from the operator view")
	}
	f.c.Post("/replays", api.ReplayInput{DeliveryIDs: []string{id}}).Want(409)
	f.c.Post("/replays", api.ReplayInput{EventIDs: []string{event}, Target: "destination", DestinationID: dest}).Want(409)
	reconcile := "/effects/" + id + "/reconcile"
	f.c.Post(reconcile, map[string]string{"evidence": "missing"}).Want(422)
	r := store.EffectReceipt{WorkspaceID: f.c.Workspace, EffectID: id, TransmissionID: attempt, Generation: generation,
		Action: "delivery.upgrade", ExpiresAt: time.Now().Add(time.Minute), Disposition: "applied"}
	do := func(r store.EffectReceipt) *testutil.Resp {
		return f.c.Post(reconcile, map[string]string{"evidence": string(signFixtureDocument(t, key, r))})
	}
	wrong := r
	wrong.TransmissionID = ids.New()
	do(wrong).Want(409)
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_upgrade_receipt CHECK(action<>'effect.reconcile') NOT VALID`)
	do(r).Want(503)
	if countRows(f, `SELECT count(*) FROM delivery_upgrade_holds WHERE delivery_id=$1`, id) != 1 {
		t.Fatal("a failed audit removed the hold")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_upgrade_receipt`)
	do(r).Want(200)
	if rows := f.deliveries("&event_id=" + event); len(rows) != 1 || rows[0]["id"] != id || rows[0]["status"] != "succeeded" ||
		sink.Count() != 0 || countRows(f, `SELECT count(*) FROM delivery_attempts WHERE delivery_id=$1`, id) != 1 {
		t.Fatal("settlement changed the delivery identity, history or receiver ledger")
	}
}

func TestDirectedClaimLeaseStartsAfterConnectionWait(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	sink := newSink(t)
	dest := f.destination("fresh lease", sink.URL, nil)
	ep, ingress := f.endpoint(nil)
	f.route(ep, []string{dest}, nil)
	send(t, ingress, "queued before waiting", nil)
	ctx := t.Context()
	pool, err := db.Connect(ctx, f.env.DBURL, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	block, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(pool, f.env.App.Store.Box, f.env.Cfg)
	type claimResult struct {
		claims []store.ClaimedDelivery
		err    error
	}
	done := make(chan claimResult, 1)
	const margin = 500 * time.Millisecond
	go func() {
		claims, err := st.ClaimForDestination(ctx, dest, "fresh-lease-test", 1, margin)
		done <- claimResult{claims, err}
	}()
	// Occupy the sole pool connection beyond the configured lease margin.
	time.Sleep(600 * time.Millisecond)
	block.Release()
	result := <-done
	if result.err != nil || len(result.claims) != 1 {
		t.Fatalf("blocked claim did not recover: %v, %d claims", result.err, len(result.claims))
	}
	if ok, err := st.ReserveDeliveryTransmission(ctx, &result.claims[0], "fresh-lease-test", false); err != nil || !ok {
		t.Fatalf("pool wait spent the lease's dispatch window: allowed=%v err=%v", ok, err)
	}
}

func TestBudgetDelegatedApprovalFencesFanoutAndReplays(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	admin := invite(t, f.env, f.c, "dispatch-approver@example.org", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "delegated sender", "scopes": []string{"events:write"}, "approval_required": true}).Want(201)
	actor := f.c.WithToken(token.Str("secret"))
	sink := newSink(t)
	left, right := f.destination("left", sink.URL+"/left", nil), f.destination("right", sink.URL+"/right", nil)
	ep, _ := f.endpoint(nil)
	f.route(ep, []string{left, right}, nil)
	path := "/endpoints/" + ep + "/send"
	capture := func(body string) string {
		input := api.SendInput{Method: "POST", Body: body}
		actor.Headers = map[string]string{"X-WrongEndpoint-Approval": authorizeAction(t, admin, "token", token.Str("id"), "send-to-endpoint", path, input, 1)}
		return actor.Post(path, input).Want(200).Str("event_id")
	}
	_, source := f.endpoint(nil)
	_, sourceEvent := send(t, source, "diagnostic replay source", nil)
	replayToken := f.c.Post("/tokens", map[string]any{"name": "replay actor", "scopes": []string{"replays:write", "events:read", "destinations:read"}}).Want(201)
	replay := f.c.WithToken(replayToken.Str("secret")).Post("/replays", api.ReplayInput{
		EventIDs: []string{sourceEvent}, Target: "destination", DestinationID: left,
	}).Want(201).Str("id")
	f.c.Delete("/tokens/" + replayToken.Str("id")).Want(204)
	live, expired := capture("one shared physical send"), capture("expired")
	sqlExec(f, `UPDATE execution_approvals a SET expires_at=clock_timestamp()-interval '1 second'
        FROM events e WHERE e.id=$1 AND (a.workspace_id,a.id)=(e.workspace_id,e.execution_approval)`, expired)
	for range 2 {
		testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	}
	f.waitDeliveries("&event_id="+expired, "dead", 2, 10*time.Second)
	f.waitDeliveries("&replay_id="+replay, "dead", 1, 10*time.Second)
	f.waitDeliveries("&event_id="+live, "succeeded", 1, 10*time.Second)
	if sink.Count() != 1 || countRows(f, `SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL`) != 1 {
		t.Fatal("approval expiry, a revoked replay actor or fan-out exceeded a one-send allowance")
	}
}

func TestBindingProofRouteAndReplayUseRenderedResource(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.DestinationVerification = "required" }})
	var code atomic.Value
	var probes, effects atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			probes.Add(1)
			w.Header().Set("X-Wrongendpoint-Verification", code.Load().(string))
		} else {
			effects.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer sink.Close()
	dest := f.destination("exact challenge grant", sink.URL+"/bound?version=1", nil)
	dp := "/destinations/" + dest
	code.Store(f.c.Get(dp).Want(200).Str("verification_code"))
	f.c.Post(dp+"/verify", nil).Want(200)
	ep, ingest := f.endpoint(nil)
	f.route(ep, []string{dest}, map[string]any{"transform": map[string]any{"path": "/not-reviewed"}})
	_, event := send(t, ingest, "prohibited path", nil)
	id := f.waitDeliveries("&event_id="+event, "dead", 1, 10*time.Second)[0]["id"].(string)
	replay := f.c.Post("/replays", api.ReplayInput{DeliveryIDs: []string{id}}).Want(201).Str("id")
	f.waitDeliveries("&replay_id="+replay, "dead", 1, 10*time.Second)
	if effects.Load() != 0 || probes.Load() != 1 {
		t.Fatal("a route or replay sent bytes outside its verified resource")
	}
}

func TestDurableStartCaptureExpirySerializesManualRetry(t *testing.T) {
	for _, retryFirst := range []bool{true, false} {
		name := "expiry wins"
		if retryFirst {
			name = "retry wins"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
			ep, _ := f.endpoint(nil)
			dest := f.destination("retry receiver", newSink(t).URL, nil)
			f.route(ep, []string{dest}, nil)
			client := *f.c
			client.Headers = map[string]string{"Idempotency-Key": "capture-expiry-race"}
			path := "/endpoints/" + ep + "/send"
			body := api.SendInput{Method: "POST", Body: "tracked capture"}
			event := client.Post(path, body).Want(200).Str("event_id")
			delivery := f.c.Get("/deliveries?event_id=" + event).Want(200).Items()[0]["id"].(string)
			sqlExec(f, `UPDATE deliveries SET status='dead',completed_at=now()-interval '2 days' WHERE id=$1`, delivery)
			sqlExec(f, `UPDATE idempotency_keys SET created_at=now()-interval '2 days',finished_at=now()-interval '2 days' WHERE capture_event_id=$1`, event)
			st := f.env.App.Store
			ctx := t.Context()
			pid := make(chan int, 1)
			release := make(chan struct{}, 1)
			defer close(release)
			locked := make(chan error, 1)
			go func() {
				locked <- st.Atomic(ctx, func(ctx context.Context) error {
					if retryFirst {
						if err := st.RetryDelivery(ctx, f.c.Workspace, delivery); err != nil {
							return err
						}
					} else if _, err := st.DB(ctx).Exec(ctx, `SELECT id FROM deliveries WHERE id=$1 FOR NO KEY UPDATE`, delivery); err != nil {
						return err
					}
					var backend int
					if err := st.DB(ctx).QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&backend); err != nil {
						return err
					}
					pid <- backend
					<-release
					return nil
				})
			}()
			var backend int
			select {
			case err := <-locked:
				t.Fatalf("the delivery lock was not acquired: %v", err)
			case backend = <-pid:
			}
			clean := make(chan error, 1)
			go func() {
				_, err := st.Housekeeping(ctx, time.Hour, time.Hour)
				clean <- err
			}()
			testutil.Eventually(t, 5*time.Second, "capture expiry waiting for the delivery", func() bool {
				return countRows(f, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
					AND $1::int=ANY(pg_blocking_pids(pid)) AND query ILIKE '%DELETE FROM idempotency_keys%'`, backend) == 1
			})
			retry := make(chan *testutil.Resp, 1)
			go func() { retry <- f.c.Post("/deliveries/"+delivery+"/retry", nil) }()
			client.Post(path, body).Want(409)
			release <- struct{}{}
			if err := <-locked; err != nil {
				t.Fatal(err)
			}
			if err := <-clean; err != nil {
				t.Fatal(err)
			}
			(<-retry).Want(409)
			if retryFirst {
				client.Post(path, body).Want(409)
				if countRows(f, `SELECT count(*) FROM idempotency_keys WHERE capture_event_id=$1`, event) != 1 ||
					countRows(f, `SELECT count(*) FROM deliveries WHERE id=$1 AND status='pending'`, delivery) != 1 {
					t.Fatal("housekeeping discarded the identity of reopened work")
				}
			} else {
				next := client.Post(path, body).Want(200).Str("event_id")
				if next == event || countRows(f, `SELECT count(*) FROM deliveries WHERE status='pending'`) != 1 {
					t.Fatal("expiry and retry admitted two sets of work")
				}
			}
		})
	}
}
