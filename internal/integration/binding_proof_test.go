package integration

import (
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestBindingProofOperatorAttestationPermitsOnlyBoundTests(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) {
		c.DestinationVerification, c.DestinationAttestationKey = "required", pub
	}})
	sink := newSink(t)
	id := f.destination("attested receiver", sink.URL+"/bound", nil)
	var generation string
	var revision int64
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT bootstrap_generation::text,dispatch_version FROM execution_cutover,destinations WHERE id=$1`, id).Scan(&generation, &revision); err != nil {
		t.Fatal(err)
	}
	p := store.DestinationAttestation{WorkspaceID: f.c.Workspace, ID: id, URL: sink.URL + "/bound", Revision: revision,
		Generation: generation, Protocol: "http", Action: "destination.test", ExpiresAt: time.Now().Add(time.Minute)}
	base := "/destinations/" + id
	attest := func(doc store.DestinationAttestation, signer ed25519.PrivateKey) *testutil.Resp {
		return f.c.Do(http.MethodPut, base+"/operator-attestation", map[string]string{"evidence": string(signFixtureDocument(t, signer, doc))})
	}
	_, wrong, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	attest(p, wrong).Want(422)
	stale := p
	stale.ExpiresAt = time.Now().Add(-time.Minute)
	attest(stale, key).Want(404)
	modified := p
	modified.URL = sink.URL + "/other"
	attest(modified, key).Want(404)
	f.c.Post(base+"/test", nil).Want(409)
	if sink.Count() != 0 {
		t.Fatal("denied attestations reached the receiver")
	}
	attest(p, key).Want(204)
	attest(p, key).Want(404)
	f.c.Post(base+"/test", nil).Want(200)
	for _, req := range []map[string]any{{"method": "POST", "path": "/altered"}, {"method": "POST", "query": "alt=1"}, {"method": "GET"}} {
		tc := f.c.Post("/test-cases", map[string]any{"name": "outside attestation", "target": map[string]any{"type": "destination", "id": id},
			"request": req, "assertions": []any{}}).Want(201).Str("id")
		f.c.Post("/test-cases/"+tc+"/run", map[string]string{}).Want(409)
	}
	e, capture := f.endpoint(nil)
	f.route(e, []string{id}, nil)
	_, event := send(t, capture, "outside attested action", nil)
	if n := countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1`, event); n != 0 {
		t.Fatal("test proof authorized route execution")
	}
	probe := f.c.Post("/tokens", map[string]any{"name": "bound test", "scopes": []string{"destinations:write"}}).Want(201).Str("secret")
	other := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role, c.DestinationVerification = "api", "required" }})
	other.NewClient().WithToken(probe).Post(base+"/test", nil).Want(409)
	f.c.Delete(base + "/operator-attestation").Want(204)
	f.c.Post(base+"/test", nil).Want(409)
	if requests := sink.Requests(); len(requests) != 1 || requests[0].Path != "/bound" {
		t.Fatal("proof change, revocation or another action reached the receiver")
	}
}

func TestBindingProofRevocationAndExpiry(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.DestinationVerification = "required" }})
	var hits atomic.Int32
	var code atomic.Value
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("X-WrongEndpoint-Verification-Request") == "1" {
			w.Header().Set("X-WrongEndpoint-Verification", code.Load().(string))
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer sink.Close()
	dest := f.destination("proof", sink.URL+"/original", nil)
	path := "/destinations/" + dest
	code.Store(f.c.Get(path).Want(200).Str("verification_code"))
	token := f.c.Post("/tokens", map[string]any{"name": "writer", "scopes": []string{"destinations:write"}}).Want(201).Str("secret")
	f.c.WithToken(token).Post(path+"/verify", nil).Want(403)
	sqlExec(f, `UPDATE destinations SET verified_at=now(), verification_method='not_required' WHERE id=$1`, dest)
	f.c.Post(path+"/test", nil).Want(409)
	sqlExec(f, `UPDATE destinations SET verified_at=now(), verification_method='challenge' WHERE id=$1`, dest)
	f.c.Post(path+"/test", nil).Want(409)
	if hits.Load() != 0 {
		t.Fatal("receiver contacted without proof")
	}
	f.c.Post(path+"/verify", nil).Want(200)
	d := f.c.Get(path).Want(200)
	if d.Map()["verified"] != true || d.Str("verification_expires_at") == "" {
		t.Fatal("the product did not record proof and expiry")
	}
	f.c.Post(path+"/test", nil).Want(200)
	f.c.Patch(path, map[string]any{"url": sink.URL + "/changed"}).Want(200)
	f.c.Post(path+"/test", nil).Want(409)
	f.c.Post(path+"/verify", nil).Want(200)
	f.c.Patch(path, map[string]any{"auth": map[string]string{"type": "bearer", "token": "fixture-value"}}).Want(200)
	f.c.Post(path+"/test", nil).Want(409)
	f.c.Post(path+"/verify", nil).Want(200)
	sqlExec(f, `UPDATE destinations SET verified_at=now()-interval '31 days',proof_revision=dispatch_version+1 WHERE id=$1`, dest)
	f.c.Post(path+"/test", nil).Want(409)
	if hits.Load() != 4 {
		t.Fatalf("receiver got %d requests, expected three challenges and one test", hits.Load())
	}
}

func TestNetworkVerificationBudgetAcrossReplicas(t *testing.T) {
	o := testutil.Options{Config: func(c *testutilConfig) { c.Role = "api"; c.DestinationVerification = "required" }}
	f := newFixture(t, o)
	o.DBURL = f.env.DBURL
	other := testutil.Start(t, o)
	token := f.c.Post("/tokens", map[string]any{"name": "verifier", "scopes": []string{"destinations:verify"}}).Want(201).Str("secret")
	clients := []*testutil.Client{f.c.WithToken(token), other.NewClient().WithToken(token)}
	for _, c := range clients {
		c.Workspace = f.c.Workspace
	}
	var hits atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer sink.Close()
	dest := f.destination("budget", sink.URL, nil)
	path := "/destinations/" + dest + "/verify"
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			resp := clients[i%len(clients)].Post(path, nil)
			if resp.Status != 200 && (resp.Status != 429 || resp.Code() != "verification_budget_exhausted") {
				t.Errorf("unexpected verification response %d %s", resp.Status, resp.Raw)
			}
		})
	}
	wg.Wait()
	var probes int
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT sends FROM verification_usage WHERE workspace_id=$1`, f.c.Workspace).Scan(&probes); err != nil {
		t.Fatal(err)
	}
	if probes != 6 || hits.Load() != 6 {
		t.Fatalf("charged %d probes, received %d, want 6 each", probes, hits.Load())
	}
}

func TestNetworkVerificationCanEnrollExplicitProofWhenOptional(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.DestinationVerification = "off" }})
	var challenge atomic.Value
	var probes atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") != "1" {
			t.Error("unexpected dispatch during explicit verification")
		}
		probes.Add(1)
		w.Header().Set("X-Wrongendpoint-Verification", challenge.Load().(string))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer sink.Close()
	id := f.destination("positive proof in optional mode", sink.URL+"/bound", nil)
	path := "/destinations/" + id
	challenge.Store(f.c.Get(path).Want(200).Str("verification_code"))
	if r := f.c.Post(path+"/verify", nil).Want(200); r.Map()["verified"] != true || r.Str("method") != "challenge" {
		t.Fatal("explicit verification did not establish positive proof")
	}
	if probes.Load() != 1 || countRows(f, `SELECT sends FROM verification_usage WHERE workspace_id=$1`, f.c.Workspace) != 1 {
		t.Fatal("explicit verification did not reserve its own probe")
	}
	if !f.c.Get(path).Want(200).Map()["verified"].(bool) || f.c.Get(path).Want(200).Str("verification_expires_at") == "" {
		t.Fatal("positive proof was not persisted for the auth profile picker")
	}
}
