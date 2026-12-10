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

	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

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
	worker := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	janitor := worker.App.Janitor
	worker.App.Engine.CrashBeforeRecord = nil
	ctx := context.Background()
	st, pool, ws := f.env.App.Store, f.env.App.Pool, f.c.Workspace
	sink := newSink(t)

	ep1, _ := f.endpoint(map[string]any{"name": "default retention"})
	ep2, _ := f.endpoint(map[string]any{"name": "short retention", "retention_days": 7})
	dest := f.destination("d", sink.URL, nil)
	f.c.Patch("/destinations/"+dest, map[string]any{"paused": true}).Want(200)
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
	if code := f.c.Delete("/events/" + active).Want(409).Code(); code != "active_deliveries" {
		t.Errorf("delete with active delivery: %s", code)
	}
	pending := f.deliveries("&event_id=" + active)[0]["id"].(string)
	f.c.Post("/deliveries/"+pending+"/cancel", nil).Want(200)
	if err := janitor.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if exists(active) {
		t.Error("the event must be removed after its delivery finished")
	}

	if err := st.RebuildPublicSearch(ctx); err != nil {
		t.Fatal(err)
	}
	sqlExec(f, `UPDATE sessions SET expires_at = now() - interval '1 minute'`)
	sqlExec(f, `INSERT INTO idempotency_keys (workspace_id, key, request_hash, created_at) VALUES ($1, 'old', '\x00', now() - interval '2 days')`, ws)
	if err := janitor.Once(ctx); err != nil {
		t.Fatal(err)
	}
	var sessions, keys, checkpoints int
	err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM sessions),
		count(*) FILTER (WHERE actor <> 'system:search-repair'),
		count(*) FILTER (WHERE actor = 'system:search-repair')
		FROM idempotency_keys WHERE workspace_id = $1`, ws).Scan(&sessions, &keys, &checkpoints)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("After cleanup: sessions=%d, request keys=%d, search repair checkpoints=%d", sessions, keys, checkpoints)
	if sessions != 0 || keys != 0 || checkpoints != 1 {
		t.Fatal("housekeeping must expire sessions and request keys while retaining the search repair checkpoint")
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
	headers := githubSignature(t, "export-test-secret", binary)
	headers["Authorization"] = "Bearer inbound"
	raw(t, "POST", epURL, binary, headers)
	const second = `{"n":2}`
	_, e2 := send(t, epURL, second, githubSignature(t, "export-test-secret", []byte(second)))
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
	if len(lines) != 3 || lines[2]["kind"] != "end" || lines[2]["complete"] != true || lines[2]["count"] != float64(2) {
		t.Fatalf("want 2 exported events and a matching end record, got %v", lines)
	}
	decoded, _ := base64.StdEncoding.DecodeString(lines[0]["body_base64"].(string))
	if !bytes.Equal(decoded, binary) || lines[1]["id"] != e2 {
		t.Fatalf("export must contain the original bytes in chronological order: %v", lines[0]["body_base64"])
	}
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
	var wg sync.WaitGroup
	results := make([][]string, 6)
	errs := make([]error, 6)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = db.Migrate(ctx, pool, testutil.BaseConfig("").SecretKey)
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
	again, err := db.Migrate(ctx, pool, testutil.BaseConfig("").SecretKey)
	if err != nil || len(again) != 0 {
		t.Fatalf("second run must be a no-op: %v %v", again, err)
	}
	cur, want, err := db.SchemaVersion(ctx, pool)
	if err != nil || cur != want || cur != len(all) {
		t.Fatalf("schema version %d, want %d (%v)", cur, want, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO schema_migrations (version, name) VALUES ($1, 'from_the_future')`, len(all)+1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx, pool, testutil.BaseConfig("").SecretKey); err == nil || !strings.Contains(err.Error(), "newer than this binary") {
		t.Fatalf("newer schema must be refused, got %v", err)
	}
}
