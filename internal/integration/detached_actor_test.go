package integration

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestDetachedExecutionReclaimsCommittedProfileStart(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role, c.DestinationVerification = "api", "required" }})
	var proof atomic.Value
	var sends atomic.Int32
	consumer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", proof.Load().(string))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Header.Get("Authorization") != "Bearer detached-worker-credential" {
			t.Error("detached worker did not use the saved profile revision")
		}
		sends.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer consumer.Close()
	d := f.destination("detached consumer", consumer.URL, nil)
	proof.Store(f.c.Get("/destinations/" + d).Want(200).Str("verification_code"))
	f.c.Post("/destinations/"+d+"/verify", nil).Want(200)
	env := f.c.Post("/environments", map[string]string{"name": "Detached"}).Want(201).Str("id")
	secret := f.c.Post("/environment-secrets", map[string]any{"name": "Detached", "environment_id": env,
		"auth": map[string]string{"type": "bearer", "token": "detached-worker-credential"}}).Want(201).Str("id")
	p := f.c.Post("/auth-profiles", map[string]any{"name": "Detached", "origin": consumer.URL, "environment_id": env,
		"secret_id": secret, "secret_revision": 1}).Want(201).Str("id")
	// Hold the workspace's only claim slot until the API has committed both
	// operations. The API runs without a worker or a local notification loop.
	sqlExec(f, `UPDATE workspaces SET outbound_slots=1 WHERE id=$1`, f.c.Workspace)
	ep, ingress := f.endpoint(nil)
	f.route(ep, []string{d}, map[string]any{"enabled": true})
	_, source := send(t, ingress, `{}`, nil)
	claims, err := f.env.App.Store.ClaimForDestination(t.Context(), d, "fixture-blocker", 1, time.Minute)
	if err != nil || len(claims) != 1 || claims[0].EventID != source {
		t.Fatalf("could not hold a real claim slot: %v %v", claims, err)
	}
	path := "/auth-profiles/" + p + "/test-destination"
	in := map[string]any{"destination_id": d, "revision": 1}
	makeToken := func(name string) (*testutil.Client, string) {
		r := f.c.Post("/tokens", map[string]any{"name": name, "scopes": []string{"auth-profiles:use", "destinations:write"}}).Want(201)
		c := f.c.WithToken(r.Str("secret"))
		c.Headers = map[string]string{"Idempotency-Key": "profile-detached-" + name}
		return c, r.Str("id")
	}
	revoked, token := makeToken("expired-grant")
	stale := revoked.Post(path, in).Want(200)
	use, _ := makeToken("current-grant")
	live := use.Post(path, in).Want(200)
	if stale.Str("outcome") != "pending" || live.Str("outcome") != "pending" || sends.Load() != 0 {
		t.Fatal("API-only starts did not wait for durable capacity")
	}
	f.c.Delete("/tokens/" + token).Want(204)
	blocker := claims[0]
	if ok, err := f.env.App.Store.CompleteAttempt(t.Context(), &blocker, "fixture-blocker", store.AttemptOutcome{Status: "failed", NextStatus: "cancelled"}); err != nil || !ok {
		t.Fatalf("could not release unconsumed slot: %v", err)
	}
	testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role, c.DestinationVerification = "worker", "required" }})
	testutil.Eventually(t, 10*time.Second, "detached worker send and settlement", func() bool {
		return countRows(f, `SELECT count(*) FROM deliveries WHERE id=$1 AND status='succeeded'`, live.Str("id")) == 1
	})
	if sends.Load() != 1 || countRows(f, `SELECT count(*) FROM delivery_attempts WHERE delivery_id=$1 AND transmission_reserved_at IS NOT NULL`, stale.Str("id")) != 0 {
		t.Fatal("worker exceeded the authorized effects")
	}
	if result := use.Post(path, in).Want(200); result.Str("id") != live.Str("id") || result.Str("outcome") != "protected" {
		t.Fatal("the caller did not recover the same committed effect")
	}
}

func TestDetachedExecutionRechecksServerStampedCaptureActor(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	m := f.c.Post("/mocks", map[string]any{"name": "API-only mock", "record_requests": true}).Want(201).Str("id")
	f.c.Post("/mocks/"+m+"/rules", map[string]any{"method": "POST", "path": "/fixture", "responses": []map[string]any{{"status": 202}}}).Want(201)
	tc := f.c.Post("/test-cases", map[string]any{"name": "API-only mock fixture", "target": map[string]string{"type": "mock", "id": m},
		"request":    map[string]string{"method": "POST", "path": "/fixture"},
		"assertions": []map[string]string{{"type": "status", "value": "202"}}}).Want(201).Str("id")
	mockRun := f.c.Post("/test-cases/"+tc+"/run", map[string]string{}).Want(200)
	if mockRun.Str("status") != "passed" {
		t.Fatal("API-only role did not execute the mock fixture")
	}
	mockEvent := mockRun.Map()["response"].(map[string]any)["event_id"].(string)
	owner := f.c.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	if countRows(f, `SELECT count(*) FROM events WHERE id=$1 AND origin='test' AND source='mock'
		AND initiating_actor_kind='user' AND initiating_actor_id=$2`, mockEvent, owner) != 1 {
		t.Fatal("in-process mock execution lost its server-stamped initiating actor")
	}
	sink := newSink(t)
	ep, url := f.endpoint(nil)
	f.route(ep, []string{f.destination("capture audit target", sink.URL, nil)}, nil)
	token := f.c.Post("/tokens", map[string]any{"name": "capture initiator", "scopes": []string{"events:write"}}).Want(201)
	id := f.c.WithToken(token.Str("secret")).Post("/endpoints/"+ep+"/send", map[string]string{"body": "revoked capture"}).Want(200).Str("event_id")
	var actor string
	sql := `SELECT coalesce(initiating_actor_id::text,'') FROM events WHERE workspace_id=$1 AND id=$2`
	if err := f.env.App.Pool.QueryRow(t.Context(), sql, f.c.Workspace, id).Scan(&actor); err != nil || actor != token.Str("id") {
		t.Fatalf("API capture did not persist the initiator: %v", err)
	}
	sqlExec(f, `UPDATE api_tokens SET revoked_at=clock_timestamp() WHERE id=$1`, actor)
	_, external := send(t, url, "ordinary ingress", map[string]string{"X-Wrongendpoint-Initiating-Actor-Id": actor})
	if err := f.env.App.Pool.QueryRow(t.Context(), sql, f.c.Workspace, external).Scan(&actor); err != nil || actor != "" {
		t.Fatalf("external capture forged an initiator: %v", err)
	}
	testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	f.waitDeliveries("&event_id="+external, "succeeded", 1, 10*time.Second)
	if requests := sink.Requests(); len(requests) != 1 || !bytes.Equal(requests[0].Body, []byte("ordinary ingress")) {
		t.Fatalf("unexpected receiver results after grant revocation: %d", len(requests))
	}
}
