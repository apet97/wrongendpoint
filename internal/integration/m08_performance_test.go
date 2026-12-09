package integration

import (
	"math"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func grantPerformance(f *fixture, dest, method string, rate, concurrency int) {
	f.t.Helper()
	f.c.Do("PUT", "/performance/grants/"+dest, api.PerformanceGrantInput{
		Enabled: true, Method: method, MaxRate: rate, MaxConcurrency: concurrency, MaxTransmissions: 200,
	}).Want(200)
}

func performanceInput(dest string, stages ...api.PerformanceStage) api.PerformanceProfileInput {
	return api.PerformanceProfileInput{Name: "Orders workload", DestinationID: dest, Stages: stages, P99LimitMs: 1000}
}

func profileFrom(f *fixture, input api.PerformanceProfileInput) api.PerformanceProfile {
	f.t.Helper()
	var profile api.PerformanceProfile
	f.c.Post("/performance/profiles", input).Want(201).JSON(&profile)
	return profile
}

func startPerformance(f *fixture, profile api.PerformanceProfile, key string) string {
	f.t.Helper()
	client := *f.c
	client.Headers = map[string]string{"Idempotency-Key": key}
	return client.Post("/performance/profiles/"+profile.ID+"/runs", map[string]int64{"revision": profile.Revision}).Want(202).Str("id")
}

func settledPerformance(f *fixture, id string, timeout time.Duration) api.PerformanceRun {
	f.t.Helper()
	var run api.PerformanceRun
	testutil.Eventually(f.t, timeout, "performance run settles", func() bool {
		f.c.Get("/performance/runs/" + id).Want(200).JSON(&run)
		return run.CompletedAt != nil
	})
	return run
}

func TestPerformanceProfileRevisionsHonorStages(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var mu sync.Mutex
	var visits []time.Time
	d, _ := verifiedFixtureReceiver(t, f, "/load", map[string]any{"max_concurrency": 8, "timeout_ms": 1000}, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		visits = append(visits, time.Now())
		mu.Unlock()
		w.WriteHeader(204)
	})
	grantPerformance(f, d, "POST", 12, 4)
	input := performanceInput(d, api.PerformanceStage{Kind: "ramp", Rate: 4, Seconds: 2, Concurrency: 2}, api.PerformanceStage{Kind: "steady", Rate: 4, Seconds: 2, Concurrency: 2})
	a := profileFrom(f, input)
	// The scheduler polls at 10 ms with up to a 500 ms admission window.
	// The receiver can accept far more than either rate. One boundary
	// arrival may slip into the following one-second bin.
	assertWire := func(run api.PerformanceRun, offset, steady int) int {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		seen := visits[offset:]
		bins := [4]int{}
		for _, at := range seen {
			delta := at.Sub(run.StartsAt)
			if delta < 0 || delta >= 4*time.Second+50*time.Millisecond {
				t.Fatalf("outside pinned stage windows: %s", delta)
			}
			bins[min(3, int(delta/time.Second))]++
		}
		if len(seen) != 4+steady*2 || bins[0] > 2 || bins[1] < 2 || bins[2] < steady-1 || bins[2] > steady+1 ||
			bins[3] < steady-1 || bins[3] > steady+1 || bins[2]+bins[3] < 2*steady-1 {
			t.Fatalf("fixture arrivals by 1s bin %v, expected ramp then %d/s, run counts %+v", bins, steady, run.Counts)
		}
		n := len(seen)
		if run.Verdict != "pass" || run.Counts != (api.PerformanceCounts{Offered: n, Admitted: n, Started: n, Terminal: n, Permits: n, Dispatches: n, PhysicalSends: n}) || run.All.Count != n || run.Success.Count != n ||
			math.Abs(run.Throughput-float64(n)/4) > 0.25 {
			t.Fatalf("receiver and run do not reconcile: %d visits with %+v, verdict %s, throughput %.3f", n, run.Counts, run.Verdict, run.Throughput)
		}
		return len(visits)
	}
	var reloaded api.PerformanceProfile
	f.c.Get("/performance/profiles/" + a.ID).Want(200).JSON(&reloaded)
	if reloaded.Revision != 1 || !slices.Equal(reloaded.Stages, input.Stages) {
		t.Fatal("revision A was not saved")
	}
	aID := startPerformance(f, a, "performance-a")
	// Save B while A still owns its active run and scheduled samples.
	input.Stages[1].Rate = 8
	var b api.PerformanceProfile
	f.c.Do("PUT", "/performance/profiles/"+a.ID+"?revision=1", input).Want(200).JSON(&b)
	f.c.Get("/performance/profiles/" + a.ID).Want(200).JSON(&reloaded)
	if b.Revision != 2 || reloaded.Revision != 2 || !slices.Equal(reloaded.Stages, input.Stages) {
		t.Fatal("revision B was not saved")
	}
	runA := settledPerformance(f, aID, 8*time.Second)
	offset := assertWire(runA, 0, 4)
	bID := startPerformance(f, b, "performance-b")
	runB := settledPerformance(f, bID, 8*time.Second)
	assertWire(runB, offset, 8)
	f.c.Get("/performance/runs/" + aID).Want(200).JSON(&runA)
	f.c.Get("/performance/runs/" + bID).Want(200).JSON(&runB)
	if runA.Profile.Revision != 1 || runA.Profile.Stages[1].Rate != 4 || runB.Profile.Revision != 2 ||
		runB.Profile.Stages[1].Rate != 8 || runA.Profile.DestinationID != runB.Profile.DestinationID || runA.Profile.GrantRevision != runB.Profile.GrantRevision {
		t.Fatal("run history did not pin the resolved workload")
	}
	if comparison := f.c.Get("/performance/runs/" + bID + "/comparison?baseline=" + aID).Want(200).Str("verdict"); comparison != "different_workloads" {
		t.Fatal(comparison)
	}
	if startPerformance(f, a, "performance-a") != aID {
		t.Fatal("idempotent start was duplicated")
	}
}

func TestPerformanceAuthorityEnforcesProofLoadGrantAndAudit(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var visits atomic.Int32
	d, server := verifiedFixtureReceiver(t, f, "/load", map[string]any{"timeout_ms": 1000}, func(w http.ResponseWriter, _ *http.Request) { visits.Add(1); w.WriteHeader(204) })
	input := performanceInput(d, api.PerformanceStage{Kind: "steady", Rate: 4, Seconds: 2, Concurrency: 2})
	f.c.Post("/performance/profiles", input).Want(409)
	unproven := f.destination("Unproven", server.URL+"/different", map[string]any{"timeout_ms": 1000})
	grant := api.PerformanceGrantInput{Enabled: true, Method: "POST", MaxRate: 6, MaxConcurrency: 2, MaxTransmissions: 40}
	f.c.Do("PUT", "/performance/grants/"+unproven, grant).Want(409)
	grantPerformance(f, d, "POST", 6, 2)
	over := input
	over.Stages = []api.PerformanceStage{{Kind: "steady", Rate: 7, Seconds: 2, Concurrency: 2}}
	f.c.Post("/performance/profiles", over).Want(422)
	profile := profileFrom(f, input)
	sender := f.c.WithToken(proxyToken(f, "tests:write", "destinations:write", "performance:read", "destinations:read"))
	sender.Headers = map[string]string{"Idempotency-Key": "denied-load"}
	path := "/performance/profiles/" + profile.ID + "/runs"
	sender.Post(path, map[string]int64{"revision": 1}).Want(403)
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT require_load_audit CHECK (action<>'performance.start') NOT VALID`)
	client := *f.c
	client.Headers = map[string]string{"Idempotency-Key": "audit-denied"}
	client.Post(path, map[string]int64{"revision": 1}).Want(503)
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT require_load_audit`)
	grant.Enabled = false
	f.c.Do("PUT", "/performance/grants/"+d, grant).Want(200)
	client.Post(path, map[string]int64{"revision": 1}).Want(409)
	if n := countRows(f, "SELECT count(*) FROM performance_runs"); n != 0 || visits.Load() != 0 {
		t.Fatalf("denied operations produced %d runs and %d receiver effects", n, visits.Load())
	}
}

func TestPerformanceWireBudgetDoesNotRepeatUnsafeSend(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var visits atomic.Int32
	d, _ := verifiedFixtureReceiver(t, f, "/unsafe", map[string]any{"timeout_ms": 350, "max_concurrency": 4}, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Error("profile sent unexpected method")
		}
		n := visits.Add(1)
		if n == 2 {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		w.WriteHeader(204)
	})
	grantPerformance(f, d, "POST", 4, 4)
	profile := profileFrom(f, performanceInput(d, api.PerformanceStage{Kind: "steady", Rate: 4, Seconds: 1, Concurrency: 2}))
	run := settledPerformance(f, startPerformance(f, profile, ids.New()), 5*time.Second)
	if n := int(visits.Load()); n != 4 || run.Counts.PhysicalSends != n || run.Counts.Permits != n || run.Success.Count != 3 || run.All.Count != 4 {
		t.Fatalf("unsafe receiver saw %d, samples %+v", n, run)
	}
	if n := countRows(f, `SELECT count(*) FROM delivery_attempts a JOIN deliveries d ON d.id=a.delivery_id
		WHERE d.synchronous_action='performance.run' AND a.transmission_reserved_at IS NOT NULL`); n != 4 {
		t.Fatalf("permits: %d", n)
	}
	if n := countRows(f, `SELECT count(*) FROM deliveries WHERE synchronous_action='performance.run' AND status='held'`); n != 1 {
		t.Fatalf("unsafe ambiguity holds: %d", n)
	}
	// Age the report and successful attempts without moving the time of the
	// unresolved write. Housekeeping must preserve the aggregate start key.
	sqlExec(f, `UPDATE performance_runs SET completed_at=now()-interval '15 days' WHERE id=$1`, run.ID)
	sqlExec(f, `UPDATE deliveries SET completed_at=now()-interval '15 days'
		WHERE synchronous_action='performance.run' AND status='succeeded'`)
	clean := func() {
		if _, err := f.env.App.Store.Housekeeping(t.Context(), time.Hour, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	clean()
	f.c.Get("/performance/runs/" + run.ID).Want(200)
	sqlExec(f, `UPDATE deliveries SET status='dead',completed_at=now() WHERE synchronous_action='performance.run' AND status='held'`)
	clean()
	f.c.Get("/performance/runs/" + run.ID).Want(200)
	sqlExec(f, `UPDATE deliveries SET completed_at=now()-interval '15 days' WHERE synchronous_action='performance.run'`)
	clean()
	f.c.Get("/performance/runs/" + run.ID).Want(404)
}

func TestPerformancePercentilePopulationAndTailThreshold(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var visits atomic.Int32
	var slow atomic.Bool
	d, _ := verifiedFixtureReceiver(t, f, "/percentiles", map[string]any{"timeout_ms": 300, "max_concurrency": 10}, func(w http.ResponseWriter, _ *http.Request) {
		n := visits.Add(1)
		switch n {
		case 2:
			w.WriteHeader(503)
			return
		case 3:
			w.WriteHeader(422)
			return
		case 4:
			time.Sleep(450 * time.Millisecond)
			w.WriteHeader(204)
			return
		}
		delay := 12 * time.Millisecond
		if slow.Load() && n%12 == 0 {
			delay = 180 * time.Millisecond
		}
		time.Sleep(delay)
		w.WriteHeader(204)
	})
	grantPerformance(f, d, "GET", 24, 8)
	in := performanceInput(d, api.PerformanceStage{Kind: "steady", Rate: 12, Seconds: 2, Concurrency: 6})
	in.Retry503, in.P99LimitMs = true, 110
	profile := profileFrom(f, in)
	base := settledPerformance(f, startPerformance(f, profile, ids.New()), 6*time.Second)
	// This run contains a deliberate retry with a 150ms backoff, so the
	// threshold must fail even before the separate shifted-tail cohort.
	if base.Verdict != "fail" || base.Counts.PhysicalSends != 25 || base.All.Count != 24 || base.Success.Count != 22 {
		t.Fatalf("unexpected percentile population: %+v", base.Counts)
	}
	checkPercentileSamples(t, base)
	if !slices.ContainsFunc(base.Samples, func(row api.PerformanceSample) bool {
		return row.Outcome == "timeout" && row.DurationUs != nil && *row.DurationUs >= 290_000
	}) {
		t.Fatal("measured timeout was missing from the terminal population")
	}
	var retried bool
	for _, sample := range base.Samples {
		if sample.PhysicalSends == 2 {
			retried = true
			if sample.DurationUs == nil || *sample.DurationUs < 150_000 || sample.Outcome != "succeeded" {
				t.Fatalf("retry omitted backoff or outcome: %+v", sample)
			}
		}
	}
	if !retried {
		t.Fatal("no logical retry sample")
	}
	clean := settledPerformance(f, startPerformance(f, profile, ids.New()), 6*time.Second)
	slow.Store(true)
	tail := settledPerformance(f, startPerformance(f, profile, ids.New()), 6*time.Second)
	checkPercentileSamples(t, tail)
	if clean.Verdict != "pass" || tail.Verdict != "fail" || math.Abs(*clean.All.P50Ms-*tail.All.P50Ms) > 35 || *tail.All.P99Ms < 150 {
		t.Fatalf("tail cohort center/threshold did not reconcile: %+v %+v", clean.All, tail.All)
	}
	comparison := f.c.Get("/performance/runs/" + tail.ID + "/comparison?baseline=" + clean.ID).Want(200)
	if comparison.Str("verdict") != "threshold_regression" {
		t.Fatal(comparison.Str("verdict"))
	}
}

func checkPercentileSamples(t *testing.T, run api.PerformanceRun) {
	t.Helper()
	for _, onlySuccessful := range []bool{false, true} {
		var times []int64
		for _, row := range run.Samples {
			if row.StartedAt != nil && row.DurationUs != nil && (!onlySuccessful || row.Outcome == "succeeded") {
				times = append(times, *row.DurationUs)
			}
		}
		slices.Sort(times)
		pop := run.All
		if onlySuccessful {
			pop = run.Success
		}
		if pop.Count != len(times) {
			t.Fatalf("population %+v differs from %d samples", pop, len(times))
		}
		for p, got := range map[float64]*float64{0.5: pop.P50Ms, 0.95: pop.P95Ms, 0.99: pop.P99Ms} {
			if len(times) == 0 {
				if got != nil {
					t.Fatal("empty population has a percentile")
				}
			} else if got == nil || *got != float64(times[int(math.Ceil(p*float64(len(times))))-1])/1000 {
				t.Fatalf("incorrect nearest-rank quantile %.2f for %v", p, times)
			}
		}
	}
}

func TestPerformanceRegressionCancelKeepsSharedCapacity(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var current, peak, hits atomic.Int32
	d, _ := verifiedFixtureReceiver(t, f, "/shared", map[string]any{"timeout_ms": 900, "max_concurrency": 2}, func(w http.ResponseWriter, _ *http.Request) {
		active := current.Add(1)
		for old := peak.Load(); active > old && !peak.CompareAndSwap(old, active); old = peak.Load() {
		}
		defer current.Add(-1)
		hits.Add(1)
		// The receiver may continue after an HTTP cancellation.
		time.Sleep(500 * time.Millisecond)
		w.WriteHeader(204)
	})
	grantPerformance(f, d, "POST", 12, 2)
	p := profileFrom(f, performanceInput(d, api.PerformanceStage{Kind: "steady", Rate: 10, Seconds: 3, Concurrency: 2}))
	runID := startPerformance(f, p, ids.New())
	testutil.Eventually(t, 4*time.Second, "two receiver slots are occupied", func() bool { return current.Load() == 2 })
	f.c.Post("/performance/runs/"+runID+"/cancel", nil).Want(204)
	// A separately configured proxy producer shares the same constrained
	// destination and cannot bypass leases left by cancelled requests.
	route := createProxy(f, api.ProxySettings{DestinationID: d})
	token := proxyToken(f, "proxy:forward")
	for range 2 {
		resp, _ := raw(t, "POST", route.Str("url"), nil, proxyHeaders(token, ids.New()))
		if resp.StatusCode != 429 && resp.StatusCode != 409 && resp.StatusCode != 202 {
			t.Fatal(resp.StatusCode)
		}
	}
	run := settledPerformance(f, runID, 5*time.Second)
	if run.Verdict != "incomplete" || run.Counts.PreStartCancelled == 0 || run.Counts.Started != 2 || run.All.Count != 2 ||
		run.Samples[0].Outcome != "cancelled" || peak.Load() > 2 {
		t.Fatalf("cancel or shared capacity mismatch: peak=%d hits=%d counts=%+v", peak.Load(), hits.Load(), run.Counts)
	}
	checkPercentileSamples(t, run)
	if got := f.c.Get("/performance/runs/" + runID + "/comparison?baseline=" + runID).Want(200).Str("verdict"); got != "incomplete" {
		t.Fatal(got)
	}
}

func TestPerformancePercentilePopulationEmptyOnUnsettledResult(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var visits atomic.Int32
	d, _ := verifiedFixtureReceiver(t, f, "/unknown", map[string]any{"timeout_ms": 500}, func(w http.ResponseWriter, _ *http.Request) {
		visits.Add(1)
		w.WriteHeader(204)
	})
	grantPerformance(f, d, "POST", 2, 2)
	p := profileFrom(f, performanceInput(d, api.PerformanceStage{Kind: "steady", Rate: 1, Seconds: 1, Concurrency: 1}))
	sqlExec(f, `ALTER TABLE performance_samples ADD CONSTRAINT unavailable_sample_result CHECK (duration_us IS NULL) NOT VALID`)
	row := settledPerformance(f, startPerformance(f, p, ids.New()), 5*time.Second)
	checkPercentileSamples(t, row)
	if row.Verdict != "incomplete" || row.Counts.Started != 1 || row.Counts.Unknown != 1 || row.Counts.Terminal != 0 || row.All.Count != 0 || visits.Load() != 1 {
		t.Fatalf("an unavailable result passed or was repeated: %+v", row.Counts)
	}
}
