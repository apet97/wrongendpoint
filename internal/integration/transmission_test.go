package integration

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestLegacyEffectPhysicalSend(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var count atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch count.Add(1) {
		case 1:
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
		case 2:
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("extra transmission")
		}
	}))
	defer sink.Close()
	endpoint, url := f.endpoint(nil)
	destination := f.destination("physical sender", sink.URL, map[string]any{
		"auth": map[string]string{"type": "bearer", "token": "fixture-token"},
	})
	f.route(endpoint, []string{destination}, nil)
	_, event := send(t, url, "payload", map[string]string{"Idempotency-Key": "caller-key"})
	delivery := f.waitDeliveries("&event_id="+event, "succeeded", 1, 10*time.Second)[0]
	id := delivery["id"].(string)
	var reserved, protected int
	err := f.env.App.Pool.QueryRow(t.Context(), `SELECT count(transmission_reserved_at),
		count(*) FILTER (WHERE transmission_protected AND transmission_revision IS NOT NULL)
		FROM delivery_attempts WHERE workspace_id=$1 AND delivery_id=$2`, f.c.Workspace, id).Scan(&reserved, &protected)
	if err != nil || reserved != 2 || protected != 2 || count.Load() != 2 || delivery["attempt_count"] != float64(2) {
		t.Fatalf("receiver saw %d transmissions, PostgreSQL reserved %d (%d protected), attempts %v, query error %v",
			count.Load(), reserved, protected, delivery["attempt_count"], err)
	}
}

func TestLegacyEffectPhysicalSendRejectsStaleDestination(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	sink := newSink(t)
	endpoint, url := f.endpoint(nil)
	destination := f.destination("rotated", sink.URL, nil)
	f.route(endpoint, []string{destination}, nil)
	send(t, url, "payload", nil)
	const worker = "fixture-worker"
	st := f.env.App.Store
	claims, err := st.ClaimForDestination(t.Context(), destination, worker, 1, 5*time.Second)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim failed: %v (%d claims)", err, len(claims))
	}
	claim := &claims[0]
	if ok, err := st.ReserveDeliveryTransmission(t.Context(), claim, "other-worker", false); err != nil || ok {
		t.Fatalf("wrong worker reservation returned %v, %v", ok, err)
	}
	if _, err := st.Pool.Exec(t.Context(), `UPDATE destinations SET url=$2 WHERE id=$1`, destination, sink.URL+"/changed"); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.ReserveDeliveryTransmission(t.Context(), claim, worker, false); err != nil || ok {
		t.Fatalf("stale destination reservation returned %v, %v", ok, err)
	}
}
