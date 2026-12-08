package integration

import (
	"bytes"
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
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	sink.setHandler(func(int, received) (int, string, time.Duration) { return 503, "defer retry", 0 })
	retry := fastRetry(3)
	retry["initial_backoff_ms"], retry["max_backoff_ms"] = 5000, 5000
	dest := f.destination("Upgrade bytes", sink.URL, map[string]any{"retry_policy": retry})
	ep, u := f.endpoint(nil)
	r := f.c.Post("/routes", map[string]any{"name": "Prior renderer", "endpoint_id": ep, "destination_ids": []string{dest}}).Want(201).Str("id")
	sqlExec(f, `UPDATE routes SET transform='{"body_expression":"uuid()"}' WHERE id=$1`, r)
	_, event := send(t, u, "{}", nil)
	testutil.Eventually(t, 5*time.Second, "first transmission and retry recorded", func() bool {
		return countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1 AND status='pending' AND attempt_count=1`, event) == 1
	})
	// Reproduce the persisted shape left by a pre-snapshot worker after
	// recording an attempt whose transform cannot be evaluated twice.
	sqlExec(f, `UPDATE deliveries SET rendered_transform=NULL,rendered_destination_version=NULL,rendered_redaction=NULL,
		next_attempt_at=clock_timestamp() WHERE event_id=$1`, event)
	testutil.Eventually(t, 5*time.Second, "uncertain upgraded transform held", func() bool {
		return countRows(f, `SELECT count(*) FROM delivery_upgrade_holds h JOIN deliveries d ON d.id=h.delivery_id WHERE d.event_id=$1`, event) == 1
	})
	if sink.Count() != 1 {
		t.Fatal("unproven legacy representation was sent again")
	}
}
