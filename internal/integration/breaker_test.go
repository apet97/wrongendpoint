package integration

import (
	"context"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"sync"
	"testing"
	"time"
)

func TestBreakerGatesClaimsAndAllowsOnlyOneProbe(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	ctx := context.Background()
	st := f.env.App.Store
	ep, url := f.endpoint(nil)
	dest := f.destination("breaker", newSink(t).URL, map[string]any{"max_concurrency": 5})
	path := "/destinations/" + dest
	policy := func(threshold, cooldown int) {
		t.Helper()
		f.c.Patch(path, map[string]any{"circuit_breaker": map[string]int{"consecutive_failures": threshold, "cooldown_seconds": cooldown}}).Want(200)
	}
	state := func(want string) {
		t.Helper()
		h := f.c.Get(path).Want(200).Map()["health"].(map[string]any)
		if h["circuit_state"] != want {
			t.Fatalf("circuit state: %v want %s", h["circuit_state"], want)
		}
	}
	state("disabled")
	f.c.Patch(path, map[string]any{"circuit_breaker": map[string]int{"consecutive_failures": 0, "cooldown_seconds": 30}}).Want(422)
	f.c.Patch(path+"?dry_run=true", map[string]any{"circuit_breaker": map[string]int{"consecutive_failures": 2, "cooldown_seconds": 60}}).Want(200)
	state("disabled")
	policy(2, 60)
	state("closed")
	f.route(ep, []string{dest}, nil)
	for i := 0; i < 10; i++ {
		send(t, url, "event", nil)
	}
	claim := func(n int, want int) []store.ClaimedDelivery {
		t.Helper()
		rows, err := st.ClaimForDestination(ctx, dest, "test", n, time.Minute)
		if err != nil || len(rows) != want {
			t.Fatalf("claims: %d, %v, want %d", len(rows), err, want)
		}
		return rows
	}
	finish := func(c *store.ClaimedDelivery, ok bool) {
		t.Helper()
		out := store.AttemptOutcome{Status: "failed", NextStatus: "dead", ErrorKind: "connect"}
		if ok {
			out.Status, out.NextStatus, out.ErrorKind = "succeeded", "succeeded", ""
		}
		if _, err := st.CompleteAttempt(ctx, c, "test", out); err != nil {
			t.Fatal(err)
		}
	}
	first := claim(3, 3)
	finish(&first[0], false)
	state("closed")
	finish(&first[1], false)
	state("open")
	claim(5, 0)
	finish(&first[2], true)
	state("open")
	pending := f.c.Get("/deliveries?status=pending").Want(200).Items()[0]["id"].(string)
	if v := f.c.Get("/deliveries/" + pending + "/diagnosis").Want(200).Str("classification"); v != "circuit_open" {
		t.Fatal(v)
	}
	expire := func() {
		t.Helper()
		if _, err := f.env.App.Pool.Exec(ctx, `update destination_breakers set open_until=now()-interval '1 second' where destination_id=$1`, dest); err != nil {
			t.Fatal(err)
		}
	}
	expire()
	state("half_open")
	var wg sync.WaitGroup
	results := make(chan []store.ClaimedDelivery, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows, err := st.ClaimForDestination(ctx, dest, "test", 5, time.Minute)
			if err != nil {
				t.Errorf("claim: %v", err)
			}
			results <- rows
		}()
	}
	wg.Wait()
	close(results)
	var probes []store.ClaimedDelivery
	for r := range results {
		probes = append(probes, r...)
	}
	if len(probes) != 1 {
		t.Fatalf("competing workers claimed %d probes", len(probes))
	}
	claim(5, 0)
	finish(&probes[0], false)
	state("open")
	claim(5, 0)
	expire()
	lost := claim(5, 1)[0]
	for _, item := range []struct{ query, id string }{
		{`update destination_breakers set probe_until=now()-interval '1 second' where destination_id=$1`, dest},
		{`update delivery_attempts set lease_expires_at=now()-interval '1 second' where id=$1`, lost.AttemptID},
		{`update deliveries set lease_expires_at=now()-interval '1 second' where id=$1`, lost.ID},
	} {
		if _, err := f.env.App.Pool.Exec(ctx, item.query, item.id); err != nil {
			t.Fatal(err)
		}
	}
	next := claim(5, 1)
	finish(&lost, true)
	state("half_open")
	claim(5, 0)
	finish(&next[0], true)
	state("closed")
	last := claim(2, 2)
	policy(0, 0)
	state("disabled")
	finish(&last[0], false)
	state("disabled")
	claim(2, 2)
}
