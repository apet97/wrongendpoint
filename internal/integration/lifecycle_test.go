package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wrongendpoint/wrongendpoint/internal/db"
	"github.com/wrongendpoint/wrongendpoint/internal/ids"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
	"github.com/wrongendpoint/wrongendpoint/internal/testutil"
)

// oldID returns a unique identifier whose embedded timestamp is `age` in the past.
func oldID(age time.Duration, n int) string {
	base := ids.FromTime(time.Now().Add(-age))
	return base[:len(base)-4] + fmt.Sprintf("%04x", n)
}

func insertOldEvent(t testing.TB, st *store.Store, ws, endpointID string, age time.Duration, n int, deliveries ...store.NewDelivery) string {
	t.Helper()
	ev := &store.EventRow{WorkspaceID: ws, Body: []byte(`{"old":true}`)}
	ev.ID = oldID(age, n)
	ev.Source, ev.EndpointID, ev.Origin = "endpoint", &endpointID, "ingest"
	ev.ReceivedAt = time.Now().Add(-age)
	ev.Method, ev.Path, ev.VerificationStatus, ev.SchemaStatus, ev.Accepted = "POST", "/", "none", "none", true
	for i := range deliveries {
		deliveries[i].EventID = ev.ID
	}
	if err := st.InsertEventWithDeliveries(context.Background(), ev, deliveries); err != nil {
		t.Fatalf("insert old event: %v", err)
	}
	return ev.ID
}

func TestRetentionCleanup(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	// A worker in the same process is not wanted here: deliveries must stay pending.
	worker := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	janitor := worker.App.Janitor
	worker.App.Engine.CrashBeforeRecord = nil
	ctx := context.Background()
	st, pool, ws := f.env.App.Store, f.env.App.Pool, f.c.Workspace
	sink := newSink(t)

	ep1, _ := f.endpoint(map[string]any{"name": "default retention"})
	ep2, _ := f.endpoint(map[string]any{"name": "short retention", "retention_days": 7})
	dest := f.destination("d", sink.URL, nil)
	f.c.Patch("/destinations/"+dest, map[string]any{"paused": true}).Want(200) // keep deliveries pending
	day := 24 * time.Hour
	mk := func(status string) store.NewDelivery {
		return store.NewDelivery{ID: ids.New(), DestinationID: dest, Trigger: "route", MaxAttempts: 3, DeadlineAt: time.Now().Add(time.Hour)}
	}
	expired := insertOldEvent(t, st, ws, ep1, 40*day, 1)
	recent := insertOldEvent(t, st, ws, ep1, 10*day, 2)
	shortExpired := insertOldEvent(t, st, ws, ep2, 10*day, 3)
	shortRecent := insertOldEvent(t, st, ws, ep2, 3*day, 4)
	active := insertOldEvent(t, st, ws, ep1, 40*day, 5, mk("pending"))
	finished := insertOldEvent(t, st, ws, ep1, 40*day, 6, mk("pending"))
	if _, err := pool.Exec(ctx, `UPDATE deliveries SET status = 'succeeded', completed_at = now() WHERE event_id = $1`, finished); err != nil {
		t.Fatal(err)
	}
	if err := st.ReconcileUsage(ctx, ws); err != nil {
		t.Fatal(err)
	}

	if err := janitor.Once(ctx); err != nil {
		t.Fatal(err)
	}
	exists := func(id string) bool {
		var ok bool
		pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE id = $1)`, id).Scan(&ok) //nolint:errcheck
		return ok
	}
	for name, c := range map[string]struct {
		id   string
		want bool
	}{
		"older than workspace retention":           {expired, false},
		"inside workspace retention":               {recent, true},
		"older than the endpoint override":         {shortExpired, false},
		"inside the endpoint override":             {shortRecent, true},
		"expired but needed by a pending delivery": {active, true},
		"expired with only finished deliveries":    {finished, false},
	} {
		if exists(c.id) != c.want {
			t.Errorf("%s: exists=%v, want %v", name, exists(c.id), c.want)
		}
	}
	var orphans int
	pool.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE event_id = $1`, finished).Scan(&orphans) //nolint:errcheck
	if orphans != 0 {
		t.Error("deliveries of a removed event must be removed with it")
	}
	if u := f.c.Get("/workspace/usage").Want(200).Map(); u["event_count"] != float64(3) {
		t.Errorf("usage after cleanup: %v", u["event_count"])
	}
	// The API refuses to delete an event with an active delivery, too.
	if code := f.c.Delete("/events/" + active).Want(409).Code(); code != "active_deliveries" {
		t.Errorf("delete with active delivery: %s", code)
	}
	// Once the delivery is finished, the next pass removes the event.
	pending := f.deliveries("&event_id=" + active)[0]["id"].(string)
	f.c.Post("/deliveries/"+pending+"/cancel", nil).Want(200)
	if err := janitor.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if exists(active) {
		t.Error("the event must be removed after its delivery finished")
	}

	// Housekeeping: expired sessions and stale idempotency keys.
	pool.Exec(ctx, `UPDATE sessions SET expires_at = now() - interval '1 minute'`)                                                                         //nolint:errcheck
	pool.Exec(ctx, `INSERT INTO idempotency_keys (workspace_id, key, request_hash, created_at) VALUES ($1, 'old', '\x00', now() - interval '2 days')`, ws) //nolint:errcheck
	if err := janitor.Once(ctx); err != nil {
		t.Fatal(err)
	}
	var sessions, keys int
	pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM sessions), (SELECT count(*) FROM idempotency_keys)`).Scan(&sessions, &keys) //nolint:errcheck
	if sessions != 0 || keys != 0 {
		t.Errorf("housekeeping left %d sessions and %d idempotency keys", sessions, keys)
	}
	f.c.Get("/auth/me").Want(401)
}

func TestExportAndEndpointDeletion(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	epID, epURL := f.endpoint(map[string]any{"verification": map[string]any{"provider": "github"}, "secret": "export-test-secret"})
	dest := f.destination("d", sink.URL, map[string]any{"auth": map[string]any{"type": "bearer", "token": "destination-bearer-credential"}})
	f.route(epID, []string{dest}, nil)
	binary := []byte{0, 1, 2, 0xff}
	raw(t, "POST", epURL, binary, map[string]string{"Authorization": "Bearer inbound"})
	_, e2 := send(t, epURL, `{"n":2}`, nil)
	f.waitDeliveries("", "succeeded", 2, 10*time.Second)

	exp := f.c.Get("/export?type=events").Want(200)
	if !strings.HasPrefix(exp.Header.Get("Content-Disposition"), "attachment") || exp.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("export headers: %v", exp.Header)
	}
	var lines []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(exp.Raw))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("export line is not JSON: %v", err)
		}
		lines = append(lines, m)
	}
	if len(lines) != 2 {
		t.Fatalf("want 2 exported events, got %d", len(lines))
	}
	decoded, _ := base64.StdEncoding.DecodeString(lines[0]["body_base64"].(string))
	if !bytes.Equal(decoded, binary) || lines[1]["id"] != e2 {
		t.Fatalf("export must contain the original bytes in chronological order: %v", lines[0]["body_base64"])
	}
	// Configuration export never contains secrets or credentials.
	time.Sleep(50 * time.Millisecond)
	cfg := f.c.Get("/export?type=configuration").Want(200)
	text := string(cfg.Raw)
	for _, secret := range []string{"export-test-secret", "destination-bearer-credential", "we-verify-"} {
		if strings.Contains(text, secret) {
			t.Errorf("configuration export leaks %q", secret)
		}
	}
	for _, kind := range []string{`"kind":"endpoint"`, `"kind":"destination"`, `"kind":"route"`} {
		if !strings.Contains(text, kind) {
			t.Errorf("configuration export lacks %s", kind)
		}
	}
	f.c.Get("/export?type=deliveries").Want(200)
	// The export limiter (3, then one per 10 s) protects the database.
	if f.c.Get("/export?type=audit_log").Status != 429 {
		t.Error("the fourth export in a row should be rate limited")
	}
	found := false
	for _, e := range f.c.Get("/audit-log?action=workspace.export").Want(200).Items() {
		found = found || e["action"] == "workspace.export"
	}
	if !found {
		t.Error("exports must be audited")
	}

	// Deleting an endpoint removes its events, routes and deliveries; the destination stays.
	f.c.Delete("/endpoints/" + epID).Want(204)
	if n := len(f.c.Get("/events").Want(200).Items()); n != 0 {
		t.Errorf("events after endpoint deletion: %d", n)
	}
	if n := len(f.deliveries("")); n != 0 {
		t.Errorf("deliveries after endpoint deletion: %d", n)
	}
	if n := len(f.c.Get("/routes").Want(200).Items()); n != 0 {
		t.Errorf("routes after endpoint deletion: %d", n)
	}
	f.c.Get("/destinations/" + dest).Want(200)
	if u := f.c.Get("/workspace/usage").Want(200).Map(); u["event_count"] != float64(0) || u["storage_bytes"] != float64(0) {
		t.Errorf("usage after endpoint deletion: %v", u)
	}
	if resp, _ := raw(t, "POST", epURL, nil, nil); resp.StatusCode != 404 {
		t.Errorf("deleted endpoint still accepts requests: %d", resp.StatusCode)
	}
	// Workspace deletion needs explicit confirmation and removes everything.
	f.c.Delete("/workspace").Want(422)
	f.c.Delete("/workspace?confirm=Acme").Want(204)
	f.c.Get("/destinations").Want(404)
}

func TestMigrations(t *testing.T) {
	url := testutil.NewDatabase(t)
	ctx := context.Background()
	pool, err := db.Connect(ctx, url, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	all, err := db.Migrations()
	if err != nil || len(all) == 0 {
		t.Fatalf("migrations: %v", err)
	}
	// Concurrent starts (several replicas booting at once) apply each migration exactly once.
	var wg sync.WaitGroup
	results := make([][]string, 6)
	errs := make([]error, 6)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = db.Migrate(ctx, pool)
		}()
	}
	wg.Wait()
	applied := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("concurrent migrate: %v", errs[i])
		}
		applied += len(results[i])
	}
	if applied != len(all) {
		t.Fatalf("migrations applied %d times in total, want %d", applied, len(all))
	}
	again, err := db.Migrate(ctx, pool)
	if err != nil || len(again) != 0 {
		t.Fatalf("second run must be a no-op: %v %v", again, err)
	}
	cur, want, err := db.SchemaVersion(ctx, pool)
	if err != nil || cur != want || cur != len(all) {
		t.Fatalf("schema version %d, want %d (%v)", cur, want, err)
	}
	// A database from a newer release is refused instead of being used with old code.
	if _, err := pool.Exec(ctx, `INSERT INTO schema_migrations (version, name) VALUES ($1, 'from_the_future')`, len(all)+1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx, pool); err == nil || !strings.Contains(err.Error(), "newer than this binary") {
		t.Fatalf("newer schema must be refused, got %v", err)
	}
}
