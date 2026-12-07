//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil/fixture"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestAdmissionComparison(t *testing.T) {
	makeReport := func(id, admitted int) report {
		refusals := (10800 - admitted) / 2
		afterIntervals := int64(18)
		draws := 1000
		behaviours := map[string]int{"scripted_500": 3, "scripted_ok_slow": 3, "scripted_ok": 3, "scripted_500_slow": 3, "scripted_slow_ok": 6, "ok": admitted + 25 - draws}
		rng := rand.New(rand.NewPCG(123, 7))
		for range draws {
			behaviours[sinkBehaviour(rng.Float64())]++
		}
		checks := make([]check, 16)
		for i := range checks {
			checks[i] = check{ID: fmt.Sprintf("I%d", i+1), Checked: admitted}
		}
		checks[10].Checked, checks[13].Checked, checks[14].Checked = 25, 3, 3
		checks[15].Checked = admitted + 25 + int(afterIntervals) + 3 + 6 - 1
		evidence := make([]timedRefusal, refusals)
		details := make([]refusalDetail, refusals)
		for i := range evidence {
			evidence[i] = timedRefusal{int64(i), int64(100 + i), int64(105 + i)}
			details[i] = refusalDetail{int64(106 + i), refusalStageIPPolicy}
		}
		drainRate, healthyRate := float64(admitted-1000)/5, 25.0/4
		return report{
			Seed: 123, Duration: "1m30s", Rate: 120, Workers: 3, Postgres: "18.6",
			Sent: 10800, Acked: admitted, Stored: admitted, NotAcked: 10800 - admitted,
			SinkReqs: int64(admitted+25) + afterIntervals, SinkFaults: behaviours,
			Checks: checks, Pass: true, DrainStart: admitted - 1000, SettleSecs: 7,
			Accounting: &accounting{
				AfterIntervals: &afterIntervals, OutageRefusals: &refusals, SinkDraws: &draws,
				Timing:         &boundaryTiming{90e9 - 1, 90e9, 92e9},
				Refusals:       evidence,
				RefusalDetails: details,
				Crashes:        []timedCrash{{4, 1, 10, 50, 500, 600}},
				Probes:         []timedProbe{{4, 1, 2, probeDown}, {4, 1000, 1001, probeDown}, {4, 1010, 1015, probeReady}},
				APITransport:   "inherited", Machine: "darwin/arm64, 10 logical CPUs",
				Binary: strings.Repeat("a", 64), Harness: strings.Repeat("b", 64),
				Allocation: fmt.Sprintf("%064x", id), Durability: [3]string{"on", "on", "on"},
				Intervals: []interval{
					{Name: "fault", Seconds: 90, intake: intake{Offered: 10800, Acknowledged: admitted, Unknown: 10800 - admitted - refusals, Refused: map[string]int{"503/unavailable": refusals}},
						eventTally: eventTally{Committed: admitted, Accepted: admitted, Admitted: admitted}, Received: int64(draws)},
					{Name: "transition", Seconds: 2, Queue: &queueTally{Terminal: 1000, Due: admitted - 1000}, Received: 20},
					{Name: "drain", Seconds: 5, Queue: &queueTally{Terminal: admitted - 1000}, Received: int64(admitted - draws - 20), TerminalRate: &drainRate},
					{Name: "healthy", Seconds: 4, intake: intake{Offered: 25, Acknowledged: 25},
						eventTally: eventTally{Committed: 25, Accepted: 25, Admitted: 25},
						Queue:      &queueTally{Terminal: 25}, Received: 25, TerminalRate: &healthyRate},
				},
			},
			Concurrency: map[string]concurrencySample{
				"/hook": {32, 32, admitted + 25 + 6, 0}, "/late": {4, 1, 6, 0}, "/c1": {1, 1, 6, 0},
			},
			Faults: map[string]int{
				"SIGKILL postgres": 1, "SIGKILL api": 3, "SIGKILL worker-1": 3,
				"SIGSTOP worker-2 for 4s (longer than the lease)": 1,
			},
		}
	}
	controls := []report{makeReport(1, 9850), makeReport(2, 10250)}
	late := makeReport(3, 10100)
	*late.Accounting.AfterIntervals += 1
	late.SinkReqs++
	late.SinkFaults["ok"]++
	hook := late.Concurrency["/hook"]
	hook.Requests++
	late.Concurrency["/hook"] = hook
	late.Checks[15].Checked++
	if err := matchedAdmission(controls, late); err != nil {
		t.Fatalf("post-cut arrival changed the live interval: %v", err)
	}
	badControl := makeReport(4, 9850)
	meter := badControl.Concurrency["/hook"]
	meter.Peak = 33
	meter.OverLimit = 1
	badControl.Concurrency["/hook"] = meter
	if err := matchedAdmission(controls, makeReport(3, 10100)); err != nil {
		t.Fatal(err)
	}
	// Exercise the same reader used on fresh external JSON artifacts.
	dir := t.TempDir()
	writeReport := func(t *testing.T, path string, r report) {
		t.Helper()
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var paths []string
	for n, r := range append(controls, makeReport(3, 10100)) {
		path := filepath.Join(dir, fmt.Sprintf("%d.json", n))
		writeReport(t, path, r)
		paths = append(paths, path)
	}
	if err := compareFiles(strings.Join(paths, ",")); err != nil {
		t.Fatal(err)
	}
	if err := compareFiles(strings.Join([]string{paths[0], paths[0], paths[2]}, ",")); err == nil {
		t.Fatal("accepted duplicate controls")
	}
	if err := checkControlFiles(strings.Join(paths[:2], ",")); err != nil {
		t.Fatal(err)
	}
	overLimit := filepath.Join(dir, "over-limit.json")
	writeReport(t, overLimit, badControl)
	if err := checkControlFiles(strings.Join([]string{overLimit, paths[1]}, ",")); err == nil || !strings.Contains(err.Error(), "slot exposure") {
		t.Fatalf("a control with a slot violation must fail before setting the envelope: %v", err)
	}
	if compareFiles(strings.Join([]string{overLimit, paths[1], paths[2]}, ",")) == nil {
		t.Fatal("a control with a slot violation established the envelope")
	}
	for _, tc := range []struct {
		name   string
		change func(*report)
		want   string
	}{
		{"failed retry budget", func(r *report) { r.Checks[11].Violations = 1; r.Pass = false }, "control invariant I12"},
		{"missing retry budget", func(r *report) { r.Checks = append(r.Checks[:11], r.Checks[12:]...) }, "missing control invariant"},
		{"duplicate sends", func(r *report) { r.Checks[7].Violations = 1 }, "control invariant I8"},
		{"failed recovery", func(r *report) { r.Checks[10].Violations = 1 }, "control invariant I11"},
		{"failed deadline", func(r *report) { r.Checks[3].Violations = 1; r.Pass = false }, "control invariant I4"},
		{"failed native verdict", func(r *report) { r.Pass = false }, "passing native verdict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := makeReport(4, 9850)
			tc.change(&r)
			path := filepath.Join(dir, "invalid-control.json")
			writeReport(t, path, r)
			if err := checkControlFiles(strings.Join([]string{path, paths[1]}, ",")); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q: %v", tc.want, err)
			}
		})
	}
	data, err := os.ReadFile(paths[2])
	if err != nil {
		t.Fatal(err)
	}
	// Exercise omission in a report on disk, as opposed to a zero counter.
	var incompleteReport map[string]json.RawMessage
	if err := json.Unmarshal(data, &incompleteReport); err != nil {
		t.Fatal(err)
	}
	delete(incompleteReport, "destination_behaviour")
	missingSink, err := json.Marshal(incompleteReport)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths[2], missingSink, 0600); err != nil {
		t.Fatal(err)
	}
	if err := compareFiles(strings.Join(paths, ",")); err == nil || !strings.Contains(err.Error(), "receiver behaviour") {
		t.Fatalf("missing receiver report: %v", err)
	}
	// Dropping a legitimately zero field must not supply a measured zero.
	incomplete := strings.Replace(string(data), `"repeated_ack_ids":0,`, "", 1)
	if incomplete == string(data) {
		incomplete = strings.Replace(string(data), `,"repeated_ack_ids":0`, "", 1)
	}
	if err := os.WriteFile(paths[2], []byte(incomplete), 0600); err != nil {
		t.Fatal(err)
	}
	if err := compareFiles(strings.Join(paths, ",")); err == nil {
		t.Fatal("accepted missing measurement")
	}

	for name, change := range map[string]func(*report){
		"outside control range": func(r *report) { *r = makeReport(3, 9800) },
		"deliberate shedding inside numeric envelope": func(r *report) {
			i := &r.Accounting.Intervals[0]
			i.Unknown--
			i.Refused["429/rate_limited"] = 1
		},
		"503 shedding inside numeric envelope": func(r *report) {
			// Replace 100 acknowledgements with identically labelled refusals.
			// Totals, sink counters and backlog still reconcile inside every band.
			const shed = 100
			i := &r.Accounting.Intervals[0]
			i.Acknowledged -= shed
			i.Committed -= shed
			i.Accepted -= shed
			i.Admitted -= shed
			r.DrainStart -= shed
			r.Accounting.Intervals[1].Queue.Due -= shed
			r.Accounting.Intervals[2].Queue.Terminal -= shed
			r.Accounting.Intervals[2].Received -= shed
			i.Refused["503/unavailable"] += shed
			r.Acked -= shed
			r.Stored -= shed
			r.NotAcked += shed
			for _, j := range []int{0, 1, 2, 11, 15} {
				r.Checks[j].Checked -= shed
			}
			r.SinkReqs -= shed
			r.SinkFaults["ok"] -= shed
			m := r.Concurrency["/hook"]
			m.Requests -= shed
			r.Concurrency["/hook"] = m
		},
		"missing refusal observation":              func(r *report) { r.Accounting.OutageRefusals = nil },
		"missing sink":                             func(r *report) { r.SinkFaults = nil },
		"shortened seeded exposure":                func(r *report) { *r.Accounting.SinkDraws -= 1 },
		"healthy refusal moved into outage":        func(r *report) { r.Accounting.Refusals[0] = timedRefusal{0, 1, 1} },
		"missing draw count":                       func(r *report) { r.Accounting.SinkDraws = nil },
		"different sink behaviour with same total": func(r *report) { r.SinkFaults["http_500"]--; r.SinkFaults["ok"]++ },
		"missing sink path arrivals":               func(r *report) { m := r.Concurrency["/late"]; m.Requests--; r.Concurrency["/late"] = m },
		"overcommitted control slots":              func(r *report) { m := r.Concurrency["/hook"]; m.Peak = 33; r.Concurrency["/hook"] = m },
		"missing data":                             func(r *report) { r.Accounting = nil },
		"disabled PG fault":                        func(r *report) { delete(r.Faults, "SIGKILL postgres") },
		"changed slots":                            func(r *report) { s := r.Concurrency["/hook"]; s.Limit++; r.Concurrency["/hook"] = s },
		"admitted without fanout":                  func(r *report) { r.Accounting.Intervals[0].Admitted-- },
		"weaker durability":                        func(r *report) { r.Accounting.Durability[1] = "off" },
		"silent dedup":                             func(r *report) { r.Accounting.Intervals[0].Deduplicated++ },
		"reused fixture":                           func(r *report) { r.Accounting.Allocation = controls[1].Accounting.Allocation },
		"changed seed":                             func(r *report) { r.Seed++ },
		"shorter deadline profile":                 func(r *report) { r.Duration = "10s" },
	} {
		t.Run(name, func(t *testing.T) {
			r := makeReport(3, 10100)
			change(&r)
			writeReport(t, paths[2], r)
			err := compareFiles(strings.Join(paths, ","))
			if err == nil {
				t.Fatal("unmatched run admitted")
			}
			switch name {
			case "outside control range":
				if !strings.Contains(err.Error(), "outside repeated-control envelope") {
					t.Fatalf("failed for another reason: %v", err)
				}
			case "503 shedding inside numeric envelope":
				if !strings.Contains(err.Error(), "independent PostgreSQL") {
					t.Fatalf("failed for another reason: %v", err)
				}
			case "missing sink":
				if !strings.Contains(err.Error(), "receiver behaviour") {
					t.Fatalf("failed for another reason: %v", err)
				}
			}
		})
	}
}

func TestAdmissionComparisonRejectsSheddingWhileAllocatedDatabaseResponds(t *testing.T) {
	raw := os.Getenv("WE_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("requires PostgreSQL fixture")
	}
	conn, err := fixture.Open(t.Context(), raw, false)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	// Even during a scheduled crash, a genuine SQL response on the owned
	// database cannot bracket an outage.
	probeCtx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	outcome := probeOutcome(probeDatabase(probeCtx, conn.Config()))
	if outcome != probeReady {
		t.Fatal("could not witness the owned database serving SQL")
	}
	windows, err := outageWindows([]timedProbe{{1, 5, 6, outcome}, {1, 9, 10, outcome}})
	if err != nil || witnessedRefusals([]timedRefusal{{0, 7, 8}}, windows) != 0 {
		t.Fatalf("503 credited while PostgreSQL was available: %v", err)
	}
}

func TestAdmissionComparisonRequiresDatabaseLoss(t *testing.T) {
	for _, err := range []error{nil, context.DeadlineExceeded, &pgconn.PgError{Code: "53300"}, &pgconn.PgError{Code: "28P01"}} {
		if databaseDown(err) {
			t.Fatal("unrelated error credited as a crash")
		}
	}
	for _, err := range []error{io.ErrUnexpectedEOF, syscall.ECONNRESET, &pgconn.PgError{Code: "57P03"}} {
		if !databaseDown(fmt.Errorf("connect: %w", err)) {
			t.Fatal("wrapped crash evidence lost")
		}
	}
}

func TestAdmissionComparisonBindsOutageWitnessToOffer(t *testing.T) {
	probes := []timedProbe{
		{1, 5, 10, probeReady}, {1, 20, 30, probeDown}, {1, 40, 45, probeDown},
		{1, 50, 55, probeUnknown}, {1, 60, 65, probeDown}, {1, 75, 80, probeDown}, {1, 85, 90, probeReady},
		{2, 100, 110, probeDown}, {2, 120, 130, probeDown},
		{2, int64(time.Second), int64(time.Second) + 1, probeDown},
	}
	windows, err := outageWindows(probes)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		timing timedRefusal
		want   int
	}{
		{"healthy refusal immediately before the kill", timedRefusal{0, 11, 19}, 0},
		{"healthy offer crossing the kill", timedRefusal{0, 19, 35}, 0},
		{"refusal covered by negatives", timedRefusal{0, 31, 39}, 1},
		{"first failure sampled after refusal", timedRefusal{0, 21, 26}, 0},
		{"ambiguous probe gap", timedRefusal{0, 38, 68}, 0},
		{"post-recovery refusal despite earlier failed probe", timedRefusal{0, 66, 92}, 0},
		{"later crash cannot corroborate earlier refusal", timedRefusal{0, 66, 111}, 0},
		{"missed probes break the window", timedRefusal{0, 115, 140}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := witnessedRefusals([]timedRefusal{tc.timing}, windows); got != tc.want {
				t.Fatalf("credited %d; want %d", got, tc.want)
			}
		})
	}
}

func TestAdmissionComparisonAccountsForUnknownAndRefused(t *testing.T) {
	var got intake
	for _, tc := range []struct {
		status int
		code   string
	}{{200, ""}, {0, ""}, {503, "unavailable"}, {429, "untrusted-private-value"}} {
		reason := ""
		if tc.status != 0 {
			r := &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"error":{"code":%q}}`, tc.code)))}
			reason = observeResponse(r)
		}
		got.record(tc.status, reason)
	}
	if got.Offered != 4 || got.Acknowledged != 1 || got.Unknown != 1 || got.Refused["503/unavailable"] != 1 || got.Refused["429/other"] != 1 {
		t.Fatalf("unexpected counts: %+v", got)
	}
	var a accounting
	a.finish("drain", time.Second, 0, intake{}, 0,
		tally{eventTally: eventTally{Admitted: 500}, queueTally: queueTally{Terminal: 3, Due: 497}},
		tally{eventTally: eventTally{Admitted: 500}, queueTally: queueTally{Terminal: 400, Due: 100}})
	i := a.Intervals[0]
	if i.Admitted != 0 || i.Queue.Terminal != 397 || i.Queue.Due != 100 || *i.TerminalRate != 397 || i.AdmittedRate != 0 {
		t.Fatal("incorrect interval deltas")
	}
}

func TestAdmissionComparisonOccupancyCrossesBoundaries(t *testing.T) {
	start := time.Now()
	cuts := []time.Time{start, start.Add(time.Second), start.Add(2 * time.Second), start.Add(3 * time.Second)}
	a := accounting{Intervals: make([]interval, 3)}
	a.accountReceiver(map[string][]seen{"delivery": {{Arrived: start.Add(500 * time.Millisecond), Done: cuts[3]}, {Arrived: cuts[3], Done: cuts[3].Add(time.Second)}}}, time.Second, cuts)
	for i, want := range []int64{500000000, 500000000, 0} {
		if a.Intervals[i].OccupiedNS != want {
			t.Fatalf("interval %d occupied %d ns, want %d", i, a.Intervals[i].OccupiedNS, want)
		}
	}
}

func TestAdmissionComparisonSplitsReceiverAtSinkTransitionDespiteDelayedReconnect(t *testing.T) {
	start := time.Now()
	sinkCut := start.Add(time.Second)
	snapshotAt := sinkCut.Add(5 * time.Second)
	drainAt := snapshotAt.Add(time.Second)
	healthyAt := drainAt.Add(time.Second)
	sink := &sink{faultsEnded: sinkCut, rnd: rand.New(rand.NewPCG(123, 7))}
	// Present the arrivals in processing order: a slow request can finish
	// reading its body after a subsequent healthy request has chosen OK.
	if got := sink.pick(sinkCut); got != "ok" {
		t.Fatalf("healthy arrival got %s", got)
	}
	sink.pick(sinkCut.Add(-time.Millisecond))
	a := accounting{Intervals: make([]interval, 4)}
	after := a.accountReceiver(map[string][]seen{"hook": {
		{Arrived: sinkCut, Done: sinkCut.Add(time.Millisecond)},
		{Arrived: sinkCut.Add(-time.Millisecond), Done: sinkCut.Add(time.Second)},
		{Arrived: snapshotAt, Done: snapshotAt.Add(time.Millisecond)},
	}}, time.Second, []time.Time{start, sinkCut, snapshotAt, drainAt, healthyAt})
	if after != 0 || sink.draws != 1 || a.Intervals[0].Received != 1 || a.Intervals[1].Received != 1 || a.Intervals[2].Received != 1 {
		t.Fatalf("transition did not follow arrival time: %+v", a.Intervals)
	}
	if a.Intervals[0].ServiceNS != 0 || a.Intervals[1].ServiceNS <= time.Second.Nanoseconds() {
		t.Fatal("receiver completions were attributed to the wrong interval")
	}
}

func TestAdmissionComparisonUsesVerifiedContainerStopWithoutCreditingEdges(t *testing.T) {
	probes := []timedProbe{
		{1, 20, 30, probeDown}, {1, 40, 45, probeDown}, {1, 50, 55, probeUnknown},
		{1, 60, 65, probeDown}, {1, 75, 80, probeDown}, {1, 85, 90, probeReady},
	}
	crash := timedCrash{1, 15, 32, 35, 70, 72}
	span := []timedRefusal{{0, 31, 74}}
	windows, err := corroboratedWindows(probes, []timedCrash{crash})
	if err != nil || witnessedRefusals(span, windows) != 1 {
		t.Fatalf("confirmed stop should bridge the probe gap: %v", err)
	}
	for _, r := range []timedRefusal{{1, 29, 40}, {1, 70, 91}, {1, 91, 92}} {
		if witnessedRefusals([]timedRefusal{r}, windows) != 0 {
			t.Fatalf("credited uncertain transition or healthy refusal: %v", r)
		}
	}
	crash[3] = 0
	windows, err = corroboratedWindows(probes, []timedCrash{crash})
	if err != nil || witnessedRefusals(span, windows) != 0 {
		t.Fatalf("an unavailable stop observation must leave the gap unresolved: %v", err)
	}
	crash[3], crash[4], crash[5] = 35, 95, 100
	if _, err := corroboratedWindows(probes, []timedCrash{crash}); err == nil {
		t.Fatal("a ready probe contradicted the claimed stop")
	}
}

func TestAdmissionComparisonClassifiesRefusalStageWithoutRetainingMessage(t *testing.T) {
	for _, tc := range []struct {
		message string
		want    int64
	}{
		{"The service is temporarily unavailable. Retry the request.", refusalStageConfig},
		{"The endpoint IP policy is unavailable.", refusalStageIPPolicy},
		{"The event could not be stored. Retry the request.", refusalStageStorage},
		{"untrusted diagnostic text", refusalStageUnknown},
	} {
		resp := &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(
			fmt.Sprintf(`{"error":{"code":"unavailable","message":%q}}`, tc.message)))}
		reason, stage := observeResponseDetail(resp)
		if reason != "unavailable" || stage != tc.want {
			t.Fatalf("unexpected refusal classification: %q %d", reason, stage)
		}
	}
}
