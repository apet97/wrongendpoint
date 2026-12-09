package integration

import (
	"bytes"
	"crypto/ed25519"
	"github.com/apet97/wrongendpoint/internal/store"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestLegacyCELUpgradePinsFirstRenderedRequest(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	sink.setHandler(func(n int, _ received) (int, string, time.Duration) {
		if n == 1 {
			return 503, "retry", 0
		}
		return 200, "success", 0
	})
	dest := f.destination("Legacy rendering", sink.URL, map[string]any{"retry_policy": fastRetry(2)})
	ep, u := f.endpoint(nil)
	def := map[string]any{"name": "Legacy UUID", "endpoint_id": ep, "destination_ids": []string{dest},
		"transform": map[string]string{"body_expression": "uuid()"}}
	def["cel_mode"] = "strict-v1"
	f.c.Post("/routes", def).Want(422)
	delete(def, "cel_mode")
	delete(def, "transform")
	route := f.c.Post("/routes", def).Want(201).Str("id")
	sqlExec(f, `UPDATE routes SET filter='{"expression":"now() > timestamp(0)"}',
		transform='{"body_expression":"uuid()"}' WHERE id=$1`, route)
	if f.c.Get("/routes/"+route).Want(200).Str("cel_profile") != "legacy-route-v1" {
		t.Fatal("legacy decision is invisible")
	}
	_, event := send(t, u, "{}", nil)
	testutil.Eventually(t, 6*time.Second, "legacy transform retried", func() bool { return sink.Count() == 2 })
	rows := sink.Requests()
	if len(rows[0].Body) < 30 || !bytes.Equal(rows[0].Body, rows[1].Body) {
		t.Fatal("retry reevaluated volatile mapping")
	}
	if countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1 AND rendered_transform IS NOT NULL`, event) != 1 {
		t.Fatal("evaluated representation was not persisted")
	}
	f.c.Post("/routes/preview", map[string]string{"event_id": event, "route_id": route}).Want(422)
	sqlExec(f, `UPDATE routes SET filter='{"expression":"noSuchFunction()"}' WHERE id=$1`, route)
	if f.c.Get("/routes/"+route).Want(200).Str("cel_profile") != "invalid" {
		t.Fatal("classification failure is invisible")
	}
}

func TestLegacyCELUpgradeHoldsUnprovablePriorBytes(t *testing.T) {
	for _, action := range []string{"delete", "expire"} {
		t.Run(action, func(t *testing.T) {
			legacyCELHoldAndPurge(t, action)
		})
	}
}
func legacyCELHoldAndPurge(t *testing.T, action string) {
	pub, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.EffectReceiptKey = pub }})
	sink := newSink(t)
	sink.setHandler(func(int, received) (int, string, time.Duration) { return 503, "defer retry", 0 })
	retry := fastRetry(3)
	retry["initial_backoff_ms"], retry["max_backoff_ms"] = 5000, 5000
	dest := f.destination("Upgrade bytes", sink.URL, map[string]any{"retry_policy": retry})
	ep, u := f.endpoint(nil)
	r := f.c.Post("/routes", map[string]any{"name": "Prior renderer", "endpoint_id": ep, "destination_ids": []string{dest}}).Want(201).Str("id")
	sqlExec(f, `UPDATE routes SET transform='{"body_expression":"uuid()"}' WHERE id=$1`, r)
	_, event := send(t, u, `{"body":"fixture-retention-canary"}`, nil)
	saved := f.c.Post("/events/"+event+"/test-case", map[string]any{}).Want(201).Str("id")
	testutil.Eventually(t, 5*time.Second, "first transmission and retry recorded", func() bool {
		return countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1 AND status='pending' AND attempt_count=1`, event) == 1
	})
	if action == "delete" {
		// Keep encrypted bytes pinned to a policy other than the current one.
		sq := `UPDATE deliveries SET rendered_redaction='{"json_fields":["previous"]}',next_attempt_at=clock_timestamp() WHERE event_id=$1`
		sqlExec(f, sq, event)
	} else {
		// An older worker may have recorded an attempt without pinning bytes.
		sqlExec(f, `UPDATE deliveries SET rendered_transform=NULL,rendered_destination_version=NULL,rendered_redaction=NULL,
			next_attempt_at=clock_timestamp() WHERE event_id=$1`, event)
	}
	testutil.Eventually(t, 5*time.Second, "uncertain upgraded transform held", func() bool {
		return countRows(f, `SELECT count(*) FROM delivery_upgrade_holds h JOIN deliveries d ON d.id=h.delivery_id WHERE d.event_id=$1`, event) == 1
	})
	if sink.Count() != 1 {
		t.Fatal("unproven legacy representation was sent again")
	}
	var delivery string
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT id FROM deliveries WHERE event_id=$1`, event).Scan(&delivery); err != nil {
		t.Fatal(err)
	}
	if action == "delete" {
		f.c.Delete("/events/" + event).Want(204)
	} else {
		n, _, err := f.env.App.Store.DeleteExpiredEvents(t.Context(), store.RetentionTarget{WorkspaceID: f.c.Workspace}, time.Now().Add(time.Minute), 10)
		if n != 1 || err != nil {
			t.Fatalf("retention deleted %d (%v)", n, err)
		}
	}
	f.c.Get("/events/" + event).Want(404)
	if visible := f.c.Get("/test-cases/" + saved).Want(200); bytes.Contains(visible.Raw, []byte("fixture-retention-canary")) {
		t.Fatal("saved test retained the capture payload")
	}
	if countRows(f, `SELECT count(*) FROM deliveries WHERE id=$1`, delivery) != 0 ||
		countRows(f, `SELECT count(*) FROM delivery_attempts WHERE delivery_id=$1`, delivery) != 0 ||
		countRows(f, `SELECT count(*) FROM delivery_upgrade_holds WHERE delivery_id=$1 AND capture_start_id=$2
			AND purged_at IS NOT NULL AND transmission_id IS NOT NULL`, delivery, event) != 1 {
		t.Fatal("retention kept payload rows or lost the unresolved hold identity")
	}

	receipt := store.EffectReceipt{WorkspaceID: f.c.Workspace, EffectID: delivery, Action: "delivery.upgrade", Disposition: "applied", ExpiresAt: time.Now().Add(time.Minute)}
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT generation,transmission_id FROM delivery_upgrade_holds WHERE delivery_id=$1`, delivery).
		Scan(&receipt.Generation, &receipt.TransmissionID); err != nil {
		t.Fatal(err)
	}
	f.c.Post("/effects/"+delivery+"/reconcile", map[string]string{"evidence": string(signFixtureDocument(t, private, receipt))}).Want(200)
	if countRows(f, `SELECT count(*) FROM delivery_upgrade_holds WHERE delivery_id=$1 AND settled_at IS NOT NULL`, delivery) != 1 {
		t.Fatal("independent evidence did not settle the purged hold")
	}
}
