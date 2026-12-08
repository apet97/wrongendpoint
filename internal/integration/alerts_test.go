package integration

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestAlertRulesUseWorkerLockCooldownAndHistory(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	sink := newSink(t)
	notify := f.destination("notify", sink.URL, map[string]any{"auth": map[string]string{"type": "bearer", "token": "fixture-alert-auth"}})
	source := f.destination("subject", sink.URL, nil)
	ep, url := f.endpoint(nil)
	f.route(ep, []string{source}, nil)
	_, dead := send(t, url, "dead", nil)
	_, due := send(t, url, "queued", nil)
	ctx := context.Background()
	sql := func(q string, args ...any) {
		t.Helper()
		if _, err := f.env.App.Pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	sql(`update deliveries set status='dead' where event_id=$1`, dead)
	sql(`update deliveries set next_attempt_at=now()-interval '3 minutes' where event_id=$1`, due)
	sql(`update destinations set paused=true where id=$1`, source)
	sql(`update destination_state set consecutive_failures=3 where destination_id=$1`, source)
	member := invite(t, f.env, f.c, "alerts-member@example.invalid", "member")
	body := func(kind, format string, threshold int) map[string]any {
		b := map[string]any{"name": kind, "kind": kind, "format": format, "destination_id": notify, "threshold": threshold, "cooldown_seconds": 120, "enabled": true}
		if kind == "destination_failing" {
			b["subject_destination_id"] = source
		}
		return b
	}
	b := body("destination_failing", "slack", 3)
	member.Post("/alert-rules", b).Want(403)
	first := f.c.Post("/alert-rules", b).Want(201).Str("id")
	f.c.Post("/alert-rules", body("dead_letters_over", "generic", 0)).Want(201)
	f.c.Post("/alert-rules", body("queue_oldest_due_over", "generic", 60)).Want(201)
	f.c.Post("/alert-rules", body("dead_letters_over", "generic", 1)).Want(201)
	if n := len(f.c.Get("/alert-history").Want(200).Items()); n != 0 {
		t.Fatal("api role sent alerts")
	}
	tx, err := f.env.App.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	// Fence the workers of this fixture while other schemas continue evaluating.
	if _, err = tx.Exec(ctx, `select pg_advisory_xact_lock($1, current_schema()::regnamespace::oid::int)`, int32(0x5745414c)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	}
	time.Sleep(1200 * time.Millisecond)
	if sink.Count() != 0 {
		t.Fatal("worker evaluated without advisory lock")
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	history := func() []map[string]any { return f.c.Get("/alert-history").Want(200).Items() }
	testutil.Eventually(t, 8*time.Second, "all three alert outcomes", func() bool {
		h := history()
		if len(h) != 3 {
			return false
		}
		for _, v := range h {
			if v["outcome"] != "sent" {
				return false
			}
		}
		return true
	})
	seen := map[string]bool{}
	transmissions := map[string]map[string]any{}
	for _, firing := range history() {
		op, ok := firing["receiver_operation"].(map[string]any)
		if !ok || op["id"] != firing["id"] || op["status"] != "settled" {
			t.Fatal("the receiver operation did not settle under its firing identity")
		}
		transmissions[firing["id"].(string)] = op
		if firing["response_status"] != nil {
			t.Fatal("alert history disclosed a credential-bound receiver status")
		}
	}
	for _, r := range sink.Requests() {
		id := r.Header.Get("X-WrongEndpoint-Alert-Id")
		op := transmissions[id]
		if r.Header.Get("Authorization") != "Bearer fixture-alert-auth" || r.Header.Get("X-WrongEndpoint-Effect-Id") != id ||
			op == nil || r.Header.Get("X-WrongEndpoint-Transmission-Id") != op["transmission_id"] ||
			r.Header.Get("X-WrongEndpoint-Effect-Generation") != op["generation"] {
			t.Fatal("alert wire identity did not match the firing and transmission in history")
		}
		delete(transmissions, id)
		var obj map[string]any
		if err := json.Unmarshal(r.Body, &obj); err != nil {
			t.Fatal(err)
		}
		if obj["text"] != nil {
			seen["slack"] = true
		} else if k, ok := obj["type"].(string); ok {
			seen[k] = true
		}
	}
	if len(seen) != 3 || !seen["slack"] || !seen["dead_letters_over"] || !seen["queue_oldest_due_over"] {
		t.Fatal(seen)
	}
	sql(`update alert_rules set next_check=now()`)
	time.Sleep(1100 * time.Millisecond)
	if sink.Count() != 3 {
		t.Fatal("cooldown did not hold across workers")
	}
	f.c.Do("DELETE", "/alert-rules/"+first, nil).Want(204)
	if len(history()) != 3 {
		t.Fatal("deletion erased firing history")
	}
}
