package integration

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestDurableStartGenerationFencesStaleSettlement(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	ctx, st := t.Context(), f.env.App.Store
	start := store.StartIdentity{WorkspaceID: f.c.Workspace, Actor: "fixture", Key: "reclaimed", RequestHash: []byte("first-fingerprint")}
	generation, _, err := st.BeginIdempotent(ctx, start)
	if err != nil || generation == "" {
		t.Fatalf("first reservation: %q %v", generation, err)
	}
	sqlExec(f, `UPDATE idempotency_keys SET created_at=now()-interval '2 days' WHERE generation=$1`, generation)
	if _, err := st.Housekeeping(ctx, 72*time.Hour, 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	start.RequestHash = []byte("next-fingerprint")
	next, _, err := st.BeginIdempotent(ctx, start)
	if err != nil || next == "" || next == generation {
		t.Fatalf("second reservation: %q %v", next, err)
	}
	if err := st.FinishIdempotent(ctx, start, generation, 201, []byte("obsolete"), ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stale settlement returned %v", err)
	}
	if err := st.DeleteIdempotent(ctx, start, generation); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("stale deletion returned %v", err)
	}
	if err := st.FinishIdempotent(ctx, start, next, 201, []byte("current"), ""); err != nil {
		t.Fatal(err)
	}
	result, err := st.LookupStart(ctx, start)
	if err != nil || result == nil || string(result.Response) != "current" {
		t.Fatalf("current generation unavailable: %v", err)
	}
}

func TestDurableStartReplay(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	_, url := f.endpoint(nil)
	_, event := send(t, url, "replay body", nil)
	sink := newSink(t)
	dest := f.destination("replay sink", sink.URL, nil)
	input := map[string]any{"event_ids": []string{event}, "destination_id": dest}
	headers := map[string]string{"Idempotency-Key": "concurrent-replay"}
	owner := *f.c
	owner.Headers = headers
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Go(func() {
			<-start
			resp := owner.Post("/replays", input)
			if resp.Status != 201 && (resp.Status != 409 || resp.Code() != "idempotency_in_progress") {
				t.Errorf("unexpected replay status %d, %s", resp.Status, resp.Raw)
			}
		})
	}
	close(start)
	wg.Wait()
	result := owner.Post("/replays", input).Want(201)
	if result.Header.Get("Idempotent-Replayed") != "true" {
		t.Fatal("the original transaction did not retain the result")
	}
	resultID := result.Str("id")
	if n := len(f.c.Get("/replays").Want(200).Items()); n != 1 {
		t.Fatalf("same-key race started %d replays", n)
	}
	if code := owner.Post("/replays", map[string]any{"event_ids": []string{event}, "destination_id": dest,
		"note": "changed request"}).Want(409).Code(); code != "idempotency_key_reused" {
		t.Fatalf("mismatch returned %s", code)
	}

	// Simulate a lost response after commit and age the cache while the
	// detached worker is still stopped.
	st := f.env.App.Store
	sqlExec(f, `UPDATE idempotency_keys SET created_at=now()-interval '2 days',finished_at=now()-interval '2 days'
		WHERE replay_id=$1`, resultID)
	if _, err := st.Housekeeping(t.Context(), 72*time.Hour, 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	if code := owner.Post("/replays", input).Want(409).Code(); code != "idempotency_response_unavailable" {
		t.Fatalf("open replay lost its identity: %s", code)
	}
	var empty bool
	if err := st.Pool.QueryRow(t.Context(), `SELECT response IS NULL FROM idempotency_keys WHERE replay_id=$1`, resultID).Scan(&empty); err != nil || !empty {
		t.Fatalf("expired replay response still stored: %v", err)
	}

	testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	f.waitDeliveries("&replay_id="+resultID, "succeeded", 1, 8*time.Second)
	if _, err := st.Housekeeping(t.Context(), 72*time.Hour, 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	owner.Post("/replays", input).Want(409)
	if sink.Count() != 1 {
		t.Fatalf("receiver saw %d sends", sink.Count())
	}
}
