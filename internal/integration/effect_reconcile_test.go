package integration

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestPhysicalSendAttestedDeduplicatingRetry(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.DestinationVerification, c.EffectReceiptKey = "required", pub }})
	var code atomic.Value
	var mu sync.Mutex
	effects := make(map[string]bool)
	var requests []http.Header
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", code.Load().(string))
			w.WriteHeader(204)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		id := r.Header.Get("X-Wrongendpoint-Effect-Id")
		requests = append(requests, r.Header.Clone())
		if effects[id] {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		effects[id] = true
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer sink.Close()
	dest := f.destination("deduplicating receiver", sink.URL, nil)
	destPath := "/destinations/" + dest
	code.Store(f.c.Get(destPath).Want(200).Str("verification_code"))
	f.c.Post(destPath+"/verify", nil).Want(200)
	env := f.c.Post("/environments", map[string]string{"name": "receiver"}).Want(201).Str("id")
	secret := f.c.Post("/environment-secrets", map[string]any{"name": "fixture credential", "environment_id": env,
		"auth": map[string]string{"type": "bearer", "token": "deduplication-fixture"}}).Want(201).Str("id")
	p := f.c.Post("/auth-profiles", map[string]any{"name": "deduplication receiver", "origin": sink.URL, "environment_id": env,
		"secret_id": secret, "secret_revision": 1}).Want(201).Str("id")
	path := "/auth-profiles/" + p + "/test-destination"
	input := map[string]any{"destination_id": dest, "revision": 1}
	client := *f.c
	client.Headers = map[string]string{"Idempotency-Key": "deduplicating-action-bound-operation"}
	first := client.Post(path, input).Want(200)
	effect := first.Str("id")
	if first.Str("outcome") != "held" {
		t.Fatal("lost acknowledgement did not hold the effect")
	}
	client.Post(path, input).Want(200)
	mu.Lock()
	if len(requests) != 1 || len(effects) != 1 || !effects[effect] {
		mu.Unlock()
		t.Fatal("the original effect was not applied exactly once")
	}
	headers := requests[0]
	mu.Unlock()
	var revision int64
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT dispatch_version FROM destinations WHERE id=$1`, dest).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	r := store.EffectReceipt{EffectID: effect, WorkspaceID: f.c.Workspace, TransmissionID: headers.Get("X-Wrongendpoint-Transmission-Id"),
		Generation: headers.Get("X-Wrongendpoint-Effect-Generation"), Action: "destination.test", Disposition: "authorize_retry", ExpiresAt: time.Now().Add(time.Minute)}
	rpath := "/effects/" + effect + "/reconcile"
	submit := func() *testutil.Resp {
		return f.c.Post(rpath, map[string]string{"evidence": string(signFixtureDocument(t, key, r))})
	}
	submit().Want(409)
	r.Deduplication = &store.ReceiverDeduplication{DestinationID: dest, DestinationRevision: revision + 1, URL: sink.URL, EffectKey: effect}
	submit().Want(409)
	r.Deduplication.DestinationRevision = revision
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT deny_retry_audit CHECK(action<>'effect.reconcile') NOT VALID`)
	submit().Want(503)
	if client.Post(path, input).Want(200).Str("outcome") != "held" {
		t.Fatal("failed audit authorized another send")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT deny_retry_audit`)
	if submit().Want(200).Str("outcome") != "pending" {
		t.Fatal("bound deduplication receipt did not authorize retry")
	}
	if retry := client.Post(path, input).Want(200); retry.Str("id") != effect || retry.Str("outcome") != "protected" {
		t.Fatal("retry did not resume the same logical effect")
	}
	submit().Want(409)
	client.Post(path, input).Want(200)
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 || len(effects) != 1 || requests[1].Get("X-Wrongendpoint-Transmission-Id") == r.TransmissionID ||
		countRows(f, `SELECT count(*) FROM delivery_attempts WHERE delivery_id=$1 AND transmission_reserved_at IS NOT NULL`, effect) != 2 ||
		countRows(f, `SELECT sum(transmissions)::int FROM workspace_transmission_budget WHERE workspace_id=$1`, f.c.Workspace) != 2 {
		t.Fatal("retry lost stable identity or diverged from charged transmissions")
	}
}

func TestAmbiguousAckAndHeldIdentityHousekeeping(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.DestinationVerification = "required"; c.EffectReceiptKey = pub }})
	var verification atomic.Value
	var observed atomic.Value
	var sends atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", verification.Load().(string))
			w.WriteHeader(204)
			return
		}
		sends.Add(1)
		observed.Store(r.Header.Clone())
		conn, _, e := w.(http.Hijacker).Hijack()
		if e != nil {
			t.Error(e)
			return
		}
		_ = conn.Close()
	}))
	defer sink.Close()
	dest := f.destination("ack sink", sink.URL, nil)
	dpath := "/destinations/" + dest
	verification.Store(f.c.Get(dpath).Want(200).Str("verification_code"))
	f.c.Post(dpath+"/verify", nil).Want(200)
	env := f.c.Post("/environments", map[string]string{"name": "Receiver"}).Want(201).Str("id")
	secret := f.c.Post("/environment-secrets", map[string]any{"name": "test credential", "environment_id": env, "auth": map[string]string{"type": "bearer", "token": "one-send-fixture"}}).Want(201).Str("id")
	p := f.c.Post("/auth-profiles", map[string]any{"name": "Ack test", "origin": sink.URL, "environment_id": env, "secret_id": secret, "secret_revision": 1}).Want(201).Str("id")
	path := "/auth-profiles/" + p + "/test-destination"
	input := map[string]any{"destination_id": dest, "revision": 1}
	client := *f.c
	client.Headers = map[string]string{"Idempotency-Key": "one-effect-identity-fixture"}
	result := client.Post(path, input).Want(200)
	effect := result.Str("id")
	if result.Str("outcome") != "held" || sends.Load() != 1 {
		t.Fatal("lost acknowledgement did not hold one transmission")
	}
	st := f.env.App.Store
	var sendsRecorded int
	if err := st.Pool.QueryRow(t.Context(), `SELECT count(*) FROM delivery_attempts WHERE delivery_id=$1 AND transmission_reserved_at IS NOT NULL`, effect).Scan(&sendsRecorded); err != nil || sendsRecorded != 1 {
		t.Fatalf("reserved transmissions %d: %v", sendsRecorded, err)
	}
	sqlExec(f, `UPDATE idempotency_keys SET created_at=now()-interval '2 days',finished_at=now()-interval '2 days' WHERE effect_id=$1`, effect)
	if _, err := st.Housekeeping(t.Context(), 72*time.Hour, 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	if recovered := client.Post(path, input).Want(200); recovered.Str("id") != effect || recovered.Str("outcome") != "held" || sends.Load() != 1 {
		t.Fatal("retry replaced or retransmitted held work")
	}
	headers := observed.Load().(http.Header)
	payload, err := json.Marshal(store.EffectReceipt{EffectID: headers.Get("X-Wrongendpoint-Effect-Id"), WorkspaceID: f.c.Workspace,
		TransmissionID: headers.Get("X-Wrongendpoint-Transmission-Id"), Generation: headers.Get("X-Wrongendpoint-Effect-Generation"),
		Action: "destination.test", Disposition: "applied", ExpiresAt: time.Now().Add(5 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := json.Marshal(map[string][]byte{"payload": payload, "signature": ed25519.Sign(key, payload)})
	if err != nil {
		t.Fatal(err)
	}
	rpath := "/effects/" + effect + "/reconcile"
	body := map[string]string{"evidence": string(evidence)}
	f.c.Post(rpath, map[string]string{"evidence": ""}).Want(422)
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_effect_audit CHECK (action<>'effect.reconcile') NOT VALID`)
	f.c.Post(rpath, body).Want(503)
	client.Post(path, input).Want(200).Str("outcome")
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_effect_audit`)
	startRace := make(chan struct{})
	var racing sync.WaitGroup
	racing.Go(func() {
		<-startRace
		if _, err := st.Housekeeping(t.Context(), 72*time.Hour, 72*time.Hour); err != nil {
			t.Error(err)
		}
	})
	racing.Go(func() {
		<-startRace
		again := client.Post(path, input).Want(200)
		if again.Str("id") != effect || (again.Str("outcome") != "held" && again.Str("outcome") != "protected") {
			t.Error("retry raced settlement into a different effect")
		}
	})
	close(startRace)
	f.c.Post(rpath, body).Want(200)
	racing.Wait()
	f.c.Post(rpath, body).Want(409)
	if _, err := st.Housekeeping(t.Context(), 72*time.Hour, 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	if recovered := client.Post(path, input).Want(200); recovered.Str("id") != effect || recovered.Str("outcome") != "protected" || sends.Load() != 1 {
		t.Fatal("terminal replay window lost the operation binding")
	}
}

func TestSynchronousIntentReclaimsOnlyUnreservedSlot(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	sink := newSink(t)
	dest := f.destination("bounded owner", sink.URL, nil)
	env := f.c.Post("/environments", map[string]string{"name": "Pending effect"}).Want(201).Str("id")
	ref := f.c.Post("/environment-secrets", map[string]any{"name": "Pending credential", "environment_id": env,
		"auth": map[string]string{"type": "bearer", "token": "fixture-pending-secret"}}).Want(201).Str("id")
	profile := f.c.Post("/auth-profiles", map[string]any{"name": "Pending effect", "origin": sink.URL, "environment_id": env, "secret_id": ref, "secret_revision": 1}).Want(201).Str("id")
	sqlExec(f, `UPDATE workspaces SET outbound_slots=1 WHERE id=$1`, f.c.Workspace)
	st, ctx := f.env.App.Store, t.Context()
	d, err := st.GetDestination(ctx, f.c.Workspace, dest, false)
	if err != nil {
		t.Fatal(err)
	}
	owner := f.c.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	start := store.StartIdentity{WorkspaceID: f.c.Workspace, Actor: "user:" + owner, Key: "fixture-unsigned-start", RequestHash: []byte("fixture request hash")}
	var effect *store.EffectOperation
	if err := st.Atomic(ctx, func(ctx context.Context) error {
		var err error
		effect, _, err = st.CreateProfileEffect(ctx, start, d, profile, 1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	a, err := st.ClaimProfileEffect(ctx, f.c.Workspace, start.Actor, effect.ID, d, profile, 1, "lost-owner")
	if err != nil || a == nil {
		t.Fatalf("effect claim unavailable: %v", err)
	}
	sqlExec(f, `UPDATE deliveries SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, effect.ID)
	reaped, err := st.ReapExpiredLeases(ctx, 10)
	if err != nil || len(reaped) != 1 || reaped[0].Status != "pending" {
		t.Fatalf("pre-intent loss: %v %v", reaped, err)
	}
	sqlExec(f, `UPDATE deliveries SET next_attempt_at=clock_timestamp() WHERE id=$1`, effect.ID)
	b, err := st.ClaimProfileEffect(ctx, f.c.Workspace, start.Actor, effect.ID, d, profile, 1, "replacement-owner")
	if err != nil || b == nil || b.Attempt != 2 {
		t.Fatalf("unused slot was not recovered: %v", err)
	}
	if ok, err := st.ReserveDeliveryTransmission(ctx, a, "lost-owner", true); ok || err != nil {
		t.Fatalf("lost owner reserved a send: %v %v", ok, err)
	}
	if ok, err := st.ReserveDeliveryTransmission(ctx, b, "replacement-owner", true); !ok || err != nil {
		t.Fatalf("replacement reservation failed: %v", err)
	}
	if ok, err := st.ReserveDeliveryTransmission(ctx, b, "replacement-owner", true); ok || err != nil {
		t.Fatalf("replacement reserved twice: %v %v", ok, err)
	}
	if got := sink.Count(); got != 0 {
		t.Fatalf("pre-dispatch fixture sent %d requests", got)
	}
}
