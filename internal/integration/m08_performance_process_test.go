//go:build unix

package integration

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	pgfixture "github.com/apet97/wrongendpoint/internal/testutil/fixture"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const performanceLossBarrier = "performance process reached the fixture boundary"
const performanceLossReady = "performance fixture worker ready"

func TestPerformanceWireBudgetRecoversProcessLossAtDispatchGate(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		name := "before-gate"
		if accepted {
			name = "after-acceptance"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, testutil.Options{HandlerOnly: true})
			pool := f.env.App.Store.Pool
			sqlExec(f, `CREATE TABLE fixture_performance_receiver(accepted boolean)`)
			var visits atomic.Int32
			d, _ := verifiedFixtureReceiver(t, f, "/process-loss", map[string]any{"timeout_ms": 5000}, func(_ http.ResponseWriter, r *http.Request) {
				visits.Add(1)
				if _, err := pool.Exec(t.Context(), `INSERT INTO fixture_performance_receiver VALUES(true)`); err != nil {
					t.Error("fixture could not commit the independent receiver receipt")
				}
				<-r.Context().Done()
			})
			releaseGate := func() {}
			if !accepted {
				// A transaction holding this lock blocks the marker, after the
				// reservation has committed and before any invocation can start.
				lock, err := pool.Begin(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				releaseGate = func() { _ = lock.Rollback(t.Context()) }
				defer releaseGate()
				if _, err := lock.Exec(t.Context(), `SELECT pg_advisory_xact_lock(990669)`); err != nil {
					t.Fatal(err)
				}
				sqlExec(f, `CREATE FUNCTION fixture_performance_gate() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN PERFORM pg_advisory_xact_lock(990669); RETURN NEW; END $$`)
				sqlExec(f, `CREATE TRIGGER fixture_performance_gate BEFORE UPDATE OF dispatches ON performance_samples
					FOR EACH ROW EXECUTE FUNCTION fixture_performance_gate()`)
			}
			grantPerformance(f, d, "POST", 2, 1)
			p := profileFrom(f, performanceInput(d, api.PerformanceStage{Kind: "steady", Rate: 1, Seconds: 1, Concurrency: 1}))
			key := ids.New()
			var runID string
			// Start the production dispatch window once the worker has opened its pool.
			killAutomationChildWhenReady(t, "TestM08PerformanceLossChild", performanceLossBarrier, performanceLossReady, func() {
				runID = startPerformance(f, p, key)
			}, "WE_M08_LOSS_DB="+f.env.DBURL, "WE_M08_LOSS_PROFILE="+p.ID, "WE_M08_LOSS_PHASE="+name)
			releaseGate()

			// Advance the dead worker's sample lease without modifying its
			// dispatch markers, receiver receipts, or physical attempt lease.
			sqlExec(f, `UPDATE performance_samples SET claim_until=clock_timestamp()-interval '1 second' WHERE run_id=$1`, runID)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go f.env.App.Server.RunPerformance(ctx)
			run := settledPerformance(f, runID, 5*time.Second)
			row := run.Samples[0]
			if run.Verdict != "incomplete" || run.All.Count != 0 || row.Permits != 1 || row.StartedAt != nil ||
				row.DurationUs != nil || run.Counts.Started != 0 || run.Counts.PhysicalSends != 0 {
				t.Fatalf("loss fabricated a measured invocation, write, or duration: %+v %+v", row, run.Counts)
			}
			if accepted {
				if row.Dispatches != 1 || row.Outcome != "unknown" || run.Counts.UnknownStarts != 1 ||
					run.Counts.UnknownPhysicalSends != 1 || run.Counts.Unknown != 1 || visits.Load() != 1 {
					t.Fatalf("accepted request lost its indeterminate dispatch evidence: %+v %+v", row, run.Counts)
				}
			} else if row.Dispatches != 0 || row.Outcome != "refused" || run.Counts.Refused != 1 ||
				run.Counts.UnknownStarts != 0 || run.Counts.UnknownPhysicalSends != 0 || run.Counts.Unknown != 0 || visits.Load() != 0 {
				t.Fatalf("a reservation without a gate became an unknown send: %+v %+v", row, run.Counts)
			}
			if again := startPerformance(f, p, key); again != runID {
				t.Fatal("recovery permitted a second logical run")
			}
			if n := countRows(f, `SELECT count(*) FROM deliveries d JOIN delivery_attempts a
				ON (a.workspace_id,a.delivery_id)=(d.workspace_id,d.id)
				WHERE d.synchronous_action='performance.run' AND a.transmission_reserved_at IS NOT NULL`); n != 1 {
				t.Fatalf("recovery reserved %d transmissions", n)
			}
		})
	}
}

func TestM08PerformanceLossChild(t *testing.T) {
	raw := os.Getenv("WE_M08_LOSS_DB")
	if raw == "" {
		t.Skip("performance subprocess only")
	}
	if err := pgfixture.CheckApplicationURL(t.Context(), raw); err != nil {
		t.Fatal("invalid isolated schema")
	}
	env := testutil.Start(t, testutil.Options{DBURL: raw, HandlerOnly: true, Quiet: true})
	go env.App.Server.RunPerformance(t.Context())
	fmt.Println(performanceLossReady)
	const sample = `SELECT FROM performance_samples p JOIN performance_runs r ON (r.workspace_id,r.id)=(p.workspace_id,p.run_id)
		WHERE r.profile_id=$1 AND p.ordinal=1`
	testutil.Eventually(t, 6*time.Second, "worker reached the selected loss boundary", func() bool {
		query := `SELECT EXISTS (` + sample + ` AND permits=1 AND dispatches=0)
			AND EXISTS (SELECT FROM pg_locks WHERE locktype='advisory' AND objid=990669 AND NOT granted)`
		if os.Getenv("WE_M08_LOSS_PHASE") == "after-acceptance" {
			query = `SELECT EXISTS (` + sample + ` AND dispatches=1)
				AND EXISTS (SELECT FROM fixture_performance_receiver WHERE accepted)`
		}
		var hit bool
		err := env.App.Store.Pool.QueryRow(t.Context(), query, os.Getenv("WE_M08_LOSS_PROFILE")).Scan(&hit)
		return err == nil && hit
	})
	fmt.Println(performanceLossBarrier)
	<-t.Context().Done()
}
