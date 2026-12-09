package integration

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/lifecycle"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestWorkflowConditionalApprovalCannotAuthorizeSend(t *testing.T) {
	f := automationAPI(t)
	dest, _ := automationSink(t, f, nil)
	def := api.WorkflowDefinition{Name: "conditional approval", Steps: []api.WorkflowStep{
		{ID: "review", Kind: "approval", When: "false"},
		{ID: "ready", Kind: "branch", When: "true"},
		{ID: "join", Kind: "join", After: []string{"review", "ready"}},
		{ID: "send", Kind: "http", After: []string{"join"}, DestinationID: dest},
	}}
	f.c.Post("/workflows", def).Want(422)
}

func TestScheduleOccurrenceLatestGraceAfterMissedIntervals(t *testing.T) {
	f := automationAPI(t)
	w := createWorkflow(f, api.WorkflowStep{ID: "start", Kind: "branch", When: "true"})
	var now time.Time
	if err := f.env.App.Pool.QueryRow(t.Context(), "SELECT clock_timestamp()").Scan(&now); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		age  time.Duration
		want int
	}{
		{"in grace", 5 * time.Second, 1},
		{"outside grace", 40 * time.Second, 0},
	} {
		first := now.Add(-3*time.Minute - tc.age)
		row := f.c.Post("/schedules", api.WorkflowScheduleInput{Name: tc.name, WorkflowID: w.ID, Revision: w.Revision,
			FirstAt: first, Every: 60, Misfire: "skip"}).Want(201)
		id := row.Str("id")
		if err := f.env.App.Store.ConsumeWorkflowSchedules(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := f.env.App.Store.ConsumeWorkflowSchedules(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := countRows(f, "SELECT count(*) FROM workflow_runs WHERE schedule_id=$1", id); got != tc.want {
			t.Errorf("%s: created %d total occurrences, want %d", tc.name, got, tc.want)
		}
		if got := countRows(f, `SELECT count(*) FROM workflow_runs WHERE schedule_id=$1
			AND scheduled_for=(SELECT first_at+interval '3 min' FROM workflow_schedules WHERE id=$1)`, id); got != tc.want {
			t.Errorf("%s: got %d occurrences, want %d", tc.name, got, tc.want)
		}
	}
}

func TestGatewayBatchHousekeepingBeforeRecovery(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	ep, u := f.endpoint(nil)
	f.route(ep, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "batch", Key: "body.key", WindowSeconds: 300, BatchSize: 2}})
	send(t, u, `{"key":"old"}`, nil)
	send(t, u, `{"key":"new"}`, nil)
	var old string
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT delivery_id FROM gateway_dispositions ORDER BY id LIMIT 1`).Scan(&old); err != nil {
		t.Fatal(err)
	}
	sqlExec(f, `UPDATE gateway_dispositions SET at=now()-interval '25 hours' WHERE delivery_id=$1`, old)
	sqlExec(f, `UPDATE gateway_groups SET window_end=now()-interval '1 minute'`)
	sqlExec(f, `UPDATE deliveries SET deadline_at=now()-interval '1 second' WHERE id=$1`, old)
	janitor := lifecycle.Janitor{Store: f.env.App.Store, Log: f.env.App.Log, AuditRetention: 365 * 24 * time.Hour, TestRunRetention: 90 * 24 * time.Hour}
	if err := janitor.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if countRows(f, `SELECT count(*) FROM gateway_dispositions WHERE delivery_id=$1 AND disposition='admitted'`, old) != 1 {
		t.Fatal("janitor removed membership before sealing the expired batch")
	}
	automationWorker(t, f, delivery.Config{})
	if got := mustReceive(t, sink); got.DeliveryID == old {
		t.Fatal("expired batch sent")
	}
	if countRows(f, `SELECT count(*) FROM deliveries WHERE id=$1 AND status='dead'`, old) != 1 {
		t.Fatal("expired batch remained active")
	}
}

func TestGatewayAdmissionEndpointSendRetryAfter(t *testing.T) {
	f := automationAPI(t)
	dest, _ := automationSink(t, f, nil)
	ep, u := f.endpoint(nil)
	f.route(ep, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "single", Priority: 1}})
	// The capacity limit is real. Use payload-free fixture receipts to reach it.
	send(t, u, `{}`, nil)
	sqlExec(f, `INSERT INTO gateway_dispositions(workspace_id,id,event_id,route_id,destination_id,revision,disposition,at)
		SELECT workspace_id,gen_random_uuid(),gen_random_uuid(),route_id,destination_id,revision,'invalid_key',now()
		FROM gateway_dispositions CROSS JOIN generate_series(1,32767)`)
	res := f.c.Post("/endpoints/"+ep+"/send", map[string]string{"body": "{}"}).Want(http.StatusTooManyRequests)
	if res.Header.Get("Retry-After") != "5" || res.Str("code") != "gateway_capacity" {
		t.Fatal("authenticated response lost gateway retry guidance")
	}
	if countRows(f, "SELECT count(*) FROM events") != 1 || countRows(f, "SELECT count(*) FROM gateway_dispositions") != 32768 {
		t.Fatal("refusal committed capture work")
	}
}

func TestGatewayOrderingCancelAfterReservation(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	ep, u := f.endpoint(nil)
	f.route(ep, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "single", Key: "body.key", Ordered: true}})
	_, first := send(t, u, `{"key":"same","position":"first"}`, nil)
	_, next := send(t, u, `{"key":"same","position":"next"}`, nil)
	var predecessor string
	if err := f.env.App.Pool.QueryRow(t.Context(), "SELECT id FROM deliveries WHERE event_id=$1", first).Scan(&predecessor); err != nil {
		t.Fatal(err)
	}
	reserved, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	resume := func() { once.Do(func() { close(release) }) }
	defer resume()
	automationWorker(t, f, delivery.Config{LeaseMargin: 15 * time.Second, AfterAutomationReservation: func(ctx context.Context, c *store.ClaimedDelivery) {
		if c.ID == predecessor {
			close(reserved)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}})
	select {
	case <-reserved:
	case <-time.After(5 * time.Second):
		t.Fatal("did not reach the wire guard")
	}
	automationWorker(t, f, delivery.Config{})
	before := f.c.Get("/deliveries/" + predecessor).Want(200)
	if before.Str("status") != "running" {
		t.Fatalf("predecessor settled before cancellation: %s", before.Str("status"))
	}
	cancelled := f.c.Post("/deliveries/"+predecessor+"/cancel", nil)
	if cancelled.Status != 200 {
		t.Fatalf("cancel after reservation returned %d (%s); current state %s", cancelled.Status, cancelled.Str("code"), f.c.Get("/deliveries/"+predecessor).Want(200).Str("status"))
	}
	if cancelled.Map()["cancel_requested"] != true {
		t.Fatal("cancellation released partition early")
	}
	select {
	case <-sink:
		t.Fatal("partition sent before predecessor settled")
	case <-time.After(400 * time.Millisecond):
	}
	if countRows(f, "SELECT count(*) FROM deliveries WHERE event_id=$1 AND attempt_count=0", next) != 1 {
		t.Fatal("successor was claimed before settlement")
	}
	resume()
	if got := mustReceive(t, sink); !bytes.Contains(got.Body, []byte("next")) {
		t.Fatal("cancelled predecessor reached the wire")
	}
	f.c.Post("/deliveries/"+predecessor+"/retry", nil).Want(409)
	if countRows(f, "SELECT count(*) FROM deliveries WHERE id=$1 AND status='cancelled'", predecessor) != 1 {
		t.Fatal("cancelled predecessor did not settle")
	}
}

func TestGatewayOrderingHoldSurvivesCaptureDeletion(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	ep, u := f.endpoint(nil)
	route := f.route(ep, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "single", Key: "'one'", Ordered: true}})
	_, first := send(t, u, `{"first":true}`, nil)
	_, next := send(t, u, `{"next":true}`, nil)
	c, err := f.env.App.Store.ClaimForDestination(t.Context(), dest, "lost-ordered", 1, 2*time.Second)
	if err != nil || len(c) != 1 {
		t.Fatalf("claim: %v", err)
	}
	claim := &c[0]
	ok, err := f.env.App.Store.ReserveRenderedDeliveryTransmission(t.Context(), claim, "lost-ordered", false, claim.Dest.URL, http.MethodPost)
	if !ok || err != nil {
		t.Fatalf("reserve: %v", err)
	}
	sqlExec(f, "UPDATE deliveries SET lease_expires_at=now()-interval '1 second' WHERE id=$1", claim.ID)
	if _, err := f.env.App.Store.ReapExpiredLeases(t.Context(), 10); err != nil {
		t.Fatal(err)
	}
	if f.c.Get("/deliveries/"+claim.ID).Want(200).Str("status") != "held" {
		t.Fatal("a lost reserved attempt released the partition")
	}
	f.c.Delete("/events/" + first).Want(204)
	if countRows(f, "SELECT count(*) FROM delivery_upgrade_holds WHERE delivery_id=$1 AND gateway_partition IS NOT NULL AND settled_at IS NULL", claim.ID) != 1 {
		t.Fatal("source purge removed the partition fence")
	}
	sqlExec(f, "UPDATE gateway_dispositions SET at=now()-interval '25 hours' WHERE delivery_id=$1", claim.ID)
	janitor := lifecycle.Janitor{Store: f.env.App.Store, Log: f.env.App.Log, AuditRetention: 365 * 24 * time.Hour, TestRunRetention: 90 * 24 * time.Hour}
	if err := janitor.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if countRows(f, "SELECT count(*) FROM gateway_dispositions WHERE delivery_id=$1", claim.ID) != 0 {
		t.Fatal("admission history did not expire")
	}
	if c, err := f.env.App.Store.ClaimForDestination(t.Context(), dest, "successor", 1, 2*time.Second); err != nil || len(c) != 0 {
		t.Fatalf("unresolved predecessor released the successor: %v", err)
	}
	listing := "/gateway/holds?route_id=" + route
	holds := f.c.Get(listing).Want(200).Map()["items"].([]any)
	if len(holds) != 1 {
		t.Fatalf("listed %d unresolved holds after history expired", len(holds))
	}
	hold := holds[0].(map[string]any)
	if hold["id"] != claim.ID || hold["purged_at"] == nil || hold["destination_id"] != dest {
		t.Fatal("listing did not expose the purged delivery's minimal hold")
	}
	skip := "/gateway/holds/" + hold["id"].(string) + "/skip"
	other := *f.c
	other.Workspace = f.c.Post("/workspaces", map[string]string{"name": "other hold viewer"}).Want(201).Str("id")
	if len(other.Get(listing).Want(200).Map()["items"].([]any)) != 0 {
		t.Fatal("another workspace could list the hold")
	}
	other.Post(skip, nil).Want(404)
	f.c.Post(skip, nil).Want(204)
	if len(f.c.Get(listing).Want(200).Map()["items"].([]any)) != 0 {
		t.Fatal("settled hold was still listed")
	}
	automationWorker(t, f, delivery.Config{})
	if got := mustReceive(t, sink); !bytes.Contains(got.Body, []byte("next")) {
		t.Fatal("wrong member was delivered")
	}
	if countRows(f, "SELECT count(*) FROM deliveries WHERE event_id=$1 AND attempt_count=1", next) != 1 {
		t.Fatal("successor was not released once")
	}
}

func TestGatewayAggregateReplayRequiresDirectDestination(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	ep, u := f.endpoint(nil)
	f.route(ep, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "count", Key: "'group'", WindowSeconds: 300}})
	_, ev := send(t, u, `{"member":"original"}`, nil)
	r := api.ReplayInput{EventIDs: []string{ev}, Target: "routes"}
	for _, path := range []string{"/replays/preview", "/replays"} {
		if f.c.Post(path, r).Want(409).Str("code") != "gateway_replay_requires_destination" {
			t.Fatal("Gateway replay rejected without the required disposition")
		}
	}
	if countRows(f, "SELECT count(*) FROM deliveries WHERE event_id=$1", ev) != 0 {
		t.Fatal("route replay enqueued a member delivery")
	}
	sqlExec(f, "UPDATE gateway_groups SET window_end=now()-interval '1 second'")
	automationWorker(t, f, delivery.Config{})
	if got := mustReceive(t, sink); !bytes.Contains(got.Body, []byte(`"count":1`)) || bytes.Contains(got.Body, []byte("member")) {
		t.Fatal("count receiver saw a member payload")
	}
}

func TestWorkflowDeletedBindingDoesNotBlockOtherRuns(t *testing.T) {
	f := automationAPI(t)
	dest, _ := automationSink(t, f, nil)
	w := createWorkflow(f, api.WorkflowStep{ID: "delay", Kind: "delay", Seconds: 1},
		api.WorkflowStep{ID: "send", Kind: "http", After: []string{"delay"}, DestinationID: dest})
	old := runWorkflow(f, f.c, w, "stale-binding", nil)
	if err := f.env.App.Store.AdvanceWorkflows(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.c.Delete("/destinations/" + dest).Want(204)
	sqlExec(f, "UPDATE workflow_steps SET ready_at=now()-interval '1 second' WHERE run_id=$1", old.ID)
	otherWorkspace := f.c.Post("/workspaces", map[string]string{"name": "independent tenant"}).Want(201).Str("id")
	otherClient := *f.c
	otherClient.Workspace = otherWorkspace
	other := &fixture{t: t, env: f.env, c: &otherClient}
	usable, sink := automationSink(t, other, nil)
	independent := createWorkflow(other, api.WorkflowStep{ID: "other", Kind: "http", DestinationID: usable})
	good := runWorkflow(other, &otherClient, independent, "independent", nil)
	automationWorker(t, f, delivery.Config{})
	workflowState(f, old.ID, "failed")
	workflowState(other, good.ID, "succeeded")
	mustReceive(t, sink)
	if countRows(f, "SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND step_id='send' AND status='destination_unavailable'", old.ID) != 1 {
		t.Fatal("missing receiver did not have a visible terminal step")
	}
}

func TestWorkflowFailureBackoffIsScopedByWorkspace(t *testing.T) {
	f := automationAPI(t)
	w := createWorkflow(f, api.WorkflowStep{ID: "ready", Kind: "branch", When: "true"})
	bad := runWorkflow(f, f.c, w, "progression-error", nil)
	otherClient := *f.c
	otherClient.Workspace = f.c.Post("/workspaces", map[string]string{"name": "independent backoff tenant"}).Want(201).Str("id")
	other := &fixture{t: t, env: f.env, c: &otherClient}
	otherWorkflow := createWorkflow(other, api.WorkflowStep{ID: "ready", Kind: "branch", When: "true"})
	good := runWorkflow(other, &otherClient, otherWorkflow, "future-tick", nil)
	sqlExec(f, "UPDATE workflow_runs SET id=$3,root_id=$3,next_tick='infinity' WHERE workspace_id=$1 AND id=$2",
		otherClient.Workspace, good.ID, bad.ID)
	// Emulate malformed stored evidence in one pinned revision so its
	// progression transaction fails and uses the ordinary recovery backoff.
	sqlExec(f, "UPDATE workflow_versions SET steps='{}' WHERE workspace_id=$1 AND workflow_id=$2", f.c.Workspace, w.ID)
	if err := f.env.App.Store.AdvanceWorkflows(t.Context()); err == nil {
		t.Fatal("the fixture did not exercise a progression failure")
	}
	if countRows(f, "SELECT count(*) FROM workflow_runs WHERE workspace_id=$1 AND id=$2 AND next_tick>now()", f.c.Workspace, bad.ID) != 1 {
		t.Fatal("the failed run was not deferred")
	}
	if countRows(f, "SELECT count(*) FROM workflow_runs WHERE workspace_id=$1 AND id=$2 AND next_tick='infinity'", otherClient.Workspace, bad.ID) != 1 {
		t.Fatal("failure backoff changed another workspace's tick")
	}
}

func TestWorkflowCancelsPendingDeliveryAndExpiresPausedWork(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	f.c.Patch("/destinations/"+dest, map[string]bool{"paused": true}).Want(200)
	// An already paused binding can queue work. No worker can claim it.
	w := createWorkflow(f, api.WorkflowStep{ID: "send", Kind: "http", DestinationID: dest})
	cancelled := runWorkflow(f, f.c, w, "pending-cancel", nil)
	expired := runWorkflow(f, f.c, w, "pending-expiry", nil)
	if err := f.env.App.Store.AdvanceWorkflows(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.c.Post("/workflow-runs/"+cancelled.ID+"/cancel", nil).Want(204)
	sqlExec(f, `UPDATE deliveries SET deadline_at=now()-interval '1 second' WHERE id=(SELECT delivery_id FROM workflow_steps WHERE run_id=$1)`, expired.ID)
	automationWorker(t, f, delivery.Config{})
	workflowState(f, cancelled.ID, "cancelled")
	workflowState(f, expired.ID, "failed")
	if countRows(f, `SELECT count(*) FROM deliveries WHERE trigger='workflow' AND status='pending'`) != 0 ||
		countRows(f, `SELECT count(*) FROM deliveries WHERE trigger='workflow' AND status='cancelled'`) != 1 {
		t.Fatal("workflow completion left pending automation")
	}
	select {
	case <-sink:
		t.Fatal("paused receiver received an effect")
	default:
	}
}

func TestWorkflowDispatchRequiresApprovalThroughJoinAndSubflow(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	child := createWorkflow(f, api.WorkflowStep{ID: "send", Kind: "http", DestinationID: dest})
	w := createWorkflow(f, api.WorkflowStep{ID: "review", Kind: "approval"}, api.WorkflowStep{ID: "ready", Kind: "branch", When: "true"},
		api.WorkflowStep{ID: "join", Kind: "join", After: []string{"review", "ready"}},
		api.WorkflowStep{ID: "child", Kind: "subflow", WorkflowID: child.ID, Revision: child.Revision, After: []string{"join"}})
	run := runWorkflow(f, f.c, w, "older-skipped-approval", nil)
	// This row represents a conditional approval already skipped before upgrade.
	sqlExec(f, `INSERT INTO workflow_steps(workspace_id,run_id,step_id,status) VALUES($1,$2,'review','skipped')`, f.c.Workspace, run.ID)
	automationWorker(t, f, delivery.Config{})
	workflowState(f, run.ID, "cancelled")
	if countRows(f, "SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL") != 0 {
		t.Fatal("skipped ancestor allowed transmission")
	}
	select {
	case <-sink:
		t.Fatal("missing approval reached the receiver")
	default:
	}
}

func TestWorkflowParentRevalidatesCompletedChildApproval(t *testing.T) {
	for _, mode := range []string{"revoke during delay", "remove grant after reservation"} {
		t.Run(mode, func(t *testing.T) {
			f := automationAPI(t)
			dest, sink := automationSink(t, f, nil)
			child := createWorkflow(f, api.WorkflowStep{ID: "review", Kind: "approval"})
			parent := createWorkflow(f,
				api.WorkflowStep{ID: "child", Kind: "subflow", WorkflowID: child.ID, Revision: child.Revision},
				api.WorkflowStep{ID: "delay", Kind: "delay", Seconds: 60, After: []string{"child"}},
				api.WorkflowStep{ID: "send", Kind: "http", DestinationID: dest, After: []string{"delay"}})
			reviewer := invite(t, f.env, f.c, "child-reviewer@example.org", "admin")
			reviewerID := reviewer.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
			parentRun := runWorkflow(f, f.c, parent, "completed-child", nil)
			reserved, release := make(chan struct{}, 1), make(chan struct{})
			automationWorker(t, f, delivery.Config{LeaseMargin: 15 * time.Second, AfterAutomationReservation: func(ctx context.Context, _ *store.ClaimedDelivery) {
				reserved <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
			}})
			defer close(release)
			var childRunID string
			testutil.Eventually(t, 8*time.Second, "child awaiting approval", func() bool {
				return f.env.App.Pool.QueryRow(t.Context(), `SELECT id FROM workflow_runs WHERE parent_id=$1 AND status='waiting'`, parentRun.ID).Scan(&childRunID) == nil
			})
			approval := "/workflow-runs/" + childRunID + "/steps/review/approval"
			reviewer.Post(approval, map[string]bool{}).Want(204)
			workflowState(f, childRunID, "succeeded")
			testutil.Eventually(t, 8*time.Second, "parent delay after child completion", func() bool {
				return countRows(f, `SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND step_id='delay' AND status='waiting'`, parentRun.ID) == 1
			})
			var detail api.WorkflowRunDetail
			reviewer.Get("/workflow-runs/" + childRunID).Want(200).JSON(&detail)
			if len(detail.Steps) != 1 || !detail.Steps[0].ApprovalRevocable {
				t.Fatal("completed child approval was not revocable while its lineage was active")
			}
			var initiatorDetail api.WorkflowRunDetail
			f.c.Get("/workflow-runs/" + childRunID).Want(200).JSON(&initiatorDetail)
			if len(initiatorDetail.Steps) != 1 || initiatorDetail.Steps[0].ApprovalRevocable {
				t.Fatal("initiating administrator was offered revocation")
			}
			f.c.Post(approval, map[string]bool{"revoke": true}).Want(403)
			if mode == "revoke during delay" {
				reviewer.Post(approval, map[string]bool{"revoke": true}).Want(204)
			}
			sqlExec(f, "UPDATE workflow_steps SET ready_at=now() WHERE run_id=$1 AND step_id='delay'", parentRun.ID)
			if mode == "remove grant after reservation" {
				select {
				case <-reserved:
				case <-time.After(8 * time.Second):
					t.Fatal("parent did not reach dispatch")
				}
				f.c.Patch("/workspace/members/"+reviewerID, map[string]string{"role": "viewer"}).Want(204)
				release <- struct{}{}
			}
			workflowState(f, parentRun.ID, "cancelled")
			select {
			case request := <-sink:
				t.Fatalf("parent dispatched with withdrawn child approval: %s", request.DeliveryID)
			default:
			}
		})
	}
}

func TestWorkflowChildEntryDoesNotRequireFutureApproval(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	child := createWorkflow(f, api.WorkflowStep{ID: "first", Kind: "http", DestinationID: dest},
		api.WorkflowStep{ID: "review", Kind: "approval", After: []string{"first"}})
	parent := createWorkflow(f, api.WorkflowStep{ID: "delegate", Kind: "subflow", WorkflowID: child.ID, Revision: child.Revision},
		api.WorkflowStep{ID: "last", Kind: "http", DestinationID: dest, After: []string{"delegate"}})
	reviewer := invite(t, f.env, f.c, "future-reviewer@example.org", "admin")
	run := runWorkflow(f, f.c, parent, "approval-after-first-send", nil)
	automationWorker(t, f, delivery.Config{})
	if got := mustReceive(t, sink); !bytes.Contains(got.Body, []byte(`"step_id":"first"`)) {
		t.Fatal("child entry sent the wrong step")
	}
	var childID string
	testutil.Eventually(t, 8*time.Second, "child reached its approval", func() bool {
		return f.env.App.Pool.QueryRow(t.Context(), "SELECT id FROM workflow_runs WHERE parent_id=$1 AND status='waiting'", run.ID).Scan(&childID) == nil
	})
	reviewer.Post("/workflow-runs/"+childID+"/steps/review/approval", map[string]bool{}).Want(204)
	if got := mustReceive(t, sink); !bytes.Contains(got.Body, []byte(`"step_id":"last"`)) {
		t.Fatal("parent did not accept the current child approval")
	}
	workflowState(f, run.ID, "succeeded")
}

func TestWorkflowInternalInitiatorCannotApproveOwnCapture(t *testing.T) {
	for _, source := range []string{"endpoint", "test"} {
		t.Run(source, func(t *testing.T) {
			f := automationAPI(t)
			dest, sink := automationSink(t, f, nil)
			ep, _ := f.endpoint(nil)
			w := createWorkflow(f, api.WorkflowStep{ID: "review", Kind: "approval"}, api.WorkflowStep{ID: "send", Kind: "http", After: []string{"review"}, DestinationID: dest})
			saveWorkflowTrigger(f, w, ep, false, true)
			initiator := invite(t, f.env, f.c, "internal-initiator-"+source+"@example.org", "admin")
			reviewer := invite(t, f.env, f.c, "independent-reviewer-"+source+"@example.org", "admin")
			token := initiator.Post("/tokens", map[string]any{"name": "internal origin", "scopes": []string{"events:write", "tests:write", "workflows:trigger-internal"}}).Want(201).Str("secret")
			c := initiator.WithToken(token)
			c.Headers = map[string]string{"Idempotency-Key": "captured-" + source}
			event := ""
			if source == "endpoint" {
				event = c.Post("/endpoints/"+ep+"/send", map[string]bool{"trigger_workflow": true}).Want(200).Str("event_id")
			} else {
				tc := f.c.Post("/test-cases", map[string]any{"name": "origin", "target": map[string]string{"type": "endpoint", "id": ep},
					"request": map[string]string{"method": "POST"}, "assertions": []map[string]string{{"type": "status", "value": "200"}}}).Want(201).Str("id")
				var report api.TestRun
				c.Post("/test-cases/"+tc+"/run", map[string]bool{"trigger_workflow": true}).Want(200).JSON(&report)
				event = report.Response.EventID
			}
			automationWorker(t, f, delivery.Config{})
			var id string
			testutil.Eventually(t, 5*time.Second, "internal approval wait", func() bool {
				return f.env.App.Pool.QueryRow(t.Context(), "SELECT id FROM workflow_runs WHERE source_event_id=$1 AND status='waiting'", event).Scan(&id) == nil
			})
			runPath := "/workflow-runs/" + id
			path := runPath + "/steps/review/approval"
			for _, denied := range []*testutil.Client{initiator, f.c} {
				var detail api.WorkflowRunDetail
				denied.Get(runPath).Want(200).JSON(&detail)
				if len(detail.Steps) != 1 || detail.Steps[0].ApprovalAvailable {
					t.Fatal("a principal involved in the capture was offered approval")
				}
			}
			var review api.WorkflowRunDetail
			reviewer.Get(runPath).Want(200).JSON(&review)
			if len(review.Steps) != 1 || !review.Steps[0].ApprovalAvailable {
				t.Fatal("the independent reviewer was not offered approval")
			}
			initiator.Post(path, map[string]bool{}).Want(403)
			f.c.Post(path, map[string]bool{}).Want(403)
			if countRows(f, "SELECT count(*) FROM deliveries WHERE trigger='workflow'") != 0 {
				t.Fatal("self approval queued a send")
			}
			reviewer.Post(path, map[string]bool{}).Want(204)
			mustReceive(t, sink)
			workflowState(f, id, "succeeded")
		})
	}
}

type dropSavedWorkflowResponse struct{}

func (dropSavedWorkflowResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	_, err = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}
	return nil, io.ErrUnexpectedEOF
}

func TestStoredKeyTriggerAuthoritySavedTestRecovery(t *testing.T) {
	t.Run("one connection", func(t *testing.T) { testSavedWorkflowTestRecovery(t, 1, false) })
	t.Run("small pools across replicas", func(t *testing.T) { testSavedWorkflowTestRecovery(t, 2, true) })
}

func testSavedWorkflowTestRecovery(t *testing.T, connections int, secondReplica bool) {
	smallAPI := func(c *testutilConfig) { c.Role, c.DBMaxConns = "api", connections }
	f := newFixture(t, testutil.Options{Config: smallAPI})
	other := f.env
	if secondReplica {
		other = testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: smallAPI})
	}
	dest, sink := automationSink(t, f, nil)
	ep, _ := f.endpoint(map[string]any{"verification": map[string]string{"provider": "github"}, "reject_invalid": true, "ip_allowlist": []string{"127.0.0.0/8"}})
	f.c.Post("/endpoints/"+ep+"/secrets", map[string]string{"secret": "idempotent-test-signing-fixture", "use_class": "test_signing"}).Want(201)
	w := createWorkflow(f, api.WorkflowStep{ID: "receive", Kind: "http", DestinationID: dest})
	saveWorkflowTrigger(f, w, ep, false, true)
	tc := f.c.Post("/test-cases", map[string]any{"name": "atomic test run", "target": map[string]string{"type": "endpoint", "id": ep},
		"request":    map[string]string{"method": "POST", "body": "signed saved fixture"},
		"signing":    map[string]any{"provider": "none", "use_endpoint_policy": true},
		"assertions": []map[string]string{{"type": "status", "value": "200"}}}).Want(201).Str("id")
	token := f.c.Post("/tokens", map[string]any{"name": "scoped trigger", "scopes": []string{"tests:read", "tests:write", "endpoint-secrets:sign", "workflows:trigger-internal"}}).Want(201).Str("secret")
	path := "/test-cases/" + tc + "/run"
	payload := map[string]bool{"trigger_workflow": true}
	f.c.WithToken(token).Post(path, payload).Want(400)
	const key = "saved-test-recovery"
	// Start with a cold capture cache. The first request must complete even
	// when its own transaction already owns the only connection.
	req, err := http.NewRequest(http.MethodPost, f.env.BaseURL+"/api/v1"+path, strings.NewReader(`{"trigger_workflow":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	client := &http.Client{Transport: dropSavedWorkflowResponse{}, Timeout: 8 * time.Second}
	lost := make(chan error, 1)
	go func() { _, err := client.Do(req); lost <- err }()
	if !secondReplica {
		if err := <-lost; !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected a committed response lost from the one-connection API, got %T", err)
		}
	}
	var wg sync.WaitGroup
	results := make(chan string, 8)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replica := f.env
			if i%2 == 1 {
				replica = other
			}
			c := replica.NewClient().WithToken(token)
			c.Headers = map[string]string{"Idempotency-Key": key}
			results <- c.Post(path, payload).Want(200).Str("id")
		}()
	}
	wg.Wait()
	close(results)
	if secondReplica {
		if err := <-lost; !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected response loss, got %v", err)
		}
	}
	if len(results) != 8 {
		t.Fatalf("recovered %d of 8 retries", len(results))
	}
	id := ""
	for got := range results {
		if id != "" && id != got {
			t.Fatal("retry created a second saved run")
		}
		id = got
	}
	if id == "" || countRows(f, "SELECT count(*) FROM workflow_capture_starts") != 1 || countRows(f, "SELECT count(*) FROM test_runs") != 1 {
		t.Fatal("capture and saved result were not bound to one start")
	}
	changed := other.NewClient().WithToken(token)
	changed.Headers = map[string]string{"Idempotency-Key": key}
	changed.Post(path, map[string]any{"trigger_workflow": true, "secret": "different"}).Want(409)
	automationWorker(t, f, delivery.Config{})
	mustReceive(t, sink)
	testutil.Eventually(t, 5*time.Second, "one saved-test workflow", func() bool { return countRows(f, "SELECT count(*) FROM workflow_runs WHERE status='succeeded'") == 1 })
	if countRows(f, "SELECT count(*) FROM deliveries WHERE trigger='workflow'") != 1 {
		t.Fatal("retry reproduced the effect")
	}
}
