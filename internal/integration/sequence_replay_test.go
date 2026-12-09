package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/lifecycle"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5/pgconn"
)

func approveSequence(t *testing.T, f *fixture, admin, actor *testutil.Client, actorKind, actorID, key string, body api.ReplayInput) *testutil.Client {
	t.Helper()
	preview := actor.Post("/replays/preview", body).Want(200)
	if !preview.Map()["requires_confirmation"].(bool) || len(preview.Items()) != len(body.EventIDs) {
		t.Fatal("sequence preview lacks approval or item provenance")
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	nonce := admin.Post("/agent-approvals", map[string]any{
		"operation": "create-replay", "path": "/replays", "actor_kind": actorKind, "actor_id": actorID,
		"request_body": string(raw), "budget": len(body.EventIDs), "replay_set": preview.Str("replay_set"),
		"revision": admin.Get("/agent-approvals/revision").Want(200).Map()["revision"],
	}).Want(200).Str("nonce")
	c := *actor
	c.Headers = map[string]string{"Idempotency-Key": key, "X-WrongEndpoint-Approval": nonce}
	return &c
}

func accountID(f *fixture) string {
	return f.c.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
}

func sequenceRows(f *fixture, id string) []api.SequenceReplayItem {
	var rows []api.SequenceReplayItem
	f.c.Get("/replays/" + id + "/sequence").Want(200).JSON(&rows)
	return rows
}

func TestSequenceReplayRecordedTimingAndWorkerRestart(t *testing.T) {
	f := automationAPI(t)
	admin := invite(t, f.env, f.c, "sequence-reviewer@example.test", "admin")
	_, source := f.endpoint(map[string]any{"name": "Recorded input"})
	type receipt struct {
		at     time.Time
		body   string
		target string
		auth   string
	}
	got := make(chan receipt, 8)
	_, dest := verifiedPublishingDestination(t, f, "Staging receiver", func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		got <- receipt{time.Now(), string(data), r.URL.RequestURI(), r.Header.Get("Authorization")}
		w.WriteHeader(204)
	})
	env := f.c.Post("/environments", map[string]string{"name": "Staging"}).Want(201)
	f.c.Do(http.MethodPut, "/environments/"+env.Str("id")+"/client-variables", map[string]any{
		"revision": env.Map()["client_variables_revision"], "variables": map[string]any{"replay_target": dest},
	}).Want(200)
	_, a := send(t, source+"/untrusted?target=production", `{"step":1,"instruction":"{{ replay_target }}"}`, map[string]string{
		"Authorization": "Bearer producer-only", "X-Target-URL": "https://unapproved.example/",
	})
	time.Sleep(1500 * time.Millisecond)
	_, b := send(t, source, `{"step":2}`, nil)
	body := api.ReplayInput{EventIDs: []string{b, a}, Sequence: &api.ReplaySequence{EnvironmentID: env.Str("id"), DestinationKey: "replay_target"}}
	c := approveSequence(t, f, admin, f.c, "user", accountID(f), "recorded-order", body)
	c.Post("/replays", api.ReplayInput{EventIDs: []string{a}, Sequence: body.Sequence}).Want(403)
	replay := c.Post("/replays", body).Want(201)
	id := replay.Str("id")
	worker := automationWorker(t, f, delivery.Config{})
	var first, second receipt
	select {
	case first = <-got:
	case <-time.After(8 * time.Second):
		rows := sequenceRows(f, id)
		t.Fatalf("first replay item did not reach the sink: %+v", rows)
	}
	worker.Stop()
	automationWorker(t, f, delivery.Config{})
	select {
	case second = <-got:
	case <-time.After(8 * time.Second):
		t.Fatalf("second replay item did not resume: %+v", sequenceRows(f, id))
	}
	testutil.Eventually(t, 5*time.Second, "both item receipts settle", func() bool {
		return sequenceRows(f, id)[1].Status == "succeeded"
	})
	rows := sequenceRows(f, id)
	gap := rows[1].DueAt.Sub(rows[0].DueAt)
	delta := second.at.Sub(first.at)
	if rows[0].EventID != a || rows[1].EventID != b || rows[0].EnvironmentID == nil || *rows[0].EnvironmentID != env.Str("id") ||
		rows[0].TransmissionID == nil || rows[1].TransmissionID == nil {
		t.Fatalf("wrong durable order or provenance: %+v", rows)
	}
	if (delta - gap).Abs() > 550*time.Millisecond {
		t.Fatalf("receiver timing %v differs from approved gap %v by more than 550ms", delta, gap)
	}
	if !strings.Contains(first.body, "{{ replay_target }}") || !strings.Contains(second.body, `"step":2`) ||
		first.target != "/webhook" || first.auth != "" {
		t.Fatalf("capture instructions changed execution: %#v %#v", first, second)
	}
	if c.Post("/replays", body).Want(201).Str("id") != id || countRows(f, "SELECT count(*) FROM replays") != 1 {
		t.Fatal("same start created new work")
	}
}

func TestSequenceReplayRevocationAndChangedEnvironment(t *testing.T) {
	f := automationAPI(t)
	admin := invite(t, f.env, f.c, "replay-admin@example.test", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "Sequence actor", "scopes": []string{"*"}}).Want(201)
	actor := f.c.WithToken(token.Str("secret"))
	_, source := f.endpoint(nil)
	_, event := send(t, source, `{"sequence":true}`, nil)
	var hits int
	var mu sync.Mutex
	_, first := verifiedPublishingDestination(t, f, "First receiver", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(204)
	})
	_, second := verifiedPublishingDestination(t, f, "Second receiver", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(204)
	})
	env := f.c.Post("/environments", map[string]string{"name": "Selected environment"}).Want(201)
	put := func(revision any, value string) *testutil.Resp {
		return f.c.Do(http.MethodPut, "/environments/"+env.Str("id")+"/client-variables", map[string]any{
			"revision": revision, "variables": map[string]any{"target_id": value},
		}).Want(200)
	}
	next := put(env.Map()["client_variables_revision"], first)
	body := api.ReplayInput{EventIDs: []string{event}, Sequence: &api.ReplaySequence{EnvironmentID: env.Str("id"), DestinationKey: "target_id"}}
	stale := approveSequence(t, f, admin, actor, "token", token.Str("id"), "stale-environment", body)
	put(next.Map()["client_variables_revision"], second)
	stale.Post("/replays", body).Want(403)
	if countRows(f, "SELECT count(*) FROM replays") != 0 {
		t.Fatal("stale environment approval was allowed")
	}
	approved := approveSequence(t, f, admin, actor, "token", token.Str("id"), "revoked-actor", body)
	id := approved.Post("/replays", body).Want(201).Str("id")
	reserved, release := make(chan struct{}), make(chan struct{})
	var resumeOnce sync.Once
	resume := func() { resumeOnce.Do(func() { close(release) }) }
	automationWorker(t, f, delivery.Config{AfterAutomationReservation: func(ctx context.Context, c *store.ClaimedDelivery) {
		if !c.Sequence {
			return
		}
		close(reserved)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}})
	t.Cleanup(resume)
	select {
	case <-reserved:
	case <-time.After(5 * time.Second):
		resume()
		t.Fatal("the approved sequence did not reach the dispatch boundary")
	}
	f.c.Delete("/tokens/" + token.Str("id")).Want(204)
	resume()
	testutil.Eventually(t, 8*time.Second, "revocation stops a claimed replay", func() bool {
		return sequenceRows(f, id)[0].Status == "dead"
	})
	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Fatalf("denied receiver obtained %d requests", hits)
	}
}

func TestReplayRetentionAndReplayHoldHousekeeping(t *testing.T) {
	f := automationAPI(t)
	janitor := lifecycle.Janitor{Store: f.env.App.Store, Log: slog.Default(), AuditRetention: 365 * 24 * time.Hour, TestRunRetention: 90 * 24 * time.Hour}
	admin := invite(t, f.env, f.c, "retention-reviewer@example.test", "admin")
	ep, source := f.endpoint(map[string]any{"name": "Short retention"})
	const marker = "replay-source-private-marker"
	_, first := send(t, source, `{"private":"`+marker+`"}`, nil)
	_, late := send(t, source, `{"delay":"`+marker+`"}`, nil)
	_, janitorOnly := send(t, source, `{"janitor":"`+marker+`"}`, nil)
	agedFirst, agedLate := ids.FromTime(time.Now().Add(-25*time.Hour)), ids.FromTime(time.Now().Add(-25*time.Hour+time.Second))
	sqlExec(f, "UPDATE events SET id=$1 WHERE id=$2", agedFirst, first)
	sqlExec(f, "UPDATE events SET id=$1 WHERE id=$2", agedLate, late)
	agedJanitor := ids.FromTime(time.Now().Add(-25*time.Hour + 2*time.Second))
	sqlExec(f, "UPDATE events SET id=$1 WHERE id=$2", agedJanitor, janitorOnly)
	first, late, janitorOnly = agedFirst, agedLate, agedJanitor
	got := make(chan string, 4)
	_, dest := verifiedPublishingDestination(t, f, "Ambiguous receiver", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- string(body)
		w.WriteHeader(503)
	})
	body := api.ReplayInput{EventIDs: []string{first, late, janitorOnly}, DestinationID: dest, Sequence: &api.ReplaySequence{}}
	actor := approveSequence(t, f, admin, f.c, "user", accountID(f), "past-replay-ttl", body)
	id := actor.Post("/replays", body).Want(201).Str("id")
	worker := automationWorker(t, f, delivery.Config{})
	select {
	case <-got:
	case <-time.After(8 * time.Second):
		t.Fatalf("no ambiguous send: %+v", sequenceRows(f, id))
	}
	testutil.Eventually(t, 5*time.Second, "first item is held", func() bool { return sequenceRows(f, id)[0].Status == "held" })
	worker.Stop()
	// Age the existing start across its response TTL and move the source IDs
	// across event retention without inserting a replacement operation.
	sqlExec(f, `UPDATE idempotency_keys SET finished_at=now()-interval '25 hours',created_at=now()-interval '25 hours' WHERE replay_id=$1`, id)
	sqlExec(f, `UPDATE sequence_replay_items SET expires_at=now()-interval '1 second' WHERE replay_id=$1`, id)
	sqlExec(f, `UPDATE events SET received_at=now()-interval '25 hours' WHERE id=ANY($1::uuid[])`, []string{first, late, janitorOnly})
	sqlExec(f, `UPDATE endpoints SET retention_days=1 WHERE id=$1`, ep)
	f.c.Get("/events/" + first + "/context").Want(404)
	// Real cleanup and an explicit deletion race against each other, using the
	// same locks the worker uses to hold a send.
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := janitor.Once(t.Context()); err != nil {
			t.Errorf("janitor pass: %v", err)
		}
	})
	wg.Go(func() {
		if _, _, _, err := f.env.App.Store.DeleteEvents(t.Context(), f.c.Workspace, []string{first, late}); err != nil {
			t.Errorf("concurrent deletion: %v", err)
		}
	})
	wg.Wait()
	rows := sequenceRows(f, id)
	if rows[0].Status != "held" || rows[0].TransmissionID == nil || rows[1].Status != "evidence_unavailable" || rows[2].Status != "evidence_unavailable" ||
		countRows(f, "SELECT count(*) FROM events WHERE id=$1", janitorOnly) != 0 || countRows(f, `SELECT count(*) FROM idempotency_keys WHERE replay_id=$1 AND response IS NULL`, id) != 1 {
		t.Fatalf("retention changed held identity or delayed outcome: %+v", rows)
	}
	retry := *f.c
	retry.Headers = map[string]string{"Idempotency-Key": "past-replay-ttl"}
	retry.Post("/replays", body).Want(409)
	f.c.Get("/events/" + first).Want(404)
	f.c.Get("/events/" + first + "/context").Want(404)
	f.c.Get("/deliveries/" + rows[0].DeliveryID).Want(404)
	exp := f.c.Get("/export?type=events").Want(200)
	timeline := f.c.Get("/replays/" + id + "/sequence").Want(200)
	for _, raw := range [][]byte{exp.Raw, timeline.Raw} {
		if bytes.Contains(raw, []byte(marker)) || bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString([]byte(`{"private":"`+marker+`"}`)))) {
			t.Fatal("expired evidence was disclosed")
		}
	}
	f.c.Post("/replays/"+id+"/sequence/"+rows[0].DeliveryID+"/settle", map[string]string{
		"transmission_id": *rows[0].TransmissionID, "disposition": "evidence_unavailable",
	}).Want(200)
	if err := janitor.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	retry.Post("/replays", body).Want(409)
	automationWorker(t, f, delivery.Config{})
	select {
	case <-got:
		t.Fatal("housekeeping caused a second send")
	case <-time.After(400 * time.Millisecond):
	}
	if countRows(f, "SELECT count(*) FROM replays") != 1 {
		t.Fatal("the original start was replaced")
	}
}

func TestBulkRecoveryAtomicAndNoRepeatedTransmission(t *testing.T) {
	f := automationAPI(t)
	_, source := f.endpoint(nil)
	ep := f.c.Get("/endpoints").Want(200).Items()[0]["id"].(string)
	_, dest := verifiedPublishingDestination(t, f, "Recovery target", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(204)
	})
	f.route(ep, []string{dest}, nil)
	for range 2 {
		send(t, source, `{"recover":true}`, nil)
	}
	rows := f.deliveries("")
	if len(rows) != 2 {
		t.Fatalf("expected two unsent deliveries, got %d", len(rows))
	}
	idsToRecover := []string{rows[0]["id"].(string), rows[1]["id"].(string)}
	sqlExec(f, "UPDATE deliveries SET status='dead',completed_at=now() WHERE id=ANY($1::uuid[])", idsToRecover)
	f.c.Post("/deliveries/recover", map[string]any{"delivery_ids": []string{idsToRecover[0], ids.New()}}).Want(404)
	if countRows(f, "SELECT count(*) FROM deliveries WHERE status='dead'") != 2 {
		t.Fatal("partial recovery committed")
	}
	f.c.Post("/deliveries/recover", map[string]any{"delivery_ids": idsToRecover}).Want(200)
	worker := automationWorker(t, f, delivery.Config{})
	f.waitDeliveries("", "succeeded", 2, 8*time.Second)
	worker.Stop()
	sqlExec(f, "UPDATE deliveries SET status='dead' WHERE id=ANY($1::uuid[])", idsToRecover)
	f.c.Post("/deliveries/recover", map[string]any{"delivery_ids": idsToRecover}).Want(409)
	if countRows(f, "SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL") != 2 {
		t.Fatal("bulk recovery reserved a repeated transmission")
	}
}

func TestSequenceReplayLostSettlementHoldsOnRestart(t *testing.T) {
	f := automationAPI(t)
	admin := invite(t, f.env, f.c, "restart-reviewer@example.test", "admin")
	_, source := f.endpoint(nil)
	_, event := send(t, source, `{"unsafe":"save"}`, nil)
	_, got := automationSink(t, f, nil)
	dest := f.c.Get("/destinations").Want(200).Items()[0]["id"].(string)
	body := api.ReplayInput{EventIDs: []string{event}, DestinationID: dest, Sequence: &api.ReplaySequence{}}
	actor := approveSequence(t, f, admin, f.c, "user", accountID(f), "before-worker-restart", body)
	id := actor.Post("/replays", body).Want(201).Str("id")
	lost := make(chan struct{}, 1)
	armed := make(chan struct{})
	w := automationWorker(t, f, delivery.Config{AfterAutomationReservation: func(_ context.Context, _ *store.ClaimedDelivery) { <-armed }})
	w.App.Engine.CrashBeforeRecord = func(c *store.ClaimedDelivery) bool {
		if c.Sequence {
			lost <- struct{}{}
			return true
		}
		return false
	}
	close(armed)
	mustReceive(t, got)
	select {
	case <-lost:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not reach the lost-settlement boundary")
	}
	w.Stop()
	row := sequenceRows(f, id)[0]
	sqlExec(f, "UPDATE deliveries SET lease_expires_at=now()-interval '1 second' WHERE id=$1", row.DeliveryID)
	automationWorker(t, f, delivery.Config{})
	testutil.Eventually(t, 6*time.Second, "lost settlement becomes held", func() bool { return sequenceRows(f, id)[0].Status == "held" })
	if countRows(f, "SELECT count(*) FROM delivery_attempts WHERE delivery_id=$1 AND transmission_reserved_at IS NOT NULL", row.DeliveryID) != 1 {
		t.Fatal("worker replayed the reserved physical transmission")
	}
	select {
	case <-got:
		t.Fatal("receiver received the unsafe request twice")
	default:
	}
}

func TestReplayRetentionHidesPhysicalSourceAndBatchReads(t *testing.T) {
	f := automationAPI(t)
	admin := invite(t, f.env, f.c, "retained-source-reviewer@example.test", "admin")
	ep, source := f.endpoint(nil)
	_, dst := verifiedPublishingDestination(t, f, "Retention source receiver", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	f.route(ep, []string{dst}, nil)
	const marker = "expired-comparison-private-marker"
	_, event := send(t, source, `{"marker":"`+marker+`"}`, nil)
	_, independent := f.endpoint(nil)
	_, visible := send(t, independent, `{"control":true}`, nil)
	body := api.ReplayInput{EventIDs: []string{event}, DestinationID: dst, Sequence: &api.ReplaySequence{StartDelaySeconds: 60}}
	actor := approveSequence(t, f, admin, f.c, "user", accountID(f), "physical-source-retention", body)
	id := actor.Post("/replays", body).Want(201).Str("id")
	page := f.c.Get("/events?limit=100").Want(200).Items()
	var idsForBatch []string
	for _, row := range page {
		idsForBatch = append(idsForBatch, row["id"].(string))
	}
	if len(idsForBatch) != 2 {
		t.Fatalf("unexpected export batch before expiry: %d", len(idsForBatch))
	}
	f.c.Get("/events/" + event + "/compare/" + visible).Want(200)

	for _, scenario := range []string{"pinned retention", "shortened current retention"} {
		t.Run(scenario, func(t *testing.T) {
			if scenario == "pinned retention" {
				sqlExec(f, `UPDATE sequence_replay_items SET expires_at=now()-interval '1 second' WHERE replay_id=$1`, id)
			} else {
				sqlExec(f, `UPDATE sequence_replay_items SET expires_at=now()+interval '30 days' WHERE replay_id=$1`, id)
				sqlExec(f, `UPDATE endpoints SET retention_days=1 WHERE id=$1`, ep)
				sqlExec(f, `UPDATE events SET received_at=now()-interval '2 days' WHERE id=$1`, event)
			}
			if countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1 AND trigger='route' AND status='pending'`, event) != 1 ||
				countRows(f, `SELECT count(*) FROM events WHERE id=$1`, event) != 1 {
				t.Fatal("retention regression requires a physically retained source and unrelated pending delivery")
			}
			rows, err := f.env.App.Store.GetEvents(t.Context(), f.c.Workspace, idsForBatch)
			if err != nil || len(rows) != 1 || rows[0].ID != visible {
				t.Fatalf("bulk read of pre-expiry IDs returned %d rows, err=%v", len(rows), err)
			}
			f.c.Get("/events/" + event).Want(404)
			f.c.Get("/events/" + event + "/context").Want(404)
			f.c.Get("/events/" + event + "/compare/" + visible).Want(404)
			f.c.Get("/events/" + visible + "/compare/" + event).Want(404)
			raw := f.c.Get("/export?type=events").Want(200).Raw
			if bytes.Contains(raw, []byte(event)) || bytes.Contains(raw, []byte(marker)) ||
				bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString([]byte(`{"marker":"`+marker+`"}`)))) ||
				!bytes.Contains(raw, []byte(visible)) || !bytes.Contains(raw, []byte(`"complete":true`)) {
				t.Fatal("export returned expired evidence or lost the visible control")
			}
		})
	}
}

func TestReplayRetentionExtensionCannotRestoreEvidence(t *testing.T) {
	for _, scope := range []string{"endpoint", "workspace"} {
		t.Run(scope, func(t *testing.T) {
			f := automationAPI(t)
			admin := invite(t, f.env, f.c, "retention-extension-reviewer@example.test", "admin")
			ep, source := f.endpoint(nil)
			pending, _ := automationSink(t, f, nil)
			f.route(ep, []string{pending}, nil)
			const marker = "never-restore-expired-sequence-evidence"
			payload := `{"private":"` + marker + `"}`
			_, event := send(t, source, payload, nil)
			f.c.Patch("/destinations/"+pending, map[string]bool{"paused": true}).Want(200)
			sqlExec(f, `UPDATE events SET received_at=now()-interval '2 days' WHERE id=$1`, event)
			_, independent := f.endpoint(nil)
			_, control := send(t, independent, `{"control":true}`, nil)
			_, dst := verifiedPublishingDestination(t, f, "Ambiguous replay receiver", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(503)
				_, _ = io.WriteString(w, payload)
			})
			body := api.ReplayInput{EventIDs: []string{event}, DestinationID: dst, Sequence: &api.ReplaySequence{}}
			actor := approveSequence(t, f, admin, f.c, "user", accountID(f), "retention-extension", body)
			id := actor.Post("/replays", body).Want(201).Str("id")
			worker := automationWorker(t, f, delivery.Config{})
			testutil.Eventually(t, 5*time.Second, "ambiguous replay with a durable receipt", func() bool {
				return sequenceRows(f, id)[0].Status == "held"
			})
			worker.Stop()
			before := sequenceRows(f, id)[0]
			if before.TransmissionID == nil {
				t.Fatal("missing transmission identity before retention edit")
			}
			path := "/endpoints/" + ep
			if scope == "workspace" {
				path = "/workspace"
			}
			f.c.Get("/events/" + event + "/compare/" + control).Want(200)
			f.c.Patch(path, map[string]int{"retention_days": 1}).Want(200)
			f.c.Get("/events/" + event).Want(404)
			f.c.Patch(path, map[string]int{"retention_days": 30}).Want(200)
			if countRows(f, `SELECT count(*) FROM events WHERE id=$1`, event) != 1 ||
				countRows(f, `SELECT count(*) FROM deliveries WHERE event_id=$1 AND trigger='route' AND status='pending'`, event) != 1 {
				t.Fatal("expected a physically retained source and unrelated pending delivery")
			}
			f.c.Get("/events/" + event).Want(404)
			f.c.Get("/events/" + event + "/context").Want(404)
			f.c.Get("/events/" + event + "/compare/" + control).Want(404)
			deliveryPath := "/deliveries/" + before.DeliveryID
			var detail api.DeliveryDetail
			f.c.Get(deliveryPath).Want(200).JSON(&detail)
			if len(detail.Attempts) != 0 || detail.LastStatusCode != nil {
				t.Fatal("extended retention restored expired delivery attempt evidence")
			}
			f.c.Get(deliveryPath + "/attempts/" + *before.TransmissionID + "/receiver").Want(404)
			diagnostic, err := f.env.App.Store.RecentAttemptEvidence(t.Context(), f.c.Workspace, before.DeliveryID, 5, true)
			if err != nil || len(diagnostic) != 0 {
				t.Fatalf("extended retention restored expired diagnostic evidence: %v", err)
			}
			export := f.c.Get("/export?type=events").Want(200).Raw
			timeline := f.c.Get("/replays/" + id + "/sequence").Want(200).Raw
			if bytes.Contains(export, []byte(event)) || !bytes.Contains(export, []byte(control)) {
				t.Fatal("export did not preserve the capture visibility boundary")
			}
			for _, raw := range [][]byte{export, timeline} {
				if bytes.Contains(raw, []byte(marker)) || bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString([]byte(payload)))) {
					t.Fatal("extended retention disclosed expired evidence")
				}
			}
			after := sequenceRows(f, id)[0]
			if after.Status != "held" || after.TransmissionID == nil || *before.TransmissionID != *after.TransmissionID {
				t.Fatalf("retention edit lost the held transmission receipt: %+v", after)
			}
		})
	}
}

// Run the real engine with a trace that pauses transport after the guard
// acquires its locks and TCP setup has completed.
func startSequenceAtConnection(t *testing.T, f *fixture) (<-chan struct{}, func()) {
	t.Helper()
	arrived, proceed := make(chan struct{}), make(chan struct{})
	var release sync.Once
	resume := func() { release.Do(func() { close(proceed) }) }
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) {
		close(arrived)
		select {
		case <-proceed:
		case <-t.Context().Done():
		}
	}}
	ctx, cancel := context.WithCancel(httptrace.WithClientTrace(t.Context(), trace))
	engine := delivery.NewEngine(delivery.Config{WorkerID: "sequence-connection-guard", Concurrency: 1, PollInterval: 25 * time.Millisecond},
		f.env.App.Store, f.env.App.Outbound, slog.Default())
	done := make(chan error, 1)
	go func() { done <- engine.Run(ctx) }()
	t.Cleanup(func() {
		resume()
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return arrived, resume
}

func TestSequenceReplayDeadlineDuringConnectionSetup(t *testing.T) {
	f := automationAPI(t)
	admin := invite(t, f.env, f.c, "wire-expiry-reviewer@example.test", "admin")
	_, src := f.endpoint(nil)
	_, event := send(t, src, `{"confidential":"deadline"}`, nil)
	dst, got := automationSink(t, f, nil)
	body := api.ReplayInput{EventIDs: []string{event}, DestinationID: dst, Sequence: &api.ReplaySequence{}}
	replay := approveSequence(t, f, admin, f.c, "user", accountID(f), "wire-expiry", body).Post("/replays", body).Want(201).Str("id")
	item := sequenceRows(f, replay)[0]
	var deadline time.Time
	if err := f.env.App.Pool.QueryRow(t.Context(), `UPDATE execution_approvals ap SET expires_at=clock_timestamp()+interval '3 seconds'
		FROM deliveries d WHERE (ap.workspace_id,ap.id)=(d.workspace_id,d.execution_approval) AND d.id=$1 RETURNING ap.expires_at`, item.DeliveryID).Scan(&deadline); err != nil {
		t.Fatal(err)
	}
	arrived, resume := startSequenceAtConnection(t, f)
	select {
	case <-arrived:
	case <-time.After(2 * time.Second):
		t.Fatal("connection did not reach the guarded boundary before approval expired")
	}
	time.Sleep(time.Until(deadline) + 50*time.Millisecond)
	resume()
	testutil.Eventually(t, 6*time.Second, "expired connection attempt settled", func() bool {
		return sequenceRows(f, replay)[0].Status == "held"
	})
	select {
	case <-got:
		t.Fatal("receiver saw HTTP bytes after approval expiry")
	default:
	}
}

func TestSequenceReplayRequesterLockedThroughGuardedWrite(t *testing.T) {
	f := automationAPI(t)
	admin := invite(t, f.env, f.c, "wire-lock-reviewer@example.test", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "Guarded requester", "scopes": []string{"*"}}).Want(201)
	_, src := f.endpoint(nil)
	_, event := send(t, src, `{"guard":"live"}`, nil)
	dst, got := automationSink(t, f, nil)
	body := api.ReplayInput{EventIDs: []string{event}, DestinationID: dst, Sequence: &api.ReplaySequence{}}
	actor := f.c.WithToken(token.Str("secret"))
	replay := approveSequence(t, f, admin, actor, "token", token.Str("id"), "wire-actor-lock", body).Post("/replays", body).Want(201).Str("id")
	arrived, resume := startSequenceAtConnection(t, f)
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("guard did not reach the receiver connection")
	}
	var tokenID string
	err := f.env.App.Pool.QueryRow(t.Context(), `SELECT id FROM api_tokens WHERE id=$1 FOR NO KEY UPDATE NOWAIT`, token.Str("id")).Scan(&tokenID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("guard does not hold the requester token against revocation: %v", err)
	}
	revoked := make(chan error, 1)
	revokeID := token.Str("id")
	go func() { revoked <- f.env.App.Store.RevokeToken(t.Context(), f.c.Workspace, revokeID) }()
	testutil.Eventually(t, 3*time.Second, "revocation waits for the guarded write", func() bool {
		return countRows(f, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
			AND cardinality(pg_blocking_pids(pid))>0 AND query LIKE 'UPDATE api_tokens SET revoked_at%'`) > 0
	})
	resume()
	mustReceive(t, got)
	select {
	case err := <-revoked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("revocation did not finish after the guarded write")
	}
	testutil.Eventually(t, 5*time.Second, "admitted write settled", func() bool { return sequenceRows(f, replay)[0].Status == "succeeded" })
	select {
	case <-got:
		t.Fatal("duplicate physical request")
	default:
	}
}
