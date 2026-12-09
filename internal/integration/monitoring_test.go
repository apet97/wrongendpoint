package integration

import (
	"bytes"
	"context"

	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func monitorPath(id string) string { return "/monitors/" + id }

func createHeartbeat(t *testing.T, f *fixture) api.MonitorCreated {
	t.Helper()
	var value api.MonitorCreated
	f.c.Post("/monitors", api.MonitorInput{Name: "Private heartbeat", Kind: "heartbeat", HeartbeatSeconds: 60, IncidentWindowSeconds: 180}).Want(201).JSON(&value)
	return value
}

func createSynthetic(t *testing.T, f *fixture, name string, dests []string, misfire string, first time.Time, tlsWarning int) api.MonitorCreated {
	t.Helper()
	steps := make([]api.WorkflowStep, len(dests))
	for i, dest := range dests {
		steps[i] = api.WorkflowStep{ID: string(rune('a' + i)), Kind: "http", DestinationID: dest}
		if i > 0 {
			steps[i].After = []string{steps[i-1].ID}
		}
	}
	var wf api.Workflow
	f.c.Post("/workflows", api.WorkflowDefinition{Name: name, Steps: steps}).Want(201).JSON(&wf)
	var value api.MonitorCreated
	f.c.Post("/monitors", api.MonitorInput{Name: name, Kind: "synthetic", TLSWarningDays: tlsWarning, IncidentWindowSeconds: 180,
		Schedule: &api.WorkflowScheduleInput{Name: name, WorkflowID: wf.ID, Revision: wf.Revision, FirstAt: first, Every: 60, Misfire: misfire}}).Want(201).JSON(&value)
	return value
}

func observations(t *testing.T, f *fixture, id string) []api.MonitorObservation {
	t.Helper()
	var value api.Page[api.MonitorObservation]
	f.c.Get(monitorPath(id) + "/observations").Want(200).JSON(&value)
	return value.Items
}

func TestSyntheticOccurrenceWorkersAndMisfire(t *testing.T) {
	f := automationAPI(t)
	var sent atomic.Int32
	_, dest := verifiedPublishingDestination(t, f, "Synthetic receiver", func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	start := time.Now().Add(-97 * time.Second)
	check := createSynthetic(t, f, "Journey", []string{dest, dest}, "once", start, 0)
	skipped := createSynthetic(t, f, "Skip stale slot", []string{dest}, "skip", start, 0)
	automationWorker(t, f, delivery.Config{})
	automationWorker(t, f, delivery.Config{})
	testutil.Eventually(t, 9*time.Second, "one persisted journey observation", func() bool {
		return len(observations(t, f, check.ID)) == 1
	})
	obs := observations(t, f, check.ID)[0]
	if obs.Status != "up" || obs.WorkflowRunID == nil || obs.ObservedAt.Sub(start.Add(time.Minute)).Abs() > time.Millisecond {
		t.Fatalf("unexpected observation: %+v", obs)
	}
	if sent.Load() != 2 || countRows(f, "SELECT count(*) FROM workflow_runs WHERE schedule_id=$1", check.ScheduleID) != 1 ||
		countRows(f, "SELECT count(*) FROM workflow_runs WHERE schedule_id=$1", skipped.ScheduleID) != 0 {
		t.Fatal("workers duplicated an occurrence or caught up a skipped interval")
	}
	if countRows(f, "SELECT count(*) FROM workflow_schedules WHERE id=$1 AND next_at>now()", skipped.ScheduleID) != 1 {
		t.Fatal("skip policy did not advance the schedule")
	}
}

func TestSyntheticTLSExpiredCertificate(t *testing.T) {
	f := automationAPI(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	expired := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	cert := &x509.Certificate{SerialNumber: big.NewInt(17), NotBefore: expired.Add(-time.Hour), NotAfter: expired,
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	sink := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(204)
	}))
	sink.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	sink.StartTLS()
	t.Cleanup(sink.Close)
	dest := f.destination("Expired certificate receiver", sink.URL, nil)
	// Enroll the fixture binding before starting the expired receiver check.
	sqlExec(f, "UPDATE destinations SET verified_at=statement_timestamp(),verification_method='challenge',proof_revision=dispatch_version+1 WHERE id=$1", dest)
	check := createSynthetic(t, f, "TLS lifetime", []string{dest}, "once", time.Now(), 14)
	automationWorker(t, f, delivery.Config{})
	testutil.Eventually(t, 9*time.Second, "persisted TLS observation", func() bool { return len(observations(t, f, check.ID)) == 1 })
	o := observations(t, f, check.ID)[0]
	if o.Status != "down" || o.Reason != "tls_expired" || o.CertificateExpiresAt == nil || !o.CertificateExpiresAt.Equal(expired) || requests.Load() != 0 {
		t.Fatalf("expired peer was not classified before HTTP: %+v, requests=%d", o, requests.Load())
	}
}

func capabilityRequest(t *testing.T, method, raw, host string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, raw, nil)
	if err != nil {
		t.Fatal("invalid capability URL")
	}
	req.Host = host
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cookie", "we_session=private-platform-cookie")
	req.Header.Set("Authorization", "Bearer "+strings.Repeat("a", 48))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal("capability request failed")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Set-Cookie") != "" {
		t.Fatal("invalid capability response caching or credentials")
	}
	return resp.StatusCode, string(body)
}

func dueHeartbeat(f *fixture, id string) {
	sqlExec(f, "UPDATE monitors SET heartbeat_due=clock_timestamp()-interval '20 milliseconds' WHERE id=$1", id)
	if err := f.env.App.Store.PollMonitoring(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

func TestHeartbeatOverdueRenewalAndRotation(t *testing.T) {
	f := automationAPI(t)
	m := createHeartbeat(t, f)
	if m.HeartbeatURL == "" {
		t.Fatal("missing one-time capability")
	}
	token := m.HeartbeatURL[strings.LastIndexByte(m.HeartbeatURL, '/')+1:]
	if countRows(f, "SELECT count(*) FROM monitors WHERE heartbeat_digest=$1 OR length(heartbeat_digest)<>64", token) != 0 {
		t.Fatal("capability was not hashed")
	}
	dueHeartbeat(f, m.ID)
	if got := observations(t, f, m.ID); len(got) != 1 || got[0].Reason != "heartbeat_overdue" {
		t.Fatalf("missing overdue observation: %+v", got)
	}
	if code, _ := capabilityRequest(t, http.MethodPost, m.HeartbeatURL, ""); code != 204 {
		t.Fatalf("heartbeat: %d", code)
	}
	if got := observations(t, f, m.ID); len(got) != 2 || got[0].Reason != "heartbeat_received" {
		t.Fatalf("missing recovery observation: %+v", got)
	}
	next := f.c.Post(monitorPath(m.ID)+"/rotate-heartbeat", nil).Want(200).Str("url")
	if code, _ := capabilityRequest(t, http.MethodPost, m.HeartbeatURL, ""); code != 404 {
		t.Fatalf("revoked heartbeat: %d", code)
	}
	if code, _ := capabilityRequest(t, http.MethodPost, next, ""); code != 204 {
		t.Fatalf("rotated heartbeat: %d", code)
	}
}

func TestMaintenanceStatusPublicProjection(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(map[bool]string{false: "shared", true: "split"}[split], func(t *testing.T) {
			f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) {
				c.Role = "api"
				if split {
					c.IngestBaseURL = &url.URL{Scheme: "http", Host: "ingest.example.test"}
				}
			}})
			m := createHeartbeat(t, f)
			var alerted atomic.Int32
			_, alertDestination := verifiedPublishingDestination(t, f, "Private alert receiver", func(w http.ResponseWriter, _ *http.Request) {
				alerted.Add(1)
				w.WriteHeader(204)
			})
			f.c.Post("/alert-rules", api.AlertInput{Kind: "monitor_incident", MonitorID: &m.ID, Name: "Maintenance alert",
				DestinationID: alertDestination, Format: "generic", CooldownSeconds: 1, Enabled: true}).Want(201)
			now := time.Now()
			f.c.Post(monitorPath(m.ID)+"/maintenance", api.MaintenanceInput{StartsAt: now, EndsAt: now.Add(time.Hour)}).Want(201)
			time.Sleep(30 * time.Millisecond)
			dueHeartbeat(f, m.ID)
			if o := observations(t, f, m.ID)[0]; !o.Maintenance || o.Status != "down" {
				t.Fatalf("maintenance observation: %+v", o)
			}
			alerts := delivery.Alerts{Store: f.env.App.Store, Client: f.env.App.Outbound, Log: slog.Default()}
			if err := alerts.Evaluate(t.Context()); err != nil {
				t.Fatal(err)
			}
			if countRows(f, "SELECT count(*) FROM incidents") != 0 || countRows(f, "SELECT count(*) FROM alert_firings") != 0 || alerted.Load() != 0 {
				t.Fatal("maintenance admitted an incident notification")
			}
			uri := f.c.Post(monitorPath(m.ID)+"/status-page", map[string]string{"public_name": "Checkout"}).Want(200).Str("url")
			u, err := url.Parse(uri)
			if err != nil {
				t.Fatal("invalid published status URL")
			}
			code, body := capabilityRequest(t, http.MethodGet, f.env.BaseURL+u.Path, u.Host)
			if code != 200 {
				t.Fatalf("status page returned %d", code)
			}
			var projection api.StatusProjection
			if err := json.Unmarshal([]byte(body), &projection); err != nil {
				t.Fatal(err)
			}
			if projection.Name != "Checkout" || projection.State != "maintenance" || len(projection.History) != 1 ||
				projection.History[0].Down != 0 || projection.History[0].Maintenance != 1 ||
				bytes.Contains([]byte(body), []byte(m.ID)) || strings.Contains(body, m.Name) || strings.Contains(body, "cookie") {
				t.Fatalf("unexpected public fields: %s", body)
			}
			if split {
				if code, _ := capabilityRequest(t, http.MethodGet, f.env.BaseURL+u.Path, ""); code != 404 {
					t.Fatalf("app origin served ingest-only status capability: %d", code)
				}
			}
			f.c.Post(monitorPath(m.ID)+"/status-page/unpublish", nil).Want(204)
			if code, _ := capabilityRequest(t, http.MethodGet, f.env.BaseURL+u.Path, u.Host); code != 404 {
				t.Fatal("unpublished page remained accessible")
			}
		})
	}
}

func TestIncidentTimelineDeduplicatesAlertsAndRetainsHistory(t *testing.T) {
	f := automationAPI(t)
	m := createHeartbeat(t, f)
	alert, data := automationSink(t, f, nil)
	f.c.Post("/alert-rules", api.AlertInput{Kind: "monitor_incident", MonitorID: &m.ID, Name: "Notify on incident",
		DestinationID: alert, Format: "generic", CooldownSeconds: 1, Enabled: true}).Want(201)
	dueHeartbeat(f, m.ID)
	for range 2 {
		if code, _ := capabilityRequest(t, http.MethodPost, m.HeartbeatURL, ""); code != 204 {
			t.Fatal("heartbeat recovery failed")
		}
		dueHeartbeat(f, m.ID)
	}
	incidents := f.c.Get("/incidents?monitor_id=" + m.ID).Want(200).Items()
	if len(incidents) != 1 || incidents[0]["failures"] != float64(3) {
		t.Fatalf("failures were not grouped: %+v", incidents)
	}
	id := incidents[0]["id"].(string)
	worker := automationWorker(t, f, delivery.Config{})
	msg := mustReceive(t, data)
	if !bytes.Contains(msg.Body, []byte(id)) {
		t.Fatal("alert did not retain the incident correlation")
	}
	if err := worker.App.Alerts.Evaluate(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.c.Patch("/incidents/"+id, map[string]bool{"resolved": true}).Want(200)
	f.c.Patch("/incidents/"+id, map[string]bool{"resolved": false}).Want(200)
	rows := f.c.Get("/incidents/" + id + "/timeline").Want(200).Items()
	if len(rows) != 5 || rows[0]["kind"] != "reopened" || rows[1]["kind"] != "resolved" || rows[4]["kind"] != "opened" {
		t.Fatalf("timeline history: %+v", rows)
	}
	if countRows(f, "SELECT count(*) FROM alert_firings WHERE incident_id=$1", id) != 1 {
		t.Fatal("repeated observations produced duplicate alerts")
	}
	other := f.c.Post("/workspaces", map[string]string{"name": "Other workspace"}).Want(201).Str("id")
	c := *f.c
	c.Workspace = other
	c.Get("/incidents/" + id + "/timeline").Want(404)
}

func TestHeartbeatEarlyEndOverlappingMaintenance(t *testing.T) {
	f := automationAPI(t)
	m := createHeartbeat(t, f)
	p := monitorPath(m.ID)
	now := time.Now()
	window := func(end time.Time) string {
		t.Helper()
		return f.c.Post(p+"/maintenance", api.MaintenanceInput{StartsAt: now, EndsAt: end}).Want(201).Str("id")
	}
	short, long := window(now.Add(time.Hour)), window(now.Add(2*time.Hour))
	sqlExec(f, "UPDATE monitors SET heartbeat_due=clock_timestamp() WHERE id=$1", m.ID)
	if err := f.env.App.Store.PollMonitoring(t.Context()); err != nil {
		t.Fatal(err)
	}
	if o := observations(t, f, m.ID); len(o) != 1 || !o[0].Maintenance {
		t.Fatalf("expected an overdue observation under maintenance, got %+v", o)
	}
	f.c.Post(p+"/maintenance/"+short+"/end", nil).Want(204)
	if err := f.env.App.Store.PollMonitoring(t.Context()); err != nil {
		t.Fatal(err)
	}
	if countRows(f, "SELECT count(*) FROM incidents") != 0 {
		t.Fatal("ending one of the overlapping windows opened an incident")
	}
	f.c.Post(p+"/maintenance/"+long+"/end", nil).Want(204)
	if err := f.env.App.Store.PollMonitoring(t.Context()); err != nil {
		t.Fatal(err)
	}
	if countRows(f, "SELECT count(*) FROM incidents WHERE monitor_id=$1", m.ID) != 1 {
		t.Fatal("ending the last active window failed to open the overdue incident")
	}
	if got := observations(t, f, m.ID); len(got) != 2 || got[0].Maintenance || !got[1].Maintenance {
		t.Fatalf("ending maintenance changed history or failed to resume evaluation: %+v", got)
	}
}

func TestSyntheticProjectionUsesPendingIndex(t *testing.T) {
	f := automationAPI(t)
	_, dest := verifiedPublishingDestination(t, f, "Synthetic history receiver", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	m := createSynthetic(t, f, "Indexed observations", []string{dest}, "once", time.Now(), 0)
	if err := f.env.App.Store.ConsumeWorkflowSchedules(t.Context()); err != nil {
		t.Fatal(err)
	}
	if countRows(f, "SELECT count(*) FROM workflow_runs WHERE monitor_projection_id=$1", m.ID) != 1 {
		t.Fatal("schedule did not persist its pending observation")
	}
	sqlExec(f, "UPDATE workflow_runs SET status='failed',completed_at=now() WHERE monitor_projection_id=$1", m.ID)
	if err := f.env.App.Store.PollMonitoring(t.Context()); err != nil {
		t.Fatal(err)
	}
	if countRows(f, "SELECT count(*) FROM workflow_runs WHERE monitor_projection_id IS NOT NULL") != 0 ||
		len(observations(t, f, m.ID)) != 1 {
		t.Fatal("projection did not consume its pending row")
	}
	sqlExec(f, `INSERT INTO workflow_runs(workspace_id,id,workflow_id,revision,root_id,depth,source,schedule_id,scheduled_for,
		actor_kind,actor_id,actor_user_id,remaining,remaining_children,generation,status,next_tick,created_at,expires_at,completed_at)
		SELECT r.workspace_id,h.id,r.workflow_id,r.revision,h.id,0,'schedule',r.schedule_id,now()-h.n*interval '2 seconds',
			r.actor_kind,r.actor_id,r.actor_user_id,0,0,r.generation,'succeeded',now(),now(),now(),now()
		FROM workflow_runs r CROSS JOIN (SELECT gen_random_uuid() id,n FROM generate_series(1,10000) n) h WHERE r.schedule_id=$1`, m.ScheduleID)
	sqlExec(f, "ANALYZE workflow_runs")
	var plan []byte
	if err := f.env.App.Pool.QueryRow(t.Context(), `EXPLAIN (ANALYZE, FORMAT JSON)
		SELECT workspace_id,monitor_projection_id,id,scheduled_for,status FROM workflow_runs
		WHERE monitor_projection_id IS NOT NULL AND status NOT IN ('running','waiting')
		ORDER BY scheduled_for,id LIMIT 1 FOR NO KEY UPDATE SKIP LOCKED`).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(plan, []byte("workflow_monitor_projection_ready")) || bytes.Contains(plan, []byte("Seq Scan")) {
		t.Fatalf("idle observation poll scanned workflow history: %s", plan)
	}
}

func TestSyntheticRetirementReleasesMonitorAndScheduleCapacity(t *testing.T) {
	f := automationAPI(t)
	_, dest := verifiedPublishingDestination(t, f, "Retirement receiver", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	m := createSynthetic(t, f, "Original synthetic", []string{dest}, "once", time.Now().Add(time.Hour), 0)
	h := createHeartbeat(t, f)
	dueHeartbeat(f, h.ID)
	incident := f.c.Get("/incidents?monitor_id=" + h.ID).Want(200).Items()[0]["id"].(string)
	statusURL := f.c.Post(monitorPath(m.ID)+"/status-page", map[string]string{"public_name": "Original service"}).Want(200).Str("url")
	sqlExec(f, `INSERT INTO workflow_schedules(workspace_id,id,workflow_id,revision,name,first_at,every_seconds,next_at,misfire,enabled,actor_kind,actor_id,actor_user_id)
		SELECT workspace_id,gen_random_uuid(),workflow_id,revision,'Existing schedule',first_at,every_seconds,next_at,misfire,false,actor_kind,actor_id,actor_user_id
		FROM workflow_schedules CROSS JOIN generate_series(1,63) WHERE id=$1`, m.ScheduleID)
	sqlExec(f, `INSERT INTO monitors(workspace_id,id,name,kind,heartbeat_seconds,heartbeat_digest,incident_window_seconds,enabled)
		SELECT $1,gen_random_uuid(),'Existing paused heartbeat','heartbeat',60,encode(sha256(gen_random_uuid()::text::bytea),'hex'),180,false
		FROM generate_series(1,62)`, f.c.Workspace)
	list := f.c.Get("/workflows").Want(200).Items()
	replacement := api.MonitorInput{Name: "Replacement", Kind: "synthetic", IncidentWindowSeconds: 180,
		Schedule: &api.WorkflowScheduleInput{Name: "Replacement", WorkflowID: list[0]["id"].(string), Revision: 1,
			FirstAt: time.Now().Add(time.Hour), Every: 60, Misfire: "once"}}
	f.c.Post("/monitors", replacement).Want(429)

	f.c.Delete(monitorPath(h.ID)).Want(204)
	if code, _ := capabilityRequest(t, http.MethodPost, h.HeartbeatURL, ""); code != 404 {
		t.Fatalf("retired heartbeat returned %d", code)
	}
	f.c.Get("/incidents/" + incident + "/timeline").Want(200)
	f.c.Post("/monitors", replacement).Want(429) // The shared schedule budget is still full.

	f.c.Delete(monitorPath(m.ID)).Want(204)
	if code, _ := capabilityRequest(t, http.MethodGet, statusURL, ""); code != 404 {
		t.Fatalf("retired status page returned %d", code)
	}
	f.c.Patch(monitorPath(m.ID), map[string]bool{"enabled": true}).Want(404)
	f.c.Post(monitorPath(m.ID)+"/status-page", map[string]string{"public_name": "Republish"}).Want(404)
	if countRows(f, "SELECT count(*) FROM workflow_schedules WHERE id=$1", m.ScheduleID) != 0 {
		t.Fatal("retired schedule still consumes a slot")
	}
	f.c.Post("/monitors", replacement).Want(201)
}

func TestIncidentTimelineAlertWaitsForCapacity(t *testing.T) {
	f := automationAPI(t)
	m := createHeartbeat(t, f)
	ep, source := f.endpoint(nil)
	occupied, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	free := func() { releaseOnce.Do(func() { close(release) }) }
	var notifications atomic.Int32
	_, dst := verifiedPublishingDestination(t, f, "Capacity receiver", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-WrongEndpoint-Alert-Id") != "" {
			notifications.Add(1)
		} else {
			close(occupied)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		w.WriteHeader(204)
	})
	sqlExec(f, "UPDATE workspaces SET outbound_slots=1 WHERE id=$1", f.c.Workspace)
	f.route(ep, []string{dst}, nil)
	f.c.Post("/alert-rules", api.AlertInput{Kind: "monitor_incident", MonitorID: &m.ID, Name: "Capacity retry",
		DestinationID: dst, Format: "generic", CooldownSeconds: 1, Enabled: true}).Want(201)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	engine := delivery.NewEngine(delivery.Config{WorkerID: "incident-capacity", Concurrency: 1, PollInterval: 50 * time.Millisecond},
		f.env.App.Store, f.env.App.Outbound, slog.Default())
	go func() { done <- engine.Run(ctx) }()
	t.Cleanup(func() {
		free()
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	send(t, source, "{}", nil)
	select {
	case <-occupied:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture did not occupy the only slot")
	}
	dueHeartbeat(f, m.ID)
	alerts := delivery.Alerts{Store: f.env.App.Store, Client: f.env.App.Outbound, Log: slog.Default()}
	if err := alerts.Evaluate(t.Context()); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT id FROM alert_firings WHERE kind='monitor_incident'
		AND outcome='reserved' AND next_attempt_at>fired_at`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if countRows(f, "SELECT count(*) FROM deliveries WHERE id=$1", id) != 0 {
		t.Fatal("capacity failure reserved a physical send")
	}
	free()
	testutil.Eventually(t, 6*time.Second, "same firing delivered after capacity returned", func() bool {
		if err := alerts.Evaluate(t.Context()); err != nil {
			t.Fatal(err)
		}
		return countRows(f, "SELECT count(*) FROM alert_firings WHERE id=$1 AND outcome='sent'", id) == 1
	})
	if notifications.Load() != 1 || countRows(f, "SELECT count(*) FROM alert_firings WHERE kind='monitor_incident'") != 1 {
		t.Fatal("capacity recovery duplicated the notification")
	}
}
