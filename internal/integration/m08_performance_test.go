package integration

import (
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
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
			for _, sample := range run.Samples {
				if sample.Outcome != "succeeded" {
					t.Logf("unfulfilled opportunity: %+v", sample)
				}
			}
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
	var firstCohort, slow atomic.Bool
	var retryReplies atomic.Int32
	firstCohort.Store(true)
	d, _ := verifiedFixtureReceiver(t, f, "/percentiles", map[string]any{"timeout_ms": 300, "max_concurrency": 10}, func(w http.ResponseWriter, r *http.Request) {
		identity := r.Header.Get("X-Wrongendpoint-Performance-Request-Id")
		ordinal, err := strconv.Atoi(identity[strings.LastIndexByte(identity, ':')+1:])
		if err != nil || ordinal < 1 || ordinal > 24 {
			t.Error("receiver saw an invalid logical sample identity")
			w.WriteHeader(400)
			return
		}
		if firstCohort.Load() {
			switch ordinal {
			case 2:
				if retryReplies.Add(1) == 1 {
					w.WriteHeader(503)
					return
				}
			case 3:
				w.WriteHeader(422)
				return
			case 4:
				time.Sleep(450 * time.Millisecond)
				w.WriteHeader(204)
				return
			}
		}
		delay := 12 * time.Millisecond
		if slow.Load() && ordinal%12 == 0 {
			delay = 180 * time.Millisecond
		}
		time.Sleep(delay)
		w.WriteHeader(204)
	})
	grantPerformance(f, d, "GET", 24, 8)
	// Keep all 24 measured requests, with capacity for the retry and the
	// slow cohort. The stage timing tests exercise admission at higher rates.
	in := performanceInput(d, api.PerformanceStage{Kind: "steady", Rate: 6, Seconds: 4, Concurrency: 6})
	in.Retry503, in.P99LimitMs = true, 110
	profile := profileFrom(f, in)
	base := settledPerformance(f, startPerformance(f, profile, ids.New()), 6*time.Second)
	firstCohort.Store(false)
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
	var current, peak, hits, flushed atomic.Int32
	release := make(chan struct{})
	defer close(release)
	d, _ := verifiedFixtureReceiver(t, f, "/shared", map[string]any{"timeout_ms": 3000, "max_concurrency": 2}, func(w http.ResponseWriter, r *http.Request) {
		active := current.Add(1)
		for old := peak.Load(); active > old && !peak.CompareAndSwap(old, active); old = peak.Load() {
		}
		defer current.Add(-1)
		hits.Add(1)
		if r.Header.Get("X-Wrongendpoint-Performance-Request-Id") == "" {
			w.WriteHeader(204)
			return
		}
		if _, err := w.Write([]byte("partial response")); err != nil {
			t.Error("receiver could not write its response prefix")
			return
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error("receiver could not flush its response prefix")
			return
		}
		flushed.Add(1)
		// Keep both receivers active until after settlement and the competing
		// producer's attempts, even though the load client's request is gone.
		<-release
	})
	grantPerformance(f, d, "POST", 12, 2)
	p := profileFrom(f, performanceInput(d, api.PerformanceStage{Kind: "steady", Rate: 10, Seconds: 3, Concurrency: 2}))
	route := createProxy(f, api.ProxySettings{DestinationID: d})
	token := proxyToken(f, "proxy:forward")
	runID := startPerformance(f, p, ids.New())
	testutil.Eventually(t, 4*time.Second, "two receivers have flushed partial responses", func() bool { return flushed.Load() == 2 })
	f.c.Post("/performance/runs/"+runID+"/cancel", nil).Want(204)
	run := settledPerformance(f, runID, 5*time.Second)

	// Probe shared capacity after the logical samples have settled, while the
	// receiver handlers are still active.
	for range 2 {
		resp, _ := raw(t, "POST", route.Str("url"), nil, proxyHeaders(token, ids.New()))
		if resp.StatusCode != 429 && resp.StatusCode != 409 && resp.StatusCode != 202 {
			t.Fatal(resp.StatusCode)
		}
	}
	if run.Verdict != "incomplete" || run.Counts.PreStartCancelled == 0 || run.Counts.Started != 2 || run.All.Count != 2 ||
		run.Success.Count != 0 || run.Counts.PhysicalSends != 2 || peak.Load() != 2 || hits.Load() != 2 || current.Load() != 2 {
		t.Fatalf("cancel or shared capacity mismatch: peak=%d hits=%d active=%d counts=%+v", peak.Load(), hits.Load(), current.Load(), run.Counts)
	}
	for _, sample := range run.Samples {
		if sample.StartedAt != nil && (sample.Outcome != "cancelled" || sample.DurationUs == nil) {
			t.Fatalf("partial response lost its measured cancellation: %+v", sample)
		}
	}
	if n := countRows(f, `SELECT count(*) FROM deliveries d JOIN delivery_attempts a
		ON (d.workspace_id,d.id)=(a.workspace_id,a.delivery_id)
		WHERE d.synchronous_action='performance.run' AND d.status='held' AND a.status='lost'
		  AND a.lease_expires_at>clock_timestamp()`); n != 2 {
		t.Fatalf("expected both cancelled sends to retain their attempt leases, got %d", n)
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

func TestPerformanceWireBudgetRetainsTimedOutLoadSlotAcrossRuns(t *testing.T) {
	for _, scenario := range []struct {
		name, response, want string
		timeoutMs            int
	}{
		{name: "timeout", timeoutMs: 120, want: "timeout"},
		{name: "partial timeout", response: "partial response", timeoutMs: 400, want: "timeout"},
		{name: "body limit", response: strings.Repeat("a", 8192), timeoutMs: 400, want: "failed"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newFixture(t, testutil.Options{})
			var inFlight, peak, visits atomic.Int32
			release := make(chan struct{})
			defer close(release)
			d, _ := verifiedFixtureReceiver(t, f, "/retained-load-slot", map[string]any{"timeout_ms": scenario.timeoutMs, "max_concurrency": 8}, func(w http.ResponseWriter, _ *http.Request) {
				n := inFlight.Add(1)
				for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				defer inFlight.Add(-1)
				visits.Add(1)
				if scenario.response != "" {
					_, _ = w.Write([]byte(scenario.response))
					_ = http.NewResponseController(w).Flush()
				}
				// Keep the receiver active after timeout or the local body limit.
				<-release
			})
			grantPerformance(f, d, "POST", 4, 1)
			profile := profileFrom(f, performanceInput(d, api.PerformanceStage{Kind: "steady", Rate: 4, Seconds: 1, Concurrency: 1}))
			a := settledPerformance(f, startPerformance(f, profile, ids.New()), 5*time.Second)
			if a.Counts.Started != 1 || a.Counts.PhysicalSends != 1 || a.All.Count != 1 || a.Success.Count != 0 ||
				a.Samples[0].Outcome != scenario.want || a.Samples[0].DurationUs == nil || inFlight.Load() != 1 {
				t.Fatalf("first run did not retain an incomplete receiver: counts %+v, first sample %+v", a.Counts, a.Samples[0])
			}
			b := settledPerformance(f, startPerformance(f, profile, ids.New()), 5*time.Second)
			if visits.Load() != 1 || peak.Load() != 1 || b.Counts.Permits != 0 || b.Counts.PhysicalSends != 0 {
				t.Fatalf("second run exceeded grant concurrency: visits %d, peak %d, counts %+v", visits.Load(), peak.Load(), b.Counts)
			}
		})
	}
}

func TestPerformanceWireBudgetPacesAfterCompetingProducer(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	occupied, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var visits []time.Time
	d, _ := verifiedFixtureReceiver(t, f, "/paced-load", map[string]any{"timeout_ms": 1200, "max_concurrency": 1}, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Performance-Request-Id") == "" {
			close(occupied)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		} else {
			mu.Lock()
			visits = append(visits, time.Now())
			mu.Unlock()
		}
		w.WriteHeader(204)
	})
	grantPerformance(f, d, "POST", 6, 1)
	p := profileFrom(f, performanceInput(d, api.PerformanceStage{Kind: "steady", Rate: 6, Seconds: 2, Concurrency: 1}))
	proxy := createProxy(f, api.ProxySettings{DestinationID: d})
	header := proxyHeaders(proxyToken(f, "proxy:forward"), ids.New())
	relay := make(chan int, 1)
	go func() {
		response, _ := raw(t, "POST", proxy.Str("url"), nil, header)
		relay <- response.StatusCode
	}()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	select {
	case <-occupied:
	case <-time.After(3 * time.Second):
		t.Fatal("competing producer never occupied the destination")
	}
	id := startPerformance(f, p, ids.New())
	var pending api.PerformanceRun
	f.c.Get("/performance/runs/" + id).Want(200).JSON(&pending)
	// Accumulate at least two due opportunities behind the configured
	// destination cap without waiting past the 500 ms first-send deadline.
	time.Sleep(time.Until(pending.StartsAt.Add(350 * time.Millisecond)))
	close(release)
	// Forward-only callers receive the proxy receipt, not the raw response.
	if status := <-relay; status != 202 {
		t.Fatal(status)
	}
	run := settledPerformance(f, id, 5*time.Second)
	mu.Lock()
	defer mu.Unlock()
	if len(visits) < 7 || run.Counts.PhysicalSends != len(visits) {
		t.Fatalf("insufficient independent receiver observations: %d, %+v", len(visits), run.Counts)
	}
	// The grant allows two immediate sends and replenishes at 6/s.
	// Check every receiver window, allowing 30 ms for local arrival jitter.
	for i, first := range visits {
		for j := i + 2; j < len(visits); j++ {
			delta := visits[j].Sub(first)
			if n, allowance := j-i+1, 2+int((delta+30*time.Millisecond)*6/time.Second); n > allowance {
				t.Fatalf("dispatch burst after competing traffic: %d arrivals in %s, grant allows %d", n, delta, allowance)
			}
		}
	}
}

func TestPerformanceProfilePinsTimeoutAcrossDestinationEdit(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var visits atomic.Int32
	d, _ := verifiedFixtureReceiver(t, f, "/pinned-timeout", map[string]any{"timeout_ms": 800}, func(w http.ResponseWriter, _ *http.Request) {
		visits.Add(1)
		w.WriteHeader(204)
	})
	grantPerformance(f, d, "POST", 4, 2)
	p := profileFrom(f, performanceInput(d, api.PerformanceStage{Kind: "steady", Rate: 2, Seconds: 2, Concurrency: 1}))
	aID := startPerformance(f, p, ids.New())
	testutil.Eventually(t, 3*time.Second, "first request reaches the receiver", func() bool { return visits.Load() == 1 })
	f.c.Patch("/destinations/"+d, map[string]int{"timeout_ms": 1300}).Want(200)
	a := settledPerformance(f, aID, 5*time.Second)
	if a.Profile.DestinationTimeoutMs != 800 || visits.Load() != 1 || a.Counts.Started != 1 {
		t.Fatalf("a destination edit changed the active workload: %+v, visits %d", a, visits.Load())
	}
	b := settledPerformance(f, startPerformance(f, p, ids.New()), 5*time.Second)
	if a.Profile.Revision != b.Profile.Revision || a.Profile.DestinationRevision != b.Profile.DestinationRevision ||
		b.Profile.DestinationTimeoutMs != 1300 || b.Counts.Started != 4 {
		t.Fatalf("the new run did not resolve the updated timeout: %+v", b)
	}
	if got := f.c.Get("/performance/runs/" + b.ID + "/comparison?baseline=" + aID).Want(200).Str("verdict"); got != "different_workloads" {
		t.Fatal(got)
	}
}

func TestPerformancePercentilePopulationExcludesDispatchGateWait(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	arrival := make(chan time.Time, 1)
	d, _ := verifiedFixtureReceiver(t, f, "/latency-boundary", map[string]any{"timeout_ms": 1000}, func(w http.ResponseWriter, _ *http.Request) {
		arrival <- time.Now()
		time.Sleep(25 * time.Millisecond)
		w.WriteHeader(204)
	})
	grantPerformance(f, d, "POST", 2, 1)
	input := performanceInput(d, api.PerformanceStage{Kind: "steady", Rate: 1, Seconds: 1, Concurrency: 1})
	input.P99LimitMs = 140
	p := profileFrom(f, input)
	db := f.env.App.Store.Pool
	conn, err := db.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	_, err = conn.Exec(t.Context(), `SELECT pg_advisory_lock(990668)`)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Exec(t.Context(), `SELECT pg_advisory_unlock(990668)`)
	sqlExec(f, `CREATE FUNCTION fixture_hold_performance_gate() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_advisory_xact_lock(990668); RETURN NEW; END $$`)
	sqlExec(f, `CREATE TRIGGER fixture_hold_performance_gate BEFORE UPDATE OF dispatches ON performance_samples
		FOR EACH ROW EXECUTE FUNCTION fixture_hold_performance_gate()`)
	runID := startPerformance(f, p, ids.New())
	testutil.Eventually(t, 3*time.Second, "dispatch gate waits on PostgreSQL", func() bool {
		return countRows(f, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND objid=990668 AND NOT granted`) == 1
	})
	time.Sleep(175 * time.Millisecond)
	releasedAt := time.Now()
	if _, err := conn.Exec(t.Context(), `SELECT pg_advisory_unlock(990668)`); err != nil {
		t.Fatal(err)
	}
	run := settledPerformance(f, runID, 5*time.Second)
	row := run.Samples[0]
	select {
	case at := <-arrival:
		if row.StartedAt == nil || row.StartedAt.Before(releasedAt) || at.Sub(*row.StartedAt) < 0 || at.Sub(*row.StartedAt) > 100*time.Millisecond ||
			row.QueueUs == nil || *row.QueueUs < 175_000 || row.DurationUs == nil || *row.DurationUs < 20_000 || *row.DurationUs >= 140_000 || run.Verdict != "pass" {
			t.Fatalf("the durable gate wait was measured as receiver time: %+v (verdict %s)", row, run.Verdict)
		}
	default:
		t.Fatalf("the receiver saw no request: %+v", row)
	}
}

func TestPerformanceWireBudgetRetryUsesActiveStageConcurrency(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	slowEntered, slowReturning := make(chan struct{}), make(chan struct{})
	var firstResponse, retryArrival, stageBoundary atomic.Int64
	var repeated, overlapped, active, lowStagePeak atomic.Int32
	d, _ := verifiedFixtureReceiver(t, f, "/stage-capacity", map[string]any{"timeout_ms": 1800, "max_concurrency": 8}, func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().UnixNano()
		n := active.Add(1)
		defer active.Add(-1)
		if boundary := stageBoundary.Load(); boundary > 0 && now >= boundary {
			for peak := lowStagePeak.Load(); n > peak && !lowStagePeak.CompareAndSwap(peak, n); peak = lowStagePeak.Load() {
			}
		}
		id := r.Header.Get("X-Wrongendpoint-Performance-Request-Id")
		switch {
		case strings.HasSuffix(id, ":7"):
			close(slowEntered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			close(slowReturning)
		case strings.HasSuffix(id, ":8"):
			if repeated.Add(1) == 1 {
				// The approved backoff will carry this last-stage request
				// past the two-second boundary even if its first send is on time.
				time.Sleep(155 * time.Millisecond)
				firstResponse.Store(time.Now().UnixNano())
				w.WriteHeader(503)
				return
			}
			retryArrival.Store(time.Now().UnixNano())
			select {
			case <-slowReturning:
			default:
				overlapped.Add(1)
			}
			time.Sleep(35 * time.Millisecond)
		case strings.HasSuffix(id, ":9"):
			select {
			case <-slowReturning:
			default:
				overlapped.Add(1)
			}
		}
		w.WriteHeader(204)
	})
	grantPerformance(f, d, "GET", 12, 3)
	input := performanceInput(d,
		api.PerformanceStage{Kind: "steady", Rate: 4, Seconds: 2, Concurrency: 3},
		api.PerformanceStage{Kind: "steady", Rate: 1, Seconds: 1, Concurrency: 1})
	input.Retry503 = true
	p := profileFrom(f, input)
	runID := startPerformance(f, p, ids.New())
	var run api.PerformanceRun
	f.c.Get("/performance/runs/" + runID).Want(200).JSON(&run)
	capDrops := run.StartsAt.Add(2 * time.Second)
	stageBoundary.Store(capDrops.UnixNano())
	releaseAt := capDrops.Add(300 * time.Millisecond)
	select {
	case <-slowEntered:
	case <-time.After(4 * time.Second):
		t.Fatal("first-stage slow request never reached the receiver")
	}
	time.Sleep(time.Until(releaseAt))
	close(release)
	run = settledPerformance(f, runID, 5*time.Second)
	if firstResponse.Load() == 0 || firstResponse.Load() >= releaseAt.UnixNano() ||
		repeated.Load() != 2 || retryArrival.Load() < releaseAt.UnixNano() || overlapped.Load() != 0 ||
		lowStagePeak.Load() != 1 || run.Samples[7].PhysicalSends != 2 || run.Samples[7].Outcome != "succeeded" ||
		run.Samples[8].PhysicalSends != 1 {
		t.Fatalf("lower stage receiver peak %d, overlap %d, visits to sample 8 %d, samples %+v",
			lowStagePeak.Load(), overlapped.Load(), repeated.Load(), run.Samples)
	}
}
