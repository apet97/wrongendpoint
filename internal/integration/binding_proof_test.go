package integration

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/apet97/wrongendpoint/internal/testutil"
)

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
