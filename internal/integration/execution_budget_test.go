package integration

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestCaptureStorageBudgetAcrossAPIReplicas(t *testing.T) {
	apiOnly := func(c *testutilConfig) { c.Role = "api" }
	f := newFixture(t, testutil.Options{Config: apiOnly})
	replica := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: apiOnly})
	const payload = "1234567"
	sqlExec(f, `UPDATE workspaces SET max_events=10,max_storage_bytes=$2 WHERE id=$1`, f.c.Workspace, len(payload)*3)
	_, first := f.endpoint(nil)
	second := replica.BaseURL + strings.TrimPrefix(first, f.env.BaseURL)
	start, status := make(chan struct{}), make(chan int, 24)
	for i := range cap(status) {
		go func() {
			<-start
			target := first
			if i%2 != 0 {
				target = second
			}
			resp, err := http.Post(target, "text/plain", strings.NewReader(payload))
			if err != nil {
				t.Error(err)
				status <- 0
				return
			}
			resp.Body.Close()
			status <- resp.StatusCode
		}()
	}
	close(start)
	codes := make(map[int]int)
	for range cap(status) {
		codes[<-status]++
	}
	if codes[http.StatusOK] != 3 || codes[http.StatusInsufficientStorage] != cap(status)-3 {
		t.Fatalf("storage admission raced across replicas: %v", codes)
	}
	count, bytes, err := f.env.App.Store.ReadUsage(t.Context(), f.c.Workspace)
	if err != nil || count != 3 || bytes != 3*int64(len(payload)) {
		t.Fatalf("durable budget differs from admitted captures: %d %d %v", count, bytes, err)
	}
	firstEvent := f.c.Get("/events").Want(200).Items()[0]["id"].(string)
	f.c.Delete("/events/" + firstEvent).Want(204)
	if code, _ := send(t, second, payload, nil); code != http.StatusOK {
		t.Fatalf("committed delete did not release storage: HTTP %d", code)
	}
	sqlExec(f, `UPDATE workspaces SET max_storage_bytes=0 WHERE id=$1`, f.c.Workspace)
	sqlExec(f, `ALTER TABLE workspace_usage ADD CONSTRAINT reject_charge CHECK(event_count<>4) NOT VALID`)
	if code, _ := send(t, second, payload, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("failed budget write returned HTTP %d", code)
	}
	if n := countRows(f, `SELECT count(*) FROM events WHERE workspace_id=$1`, f.c.Workspace); n != 3 {
		t.Fatal("failed quota update did not roll back capture admission")
	}
}

func TestExecutionBudgetWorkspaceSlotsAcrossDestinations(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	sqlExec(f, `UPDATE workspaces SET outbound_slots=1 WHERE id=$1`, f.c.Workspace)
	var active, peak, sends atomic.Int32
	handler := func(_ int, _ received) (int, string, time.Duration) {
		n := active.Add(1)
		defer active.Add(-1)
		for v := peak.Load(); v < n && !peak.CompareAndSwap(v, n); v = peak.Load() {
		}
		sends.Add(1)
		time.Sleep(80 * time.Millisecond)
		return 200, "", 0
	}
	a, b := newSink(t), newSink(t)
	a.setHandler(handler)
	b.setHandler(handler)
	id, ingress := f.endpoint(nil)
	f.route(id, []string{f.destination("a", a.URL, nil), f.destination("b", b.URL, nil)}, nil)
	for range 3 {
		send(t, ingress, "budget fixture", nil)
	}
	for range 2 {
		testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	}
	f.waitDeliveries("", "succeeded", 6, 10*time.Second)
	if peak.Load() != 1 || sends.Load() != 6 {
		t.Fatalf("workspace peak %d, receiver sends %d", peak.Load(), sends.Load())
	}
	var reservations int
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT count(transmission_reserved_at) FROM delivery_attempts WHERE workspace_id=$1`, f.c.Workspace).
		Scan(&reservations); err != nil || reservations != 6 {
		t.Fatalf("workspace reservations %d: %v", reservations, err)
	}
}
