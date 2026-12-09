package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/lifecycle"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func automationAPI(t *testing.T) *fixture {
	return newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
}

func automationWorker(t *testing.T, f *fixture, config delivery.Config) *testutil.Env {
	return testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }, Engine: config})
}

func automationSink(t *testing.T, f *fixture, handler func(http.ResponseWriter, []byte, http.Header)) (string, <-chan received) {
	t.Helper()
	got := make(chan received, 64)
	_, dest := verifiedPublishingDestination(t, f, "Automation receiver", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- received{Method: r.Method, Body: body, DeliveryID: r.Header.Get("X-WrongEndpoint-Delivery-Id"), Attempt: r.Header.Get("X-WrongEndpoint-Attempt")}
		if handler != nil {
			handler(w, body, r.Header)
			return
		}
		w.WriteHeader(204)
	})
	return dest, got
}

func mustReceive(t *testing.T, sink <-chan received) received {
	t.Helper()
	select {
	case item := <-sink:
		return item
	case <-time.After(9 * time.Second):
		t.Fatal("receiver did not receive a request")
		return received{}
	}
}

func TestGatewayAdmission(t *testing.T) {
	f := automationAPI(t)
	other := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "api" }})
	dest := f.destination("receiver", newSink(t).URL, nil)
	ep, u := f.endpoint(nil)
	r := f.route(ep, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "single", DedupKey: "body.id", DedupSeconds: 2}})
	second := other.BaseURL + strings.TrimPrefix(u, f.env.BaseURL)
	send(t, u, `{"id":"repeat"}`, nil)
	send(t, second, `{"id":"repeat"}`, nil)
	if countRows(f, "SELECT count(*) FROM deliveries WHERE route_id=$1", r) != 1 || countRows(f, "SELECT count(*) FROM gateway_dispositions WHERE disposition='duplicate'") != 1 {
		t.Fatal("replicas admitted a duplicate")
	}
	sqlExec(f, "UPDATE gateway_dedup SET expires_at=now()-interval '1 second'")
	send(t, second, `{"id":"repeat"}`, nil)
	if countRows(f, "SELECT count(*) FROM deliveries WHERE route_id=$1", r) != 2 {
		t.Fatal("expiry failed to release the key")
	}
	f.c.Patch("/routes/"+r, map[string]any{"gateway": api.GatewayPolicy{Mode: "single"}}).Want(200)
	send(t, u, `{"id":"repeat"}`, nil)
	send(t, second, `{"id":"repeat"}`, nil)
	if countRows(f, "SELECT count(*) FROM deliveries WHERE route_id=$1", r) != 4 {
		t.Fatal("disabled policy changed default admission")
	}
}

func TestGatewayOrderingAndFairness(t *testing.T) {
	f := automationAPI(t)
	sink := newSink(t)
	sink.setHandler(func(_ int, r received) (int, string, time.Duration) {
		if bytes.Contains(r.Body, []byte("first")) && r.Attempt == "1" {
			return 503, "retry", 0
		}
		return 204, "", 0
	})
	policy := fastRetry(3)
	policy["initial_backoff_ms"], policy["max_backoff_ms"] = 1500, 1500
	dest := f.destination("Ordered", sink.URL, map[string]any{"max_concurrency": 4, "retry_policy": policy})
	ep, u := f.endpoint(nil)
	f.route(ep, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "single", Key: "body.key", Ordered: true}})
	send(t, u, `{"id":"first","key":"a"}`, nil)
	send(t, u, `{"id":"second","key":"a"}`, nil)
	send(t, u, `{"id":"other","key":"b"}`, nil)
	automationWorker(t, f, delivery.Config{})
	automationWorker(t, f, delivery.Config{})
	testutil.Eventually(t, 9*time.Second, "ordered attempts", func() bool { return sink.Count() == 4 })
	got := sink.Requests()
	var gotA []string
	other := false
	for i, r := range got {
		if bytes.Contains(r.Body, []byte("other")) {
			other = i < 2
			continue
		}
		gotA = append(gotA, string(r.Body))
	}
	if len(gotA) != 3 || gotA[0] != gotA[1] || !strings.Contains(gotA[2], "second") || !other {
		t.Fatalf("same-key retry and independent progress: %+v", got)
	}
}

func TestGatewayBatchAndAggregateRecovery(t *testing.T) {
	for _, mode := range []string{"batch", "count"} {
		t.Run(mode, func(t *testing.T) {
			f := automationAPI(t)
			var writes int
			var mu sync.Mutex
			dest, sink := automationSink(t, f, func(w http.ResponseWriter, _ []byte, h http.Header) {
				mu.Lock()
				writes++
				mu.Unlock()
				if h.Get("X-WrongEndpoint-Attempt") == "1" {
					w.WriteHeader(503)
					return
				}
				w.WriteHeader(204)
			})
			ep, u := f.endpoint(nil)
			p := api.GatewayPolicy{Mode: mode, Key: "body.key", DedupKey: "body.id", WindowSeconds: 300, DedupSeconds: 60, Ordered: true, ReceiverDedup: true}
			if mode == "batch" {
				p.BatchSize = 2
			}
			r := f.route(ep, []string{dest}, map[string]any{"gateway": p})
			send(t, u, `{"id":"1","key":"a"}`, nil)
			send(t, u, `{"id":"1","key":"a"}`, nil)
			send(t, u, `{"id":"2","key":"a"}`, nil)
			send(t, u, `{"id":"3","key":"b"}`, nil)
			if mode == "batch" && countRows(f, "SELECT count(*) FROM gateway_groups WHERE mode='batch' AND closed_at IS NULL AND member_count=1") != 1 {
				t.Fatal("time-flush batch closed before its window ended")
			}
			if countRows(f, "SELECT count(*) FROM gateway_dispositions WHERE route_id=$1 AND disposition='duplicate'", r) != 1 {
				t.Fatal("duplicate was not traced")
			}
			sqlExec(f, "UPDATE gateway_groups SET window_end=clock_timestamp()-interval '1 millisecond' WHERE closed_at IS NULL")
			// Commit closure and immutable bytes before any process may transmit.
			if err := f.env.App.Store.FlushGateway(t.Context()); err != nil {
				t.Fatal(err)
			}
			if mode == "count" {
				send(t, u, `{"id":"late","key":"a"}`, nil)
				if countRows(f, "SELECT count(*) FROM gateway_dispositions WHERE disposition='late_after_close'") != 1 {
					t.Fatal("late event was not traced")
				}
			}
			w := automationWorker(t, f, delivery.Config{})
			first := mustReceive(t, sink)
			w.Stop()
			automationWorker(t, f, delivery.Config{})
			expected := 4
			got := map[string][]received{first.DeliveryID: {first}}
			for i := 1; i < expected; i++ {
				next := mustReceive(t, sink)
				got[next.DeliveryID] = append(got[next.DeliveryID], next)
			}
			for id, attempts := range got {
				if len(attempts) != 2 || !bytes.Equal(attempts[0].Body, attempts[1].Body) {
					t.Fatal("retry changed immutable wire body or effect identity")
				}
				var body struct {
					Count    int
					EventIDs []string `json:"event_ids"`
				}
				if err := json.Unmarshal(attempts[0].Body, &body); err != nil {
					t.Fatal(err)
				}
				unique := countRows(f, "SELECT count(DISTINCT event_id) FROM gateway_dispositions WHERE delivery_id=$1 AND disposition='admitted'", id)
				if body.Count != unique || mode == "count" && body.EventIDs != nil || mode == "batch" && len(body.EventIDs) != unique {
					t.Fatalf("unexpected %s body %q for %d unique admissions", mode, attempts[0].Body, unique)
				}
			}
			if countRows(f, "SELECT count(*) FROM deliveries WHERE event_id IS NOT NULL") != 0 {
				t.Fatal("grouped route sent individual members")
			}
		})
	}
}

func TestGatewayLegacyVolatile(t *testing.T) {
	t.Run("pinned", TestLegacyCELUpgradePinsFirstRenderedRequest)
	t.Run("held", TestLegacyCELUpgradeHoldsUnprovablePriorBytes)
}

func createWorkflow(f *fixture, steps ...api.WorkflowStep) api.Workflow {
	f.t.Helper()
	var w api.Workflow
	f.c.Post("/workflows", api.WorkflowDefinition{Name: "Automation test", Steps: steps}).Want(201).JSON(&w)
	return w
}

func runWorkflow(f *fixture, c *testutil.Client, w api.Workflow, key string, input map[string]any) api.WorkflowRun {
	f.t.Helper()
	owner := *c
	owner.Headers = map[string]string{"Idempotency-Key": key}
	var r api.WorkflowRun
	owner.Post("/workflows/"+w.ID+"/runs", api.WorkflowStart{Input: input}).Want(201).JSON(&r)
	return r
}

func workflowState(f *fixture, id, status string) {
	f.t.Helper()
	testutil.Eventually(f.t, 12*time.Second, "workflow "+status, func() bool {
		return countRows(f, "SELECT count(*) FROM workflow_runs WHERE id=$1 AND status=$2", id, status) == 1
	})
}

func TestWorkflowRunJoinLoopAndSubflow(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	child := createWorkflow(f, api.WorkflowStep{ID: "childSend", Kind: "http", DestinationID: dest})
	w := createWorkflow(f,
		api.WorkflowStep{ID: "choose", Kind: "branch", When: "body.enabled == true"},
		api.WorkflowStep{ID: "left", Kind: "delay", Seconds: 1, Repeat: 2, After: []string{"choose"}, When: "params.choose == 'succeeded'"},
		api.WorkflowStep{ID: "right", Kind: "branch", After: []string{"choose"}, When: "params.choose == 'skipped'"},
		api.WorkflowStep{ID: "join", Kind: "join", After: []string{"left", "right"}},
		api.WorkflowStep{ID: "call", Kind: "subflow", After: []string{"join"}, WorkflowID: child.ID, Revision: child.Revision})
	original := runWorkflow(f, f.c, w, "durable-start", map[string]any{"enabled": true})
	if prior := runWorkflow(f, f.c, w, "durable-start", map[string]any{"enabled": true}); prior.ID != original.ID {
		t.Fatal("same key created a second operation")
	}
	f.c.Post("/workflows/"+w.ID+"/versions?from_revision=1", api.WorkflowDefinition{Name: "New definition", Steps: []api.WorkflowStep{{ID: "other", Kind: "branch", When: "true"}}}).Want(201)
	f.c.Post("/workflows/"+child.ID+"/versions?from_revision=1", api.WorkflowDefinition{Name: "New child", Steps: []api.WorkflowStep{{ID: "other", Kind: "branch", When: "true"}}}).Want(201)
	worker := automationWorker(t, f, delivery.Config{})
	testutil.Eventually(t, 5*time.Second, "first iteration durably waiting", func() bool {
		return countRows(f, `SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND step_id='left' AND status='waiting'`, original.ID) == 1
	})
	worker.Stop()
	automationWorker(t, f, delivery.Config{})
	mustReceive(t, sink)
	workflowState(f, original.ID, "succeeded")
	if countRows(f, `SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND step_id='left' AND status='succeeded'`, original.ID) != 2 ||
		countRows(f, `SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND step_id='join'`, original.ID) != 1 ||
		countRows(f, `SELECT count(*) FROM workflow_runs WHERE root_id=$1 AND parent_id=$1 AND revision=1 AND status='succeeded'`, original.ID) != 1 {
		t.Fatal("durable iteration, join or child revision was lost")
	}
}

func TestWorkflowScheduleOccurrence(t *testing.T) {
	f := automationAPI(t)
	w := createWorkflow(f, api.WorkflowStep{ID: "step", Kind: "delay", Seconds: 1})
	now := time.Now()
	for _, misfire := range []string{"skip", "once"} {
		f.c.Post("/schedules", api.WorkflowScheduleInput{Name: misfire, WorkflowID: w.ID, Revision: w.Revision, FirstAt: now.Add(-5 * time.Minute), Every: 120, Misfire: misfire}).Want(201)
	}
	a := automationWorker(t, f, delivery.Config{})
	automationWorker(t, f, delivery.Config{})
	testutil.Eventually(t, 8*time.Second, "coalesced scheduled run", func() bool {
		return countRows(f, "SELECT count(*) FROM workflow_runs WHERE source='schedule' AND status='succeeded'") == 1
	})
	a.Stop()
	if countRows(f, "SELECT count(*) FROM workflow_runs WHERE source='schedule'") != 1 {
		t.Fatal("duplicate misfire occurrence")
	}
}

func TestWaitingWorkflowHousekeeping(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	w := createWorkflow(f, api.WorkflowStep{ID: "review", Kind: "approval"}, api.WorkflowStep{ID: "send", Kind: "http", DestinationID: dest, After: []string{"review"}})
	reviewer := invite(t, f.env, f.c, "workflow-reviewer@example.org", "admin")
	start := runWorkflow(f, f.c, w, "waiting-start", nil)
	automationWorker(t, f, delivery.Config{})
	workflowState(f, start.ID, "waiting")
	sqlExec(f, "UPDATE workflow_runs SET created_at=now()-interval '25 hours' WHERE id=$1", start.ID)
	j := lifecycle.Janitor{Store: f.env.App.Store, Log: f.env.App.Log, AuditRetention: 365 * 24 * time.Hour, TestRunRetention: 90 * 24 * time.Hour}
	if err := j.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if retry := runWorkflow(f, f.c, w, "waiting-start", nil); retry.ID != start.ID {
		t.Fatal("housekeeping released waiting operation")
	}
	path := "/workflow-runs/" + start.ID + "/steps/review/approval"
	f.c.Post(path, map[string]any{}).Want(403)
	reviewer.Post(path, map[string]any{}).Want(204)
	mustReceive(t, sink)
	workflowState(f, start.ID, "succeeded")
}

func saveWorkflowTrigger(f *fixture, w api.Workflow, ep string, unsigned, internal bool) {
	f.t.Helper()
	f.c.Do("PUT", "/workflows/"+w.ID+"/trigger", api.WorkflowTriggerInput{EndpointID: ep, Enabled: true, AllowUnsigned: unsigned, AllowInternal: internal}).Want(200)
}

func TestWorkflowTriggerRecoveryPinsCaptureRevision(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	ep, u := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"}, "secret": "external-workflow-fixture", "reject_invalid": true})
	w := createWorkflow(f, api.WorkflowStep{ID: "original", Kind: "http", DestinationID: dest})
	saveWorkflowTrigger(f, w, ep, false, false)
	rejected, status := sendSignedCapture(t, u, "untrusted-fixture")
	if status != 401 || countRows(f, "SELECT count(*) FROM events WHERE id=$1 AND NOT accepted", rejected) != 1 {
		t.Fatal("rejection was lost")
	}
	event, status := sendSignedCapture(t, u, "external-workflow-fixture")
	if status != 200 || countRows(f, "SELECT count(*) FROM workflow_capture_starts WHERE event_id=$1 AND revision=1 AND eligibility='signed' AND consumed_at IS NULL", event) != 1 {
		t.Fatal("signed producer authority was not committed")
	}
	f.c.Post("/workflows/"+w.ID+"/versions?from_revision=1", api.WorkflowDefinition{Name: "Changed workflow", Steps: []api.WorkflowStep{{ID: "changed", Kind: "branch", When: "true"}}}).Want(201)
	worker := automationWorker(t, f, delivery.Config{})
	automationWorker(t, f, delivery.Config{})
	for range 3 {
		worker.App.Notifier.EventCommitted(f.c.Workspace, event)
	}
	got := mustReceive(t, sink)
	if !bytes.Contains(got.Body, []byte("original")) {
		t.Fatal("effect lost its pinned version")
	}
	testutil.Eventually(t, 5*time.Second, "one completed capture workflow", func() bool {
		return countRows(f, "SELECT count(*) FROM workflow_runs WHERE source_event_id=$1 AND status='succeeded' AND revision=1", event) == 1
	})
	if countRows(f, "SELECT count(*) FROM workflow_runs") != 1 || countRows(f, "SELECT count(*) FROM deliveries WHERE trigger='workflow'") != 1 {
		t.Fatal("capture wakes duplicated workflow effects")
	}
}

func TestStoredKeyTriggerAuthority(t *testing.T) {
	f := automationAPI(t)
	other := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "api" }})
	dest, sink := automationSink(t, f, nil)
	ep, u := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"}, "secret": "workflow-producer-key", "reject_invalid": true})
	path := "/endpoints/" + ep
	f.c.Post(path+"/secrets", map[string]string{"secret": "workflow-test-key", "use_class": "test_signing"}).Want(201)
	w := createWorkflow(f, api.WorkflowStep{ID: "receive", Kind: "http", DestinationID: dest})
	saveWorkflowTrigger(f, w, ep, false, true)
	tc := f.c.Post("/test-cases", map[string]any{
		"name": "Workflow stored key", "target": map[string]string{"type": "endpoint", "id": ep},
		"request":    map[string]string{"method": "POST", "body": "diagnostic fixture"},
		"signing":    map[string]any{"provider": "none", "use_endpoint_policy": true},
		"assertions": []map[string]string{{"type": "status", "value": "200"}},
	}).Want(201).Str("id")
	token := f.c.Post("/tokens", map[string]any{"name": "diagnostic", "scopes": []string{"tests:write", "events:write", "endpoint-secrets:sign"}}).Want(201).Str("secret")
	client := other.NewClient().WithToken(token)
	diagnostic := map[string]any{"body": "diagnostic fixture", "signing": map[string]any{"provider": "github", "use_endpoint_policy": true}}
	if client.Post(path+"/send", diagnostic).Want(200).Str("verification_status") != "valid" {
		t.Fatal("stored signing failed")
	}
	var report api.TestRun
	client.Post("/test-cases/"+tc+"/run", map[string]any{}).Want(200).JSON(&report)
	if report.Response == nil || report.Response.EventID == "" || countRows(f, "SELECT count(*) FROM events WHERE id=$1 AND verification_status='valid'", report.Response.EventID) != 1 {
		t.Fatal("saved test did not create an inspectable signed capture")
	}
	client.Post("/test-cases/"+tc+"/run", map[string]any{"trigger_workflow": true}).Want(403)
	second := other.BaseURL + strings.TrimPrefix(u, f.env.BaseURL)
	probe, status := sendSignedCapture(t, second, "workflow-test-key")
	if status != 200 || countRows(f, "SELECT count(*) FROM events WHERE id=$1 AND capture_eligibility='diagnostic'", probe) != 1 {
		t.Fatal("test-signed re-entry gained producer authority")
	}
	sqlExec(f, "UPDATE endpoint_secrets SET expires_at=now()-interval '1 second' WHERE endpoint_id=$1 AND use_class='verification_only'", ep)
	if _, status := sendSignedCapture(t, second, "workflow-producer-key"); status != 401 {
		t.Fatal("second API accepted expired generation")
	}
	eligible := f.c.Post("/tokens", map[string]any{"name": "permitted internal", "scopes": []string{"tests:write", "endpoint-secrets:sign", "workflows:trigger-internal"}}).Want(201).Str("secret")
	internal := other.NewClient().WithToken(eligible)
	internal.Headers = map[string]string{"Idempotency-Key": "authorized-saved-workflow"}
	internal.Post("/test-cases/"+tc+"/run", map[string]any{"trigger_workflow": true}).Want(200)
	if countRows(f, "SELECT count(*) FROM workflow_capture_starts") != 1 || countRows(f, "SELECT count(*) FROM workflow_capture_starts WHERE eligibility='internal'") != 1 {
		t.Fatal("internal grant or diagnostic isolation was not committed")
	}
	automationWorker(t, f, delivery.Config{})
	mustReceive(t, sink)
	testutil.Eventually(t, 5*time.Second, "one internal effect", func() bool { return countRows(f, "SELECT count(*) FROM workflow_runs WHERE status='succeeded'") == 1 })
	if countRows(f, "SELECT count(*) FROM deliveries WHERE trigger='workflow'") != 1 {
		t.Fatal("unauthorized workflow dispatch")
	}
}

func TestWorkflowApprovalRevocationAndCancelAtDispatch(t *testing.T) {
	for _, revoke := range []bool{true, false} {
		t.Run(map[bool]string{true: "revocation", false: "cancel"}[revoke], func(t *testing.T) {
			f := automationAPI(t)
			dest, sink := automationSink(t, f, nil)
			w := createWorkflow(f, api.WorkflowStep{ID: "review", Kind: "approval"}, api.WorkflowStep{ID: "send", Kind: "http", DestinationID: dest, After: []string{"review"}},
				api.WorkflowStep{ID: "future", Kind: "http", DestinationID: dest, After: []string{"send"}})
			reviewer := invite(t, f.env, f.c, "revocable-reviewer@example.org", "admin")
			run := runWorkflow(f, f.c, w, "attempt-window", nil)
			reserved, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			automationWorker(t, f, delivery.Config{AfterAutomationReservation: func(ctx context.Context, _ *store.ClaimedDelivery) {
				select {
				case reserved <- struct{}{}:
				case <-ctx.Done():
					return
				}
				select {
				case <-release:
				case <-ctx.Done():
				}
			}})
			workflowState(f, run.ID, "waiting")
			approval := "/workflow-runs/" + run.ID + "/steps/review/approval"
			reviewer.Post(approval, map[string]any{}).Want(204)
			select {
			case <-reserved:
			case <-time.After(6 * time.Second):
				t.Fatal("reservation not reached")
			}
			if revoke {
				reviewer.Post(approval, map[string]bool{"revoke": true}).Want(204)
			} else {
				f.c.Post("/workflow-runs/"+run.ID+"/cancel", nil).Want(204)
			}
			once.Do(func() { close(release) })
			workflowState(f, run.ID, "cancelled")
			select {
			case r := <-sink:
				t.Fatalf("cancelled authority transmitted %v", r)
			default:
			}
			if countRows(f, "SELECT count(*) FROM deliveries WHERE trigger='workflow'") != 1 {
				t.Fatal("future branch reached delivery queue")
			}
		})
	}
}

func TestWaitingWorkflowHousekeepingCapture(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	ep, _ := f.endpoint(nil)
	w := createWorkflow(f, api.WorkflowStep{ID: "approve", Kind: "approval"}, api.WorkflowStep{ID: "release", Kind: "http", DestinationID: dest, After: []string{"approve"}})
	saveWorkflowTrigger(f, w, ep, false, true)
	reviewer := invite(t, f.env, f.c, "capture-approval@example.org", "admin")
	client := *f.c
	client.Headers = map[string]string{"Idempotency-Key": "expired-but-bound-capture"}
	path := "/endpoints/" + ep + "/send"
	body := map[string]any{"body": "private-capture-canary", "trigger_workflow": true}
	ev := client.Post(path, body).Want(200).Str("event_id")
	automationWorker(t, f, delivery.Config{})
	var run string
	testutil.Eventually(t, 6*time.Second, "capture approval waiting", func() bool {
		return f.env.App.Pool.QueryRow(t.Context(), "SELECT id FROM workflow_runs WHERE source_event_id=$1 AND status='waiting'", ev).Scan(&run) == nil
	})
	sqlExec(f, "UPDATE workflow_runs SET created_at=clock_timestamp()-interval '25 hours' WHERE id=$1", run)
	sqlExec(f, "UPDATE idempotency_keys SET finished_at=clock_timestamp()-interval '25 hours',created_at=clock_timestamp()-interval '25 hours' WHERE capture_event_id=$1", ev)
	client.Post(path, body).Want(409)
	if countRows(f, "SELECT count(*) FROM idempotency_keys WHERE capture_event_id=$1", ev) != 1 {
		t.Fatal("old capture recovery lost its binding")
	}
	j := lifecycle.Janitor{Store: f.env.App.Store, Log: f.env.App.Log, AuditRetention: 365 * 24 * time.Hour, TestRunRetention: 90 * 24 * time.Hour}
	if err := j.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	client.Post(path, body).Want(409)
	if countRows(f, "SELECT count(*) FROM idempotency_keys WHERE capture_event_id=$1 AND response IS NULL", ev) != 1 {
		t.Fatal("cleanup lost the binding or retained expired response bytes")
	}
	var race sync.WaitGroup
	race.Add(2)
	go func() { defer race.Done(); f.c.Delete("/events/" + ev).Want(204) }()
	go func() {
		defer race.Done()
		reviewer.Post("/workflow-runs/"+run+"/steps/approve/approval", map[string]any{}).Want(204)
	}()
	race.Wait()
	row := f.c.Get("/workflow-runs/" + run).Want(200)
	if bytes.Contains(row.Raw, []byte("private-capture-canary")) ||
		countRows(f, "SELECT count(*) FROM workflow_runs WHERE id=$1 AND input IS NULL", run) != 1 {
		t.Fatal("workflow retained raw capture bytes")
	}
	mustReceive(t, sink)
	workflowState(f, run, "succeeded")
	if countRows(f, "SELECT count(*) FROM workflow_runs WHERE source_event_id=$1", ev) != 1 ||
		countRows(f, "SELECT count(*) FROM deliveries WHERE trigger='workflow'") != 1 {
		t.Fatal("expiry caused duplicate starts or effects")
	}
}

func TestGatewayAdmissionBackpressure(t *testing.T) {
	f := automationAPI(t)
	dest, _ := automationSink(t, f, nil)
	ep, u := f.endpoint(nil)
	f.route(ep, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "count", Key: "'group'", WindowSeconds: 300}})
	send(t, u, `{"id":1}`, nil)
	sqlExec(f, "UPDATE gateway_groups SET member_limit=1")
	resp, err := http.Post(u, "application/json", strings.NewReader(`{"id":2}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	wire, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "5" || !bytes.Contains(wire, []byte("gateway_capacity")) {
		t.Fatalf("missing durable backpressure: %d %s", resp.StatusCode, wire)
	}
	if countRows(f, "SELECT count(*) FROM gateway_dispositions") != 1 || countRows(f, "SELECT count(*) FROM events") != 1 {
		t.Fatal("refused admission leaked capture or membership")
	}
}

func TestGatewayFairnessPriorityAdvancesRecentWork(t *testing.T) {
	f := automationAPI(t)
	sink := newSink(t)
	dest := f.destination("Priority", sink.URL, map[string]any{"max_concurrency": 1})
	oldest, uOld := f.endpoint(map[string]any{"name": "Old work"})
	low, uLow := f.endpoint(map[string]any{"name": "Current low priority"})
	high, uHigh := f.endpoint(map[string]any{"name": "Current high priority"})
	f.route(oldest, []string{dest}, nil)
	f.route(low, []string{dest}, nil)
	f.route(high, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "single", Priority: 9}})
	_, old := send(t, uOld, `{"old":true}`, nil)
	send(t, uLow, `{"low":true}`, nil)
	send(t, uHigh, `{"high":true}`, nil)
	sqlExec(f, "UPDATE deliveries SET next_attempt_at=now()-interval '46 seconds' WHERE event_id=$1", old)
	automationWorker(t, f, delivery.Config{})
	automationWorker(t, f, delivery.Config{})
	testutil.Eventually(t, 6*time.Second, "priority deliveries", func() bool { return sink.Count() == 3 })
	got := sink.Requests()
	for index, want := range []string{"old", "high", "low"} {
		if !bytes.Contains(got[index].Body, []byte(want)) {
			t.Fatalf("priority order %v", got)
		}
	}
}

func TestWorkflowConcurrentStartAndLostResponse(t *testing.T) {
	f := automationAPI(t)
	other := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "api" }})
	w := createWorkflow(f, api.WorkflowStep{ID: "ready", Kind: "branch", When: "true"})
	token := f.c.Post("/tokens", map[string]any{"name": "workflow actor", "scopes": []string{"workflows:run", "destinations:write"}}).Want(201).Str("secret")
	actors := []*testutil.Client{f.c.WithToken(token), other.NewClient().WithToken(token)}
	sqlExec(f, `CREATE FUNCTION slow_workflow_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NEW.action='workflow.start' THEN PERFORM pg_sleep(0.1); END IF; RETURN NEW;
		END $$; CREATE TRIGGER slow_workflow_audit BEFORE INSERT ON audit_log FOR EACH ROW EXECUTE FUNCTION slow_workflow_audit()`)
	key := "race-and-lost-response"
	path := "/workflows/" + w.ID + "/runs"
	req, err := http.NewRequest(http.MethodPost, f.env.BaseURL+"/api/v1"+path, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	httpClient := &http.Client{Transport: &dropPublicationReply{}, Timeout: 10 * time.Second}
	dropped := make(chan error, 1)
	go func() {
		_, err := httpClient.Do(req)
		dropped <- err
	}()
	var wg sync.WaitGroup
	results := make(chan string, 10)
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := runWorkflow(f, actors[i%2], w, key, nil)
			results <- r.ID
		}()
	}
	wg.Wait()
	close(results)
	if err := <-dropped; !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected committed response loss: %v", err)
	}
	var id string
	for result := range results {
		if id != "" && id != result {
			t.Fatal("concurrent retries changed the operation")
		}
		id = result
	}
	if id == "" || countRows(f, "SELECT count(*) FROM workflow_runs WHERE workflow_id=$1", w.ID) != 1 ||
		countRows(f, "SELECT count(*) FROM audit_log WHERE action='workflow.start'") != 1 {
		t.Fatal("post-commit recovery lost the transactional start")
	}
}

func TestGatewayRecoveryHoldsAmbiguousTransmission(t *testing.T) {
	f := automationAPI(t)
	dest, _ := automationSink(t, f, nil)
	ep, u := f.endpoint(nil)
	f.route(ep, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "count", Key: "'key'", Ordered: true, WindowSeconds: 300, ReceiverDedup: true}})
	send(t, u, "{}", nil)
	sqlExec(f, "UPDATE gateway_groups SET window_end=now()-interval '1 second'")
	if err := f.env.App.Store.FlushGateway(t.Context()); err != nil {
		t.Fatal(err)
	}
	claims, err := f.env.App.Store.ClaimForDestination(t.Context(), dest, "lost-worker", 1, 2*time.Second)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim automation: %v", err)
	}
	c := &claims[0]
	ok, err := f.env.App.Store.ReserveRenderedDeliveryTransmission(t.Context(), c, "lost-worker", true, c.Dest.URL, http.MethodPost)
	if err != nil || !ok {
		t.Fatalf("reserve automation: %v", err)
	}
	id := c.ID
	sqlExec(f, "UPDATE deliveries SET lease_expires_at=now()-interval '1 second' WHERE id=$1", id)
	automationWorker(t, f, delivery.Config{})
	testutil.Eventually(t, 6*time.Second, "gateway hold", func() bool {
		return countRows(f, "SELECT count(*) FROM deliveries WHERE id=$1 AND status='held'", id) == 1
	})
	var groups api.Page[api.GatewayGroup]
	f.c.Get("/gateway/groups").Want(200).JSON(&groups)
	if len(groups.Items) != 1 || groups.Items[0].Status != "held" {
		t.Fatal("held group was not shown in the queue")
	}
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_skip CHECK(action<>'gateway.hold_skip') NOT VALID`)
	f.c.Post("/gateway/holds/"+id+"/skip", nil).Want(503)
	if countRows(f, "SELECT count(*) FROM deliveries WHERE id=$1 AND status='held'", id) != 1 {
		t.Fatal("unaudited skip released the hold")
	}
	sqlExec(f, "ALTER TABLE audit_log DROP CONSTRAINT reject_skip")
	f.c.Post("/gateway/holds/"+id+"/skip", nil).Want(204)
	if countRows(f, "SELECT count(*) FROM deliveries WHERE id=$1 AND status='cancelled'", id) != 1 ||
		countRows(f, "SELECT count(*) FROM delivery_attempts WHERE delivery_id=$1", id) != 1 {
		t.Fatal("hold settlement permitted duplicate wire work")
	}
}

func TestWorkflowSelfReturnCannotCreateFreshRoot(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) {
		c.Role, c.DestinationVerification = "api", "required"
		c.SelfReturnOrigins = []*url.URL{c.IngestBaseURL}
	}})
	ep, _ := f.endpoint(nil)
	w := createWorkflow(f, api.WorkflowStep{ID: "trusted", Kind: "branch", When: "true"})
	saveWorkflowTrigger(f, w, ep, true, true)
	destination := f.destination("Local return", f.env.BaseURL+config.SelfReturnPath+ep, nil)
	f.c.Post("/destinations/"+destination+"/verify", nil).Want(200)
	f.route(ep, []string{destination}, nil)
	sqlExec(f, "UPDATE workspaces SET outbound_root_limit=2 WHERE id=$1", f.c.Workspace)
	testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) {
		c.Role, c.DestinationVerification = "worker", "required"
		c.SelfReturnOrigins = f.env.Cfg.SelfReturnOrigins
	}})
	root := f.c.Post("/endpoints/"+ep+"/send", map[string]any{"body": "loop diagnostic"}).Want(200).Str("event_id")
	f.waitDeliveries("", "succeeded", 2, 9*time.Second)
	f.waitDeliveries("", "dead", 1, 9*time.Second)
	if countRows(f, "SELECT count(*) FROM workflow_capture_starts") != 0 ||
		countRows(f, "SELECT count(*) FROM events WHERE origin='self_return' AND execution_root_id=$1", root) != 2 {
		t.Fatal("return incorrectly obtained production trigger authority")
	}
}

func TestWorkflowSubflowSharesSpentBudget(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	child := createWorkflow(f, api.WorkflowStep{ID: "denied", Kind: "http", DestinationID: dest})
	w := createWorkflow(f, api.WorkflowStep{ID: "permitted", Kind: "http", DestinationID: dest},
		api.WorkflowStep{ID: "delegate", Kind: "subflow", After: []string{"permitted"}, WorkflowID: child.ID, Revision: child.Revision})
	sqlExec(f, "UPDATE workspaces SET outbound_root_limit=1 WHERE id=$1", f.c.Workspace)
	run := runWorkflow(f, f.c, w, "shared-budget", nil)
	automationWorker(t, f, delivery.Config{})
	mustReceive(t, sink)
	workflowState(f, run.ID, "cancelled")
	if countRows(f, "SELECT count(*) FROM workflow_runs WHERE root_id=$1 AND parent_id=$1 AND spent=0 AND status='cancelled'", run.ID) != 1 ||
		countRows(f, "SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL") != 1 {
		t.Fatal("child failed to share the root allowance")
	}
	select {
	case extra := <-sink:
		t.Fatalf("child replenished the shared allowance: %s", extra.Body)
	default:
	}
}

func TestWorkflowCancelRecordsInFlightOutcome(t *testing.T) {
	f := automationAPI(t)
	release := make(chan struct{})
	var once sync.Once
	dest, sink := automationSink(t, f, func(w http.ResponseWriter, _ []byte, _ http.Header) {
		select {
		case <-release:
			w.WriteHeader(204)
		case <-time.After(4 * time.Second):
			w.WriteHeader(503)
		}
	})
	w := createWorkflow(f, api.WorkflowStep{ID: "inFlight", Kind: "http", DestinationID: dest},
		api.WorkflowStep{ID: "after", Kind: "http", DestinationID: dest, After: []string{"inFlight"}})
	run := runWorkflow(f, f.c, w, "inflight-cancel", nil)
	automationWorker(t, f, delivery.Config{})
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	mustReceive(t, sink)
	f.c.Post("/workflow-runs/"+run.ID+"/cancel", nil).Want(204)
	once.Do(func() { close(release) })
	workflowState(f, run.ID, "cancelled")
	if countRows(f, "SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND step_id='inFlight' AND status='succeeded'", run.ID) != 1 ||
		countRows(f, "SELECT count(*) FROM deliveries WHERE trigger='workflow'") != 1 {
		t.Fatal("cancellation lost the in-flight outcome or dispatched a new step")
	}
}

func TestWorkflowExpiredInputSettlesEvidenceUnavailable(t *testing.T) {
	f := automationAPI(t)
	dest, _ := automationSink(t, f, nil)
	w := createWorkflow(f, api.WorkflowStep{ID: "needsInput", Kind: "http", When: "body.approved == true", DestinationID: dest})
	start := runWorkflow(f, f.c, w, "expired-input", map[string]any{"approved": true, "secret": "workflow-expiry-canary"})
	sqlExec(f, "UPDATE workflow_runs SET created_at=clock_timestamp()-interval '25 hours' WHERE id=$1", start.ID)
	janitor := lifecycle.Janitor{Store: f.env.App.Store, Log: f.env.App.Log, AuditRetention: 365 * 24 * time.Hour, TestRunRetention: 90 * 24 * time.Hour}
	if err := janitor.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	automationWorker(t, f, delivery.Config{})
	workflowState(f, start.ID, "evidence_unavailable")
	if countRows(f, "SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND status='evidence_unavailable'", start.ID) != 1 ||
		countRows(f, "SELECT count(*) FROM deliveries WHERE trigger='workflow'") != 0 {
		t.Fatal("expired evidence allowed progression")
	}
	detail := f.c.Get("/workflow-runs/" + start.ID).Want(200)
	if bytes.Contains(detail.Raw, []byte("workflow-expiry-canary")) || countRows(f, "SELECT count(*) FROM workflow_runs WHERE id=$1 AND input IS NULL", start.ID) != 1 {
		t.Fatal("expired evidence remained recoverable")
	}
}

func TestStoredKeyTriggerAuthorityRevokesCommittedEligibility(t *testing.T) {
	f := automationAPI(t)
	other := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "api" }})
	dest, sink := automationSink(t, f, nil)
	ep, u := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"}, "reject_invalid": true})
	secrets := "/endpoints/" + ep + "/secrets"
	key := f.c.Post(secrets, map[string]string{"secret": "revocable-trigger-producer", "use_class": "verification_only"}).Want(201).Str("id")
	w := createWorkflow(f, api.WorkflowStep{ID: "never", Kind: "http", DestinationID: dest})
	saveWorkflowTrigger(f, w, ep, false, false)
	ev, status := sendSignedCapture(t, u, "revocable-trigger-producer")
	if status != 200 || countRows(f, "SELECT count(*) FROM workflow_capture_starts WHERE event_id=$1 AND key_id=$2 AND consumed_at IS NULL", ev, key) != 1 {
		t.Fatal("producer did not have committed eligibility before revocation")
	}
	f.c.Delete(secrets + "/" + key).Want(204)
	replicaURL := other.BaseURL + strings.TrimPrefix(u, f.env.BaseURL)
	if _, status := sendSignedCapture(t, replicaURL, "revocable-trigger-producer"); status != 401 {
		t.Fatal("revoked material still verified on the second API")
	}
	automationWorker(t, f, delivery.Config{})
	testutil.Eventually(t, 7*time.Second, "revoked trigger denied", func() bool {
		return countRows(f, "SELECT count(*) FROM workflow_runs WHERE source_event_id=$1 AND status='cancelled'", ev) == 1
	})
	select {
	case r := <-sink:
		t.Fatalf("revoked authority reached the receiver: %s", r.Body)
	default:
	}
	if countRows(f, "SELECT count(*) FROM deliveries WHERE trigger='workflow'") != 0 {
		t.Fatal("revoked trigger queued a production effect")
	}
}
