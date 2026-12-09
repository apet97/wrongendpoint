package integration

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestDirectedReservationIsolatesRootBudgetWait(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	ep, url := f.endpoint(nil)
	dest := f.destination("independent roots", newSink(t).URL, nil)
	f.route(ep, []string{dest}, nil)
	_, blockedEvent := send(t, url, "blocked root", nil)
	_, otherEvent := send(t, url, "unrelated root", nil)
	st := f.env.App.Store
	const worker = "independent-roots"
	ctx := t.Context()
	claims, err := st.ClaimForDestination(ctx, dest, worker, 2, time.Minute)
	if err != nil || len(claims) != 2 {
		t.Fatalf("claim: %v, %d", err, len(claims))
	}
	blocked, other := 0, 1
	if claims[blocked].EventID != blockedEvent {
		blocked, other = other, blocked
	}
	if claims[blocked].EventID != blockedEvent || claims[other].EventID != otherEvent {
		t.Fatal("claims did not match the two independent captures")
	}
	gate, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback(context.WithoutCancel(ctx))
	if _, err := gate.Exec(ctx, `INSERT INTO execution_roots(workspace_id,root_event_id,transmissions,allowance)
		VALUES ($1,$2,1,64)`, f.c.Workspace, blockedEvent); err != nil {
		t.Fatal(err)
	}
	reserve := func(ctx context.Context, i int) error {
		ok, err := st.ReserveDeliveryTransmission(ctx, &claims[i], worker, false)
		if err == nil && !ok {
			return errors.New("valid reservation was denied")
		}
		return err
	}
	done := make(chan error, 1)
	go func() { done <- reserve(ctx, blocked) }()
	testutil.Eventually(t, 5*time.Second, "first reservation waiting on its root", func() bool {
		return countRows(f, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
			AND $1::int=ANY(pg_blocking_pids(pid)) AND query LIKE 'INSERT INTO execution_roots%'`, gate.Conn().PgConn().PID()) == 1
	})
	otherCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := reserve(otherCtx, other); err != nil {
		t.Fatalf("an unrelated root could not reserve during the wait: %v", err)
	}
	if err := gate.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if countRows(f, `SELECT count(transmission_reserved_at) FROM delivery_attempts`) != 2 ||
		countRows(f, `SELECT coalesce(sum(transmissions),0)::int FROM workspace_transmission_budget WHERE workspace_id=$1`, f.c.Workspace) != 2 {
		t.Fatal("each reservation must commit exactly one workspace charge and attempt marker")
	}
	// Pin the charged window across a wall-clock minute rollover.
	sqlExec(f, `UPDATE workspaces SET outbound_per_minute=2 WHERE id=$1`, f.c.Workspace)
	sqlExec(f, `UPDATE workspace_transmission_budget SET minute=minute+interval '1 minute' WHERE workspace_id=$1`, f.c.Workspace)
	_, deniedEvent := send(t, url, "over budget", nil)
	denied, err := st.ClaimForDestination(ctx, dest, worker, 1, time.Minute)
	if err != nil || len(denied) != 1 || denied[0].EventID != deniedEvent {
		t.Fatalf("over-budget claim: %v, %d", err, len(denied))
	}
	if ok, err := st.ReserveDeliveryTransmission(ctx, &denied[0], worker, false); ok || !errors.Is(err, store.ErrTransmissionBudget) {
		t.Fatalf("over-budget reservation: %t, %v", ok, err)
	}
	if countRows(f, `SELECT count(*) FROM execution_roots WHERE root_event_id=$1`, deniedEvent) != 0 ||
		countRows(f, `SELECT count(transmission_reserved_at) FROM delivery_attempts WHERE id=$1`, denied[0].AttemptID) != 0 ||
		countRows(f, `SELECT transmissions FROM workspace_transmission_budget WHERE workspace_id=$1`, f.c.Workspace) != 2 {
		t.Fatal("workspace denial left a committed root charge or attempt marker")
	}
}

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

func TestBudgetStaleReservationLeavesApprovedAllowanceIntact(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	approver := invite(t, f.env, f.c, "stale-reservation@example.org", "admin")
	token := f.c.Post("/tokens", map[string]any{"name": "approved sender", "approval_required": true, "scopes": []string{"events:write"}}).Want(201)
	ep, _ := f.endpoint(nil)
	dest := f.destination("reserved receiver", newSink(t).URL, nil)
	f.route(ep, []string{dest}, nil)
	path := "/endpoints/" + ep + "/send"
	body := api.SendInput{Method: "POST", Body: "one approved transmission"}
	actor := f.c.WithToken(token.Str("secret"))
	actor.Headers = map[string]string{"X-WrongEndpoint-Approval": authorizeAction(t, approver, "token", token.Str("id"), "send-to-endpoint", path, body, 1)}
	event := actor.Post(path, body).Want(200).Str("event_id")
	st := f.env.App.Store
	claims, err := st.ClaimForDestination(t.Context(), dest, "budget-owner", 1, time.Minute)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim: %v, %d", err, len(claims))
	}
	claim := &claims[0]
	sqlExec(f, `UPDATE delivery_attempts SET lease_expires_at=clock_timestamp() WHERE id=$1`, claim.AttemptID)
	if ok, err := st.ReserveDeliveryTransmission(t.Context(), claim, "budget-owner", false); ok || err != nil {
		t.Fatalf("expired attempt reservation: %t, %v", ok, err)
	}
	check := func(wantRemaining, wantSends int) {
		t.Helper()
		if remaining := countRows(f, `SELECT a.remaining FROM execution_approvals a JOIN events e ON e.workspace_id=a.workspace_id AND e.execution_approval=a.id WHERE e.id=$1`, event); remaining != wantRemaining ||
			countRows(f, `SELECT count(*) FROM delivery_attempts WHERE id=$1 AND transmission_reserved_at IS NOT NULL`, claim.AttemptID) != wantSends ||
			countRows(f, `SELECT coalesce(sum(transmissions),0)::int FROM workspace_transmission_budget WHERE workspace_id=$1`, f.c.Workspace) != wantSends {
			t.Fatal("approval allowance, attempt marker, and workspace budget did not settle together")
		}
	}
	check(1, 0)
	// Admit a currently valid attempt, then hold the approval row until the
	// attempt no longer has a full request timeout left.
	ctx := t.Context()
	block, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer block.Rollback(ctx) //nolint:errcheck
	if _, err = block.Exec(ctx, `SELECT 1 FROM execution_approvals a JOIN events e ON (a.workspace_id,a.id)=(e.workspace_id,e.execution_approval)
		WHERE e.id=$1 FOR UPDATE OF a`, event); err != nil {
		t.Fatal(err)
	}
	sqlExec(f, `UPDATE delivery_attempts SET lease_expires_at=clock_timestamp()+make_interval(secs => $2::real/1000+3) WHERE id=$1`,
		claim.AttemptID, claim.Dest.TimeoutMs)
	done := make(chan error, 1)
	go func() {
		ok, err := st.ReserveDeliveryTransmission(ctx, claim, "budget-owner", false)
		if ok && err == nil {
			err = errors.New("the attempt reserved after its dispatch window elapsed")
		}
		done <- err
	}()
	testutil.Eventually(t, 3*time.Second, "reservation waiting on the approved allowance", func() bool {
		return countRows(f, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
			AND $1::int=ANY(pg_blocking_pids(pid)) AND query ILIKE '%UPDATE execution_approvals%'`, block.Conn().PgConn().PID()) == 1
	})
	testutil.Eventually(t, 5*time.Second, "attempt dispatch window elapsed", func() bool {
		return countRows(f, `SELECT count(*) FROM delivery_attempts WHERE id=$1
			AND lease_expires_at<=clock_timestamp()+make_interval(secs => $2::real/1000)`, claim.AttemptID, claim.Dest.TimeoutMs) == 1
	})
	if err = block.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	check(1, 0)
	sqlExec(f, `UPDATE delivery_attempts SET lease_expires_at=$2 WHERE id=$1`, claim.AttemptID, claim.LeaseExpiresAt)
	if ok, err := st.ReserveDeliveryTransmission(t.Context(), claim, "budget-owner", false); !ok || err != nil {
		t.Fatalf("live attempt reservation: %t, %v", ok, err)
	}
	check(0, 1)
	if ok, err := st.ReserveDeliveryTransmission(t.Context(), claim, "budget-owner", false); ok || err != nil {
		t.Fatalf("duplicate attempt reservation: %t, %v", ok, err)
	}
	check(0, 1)
}
