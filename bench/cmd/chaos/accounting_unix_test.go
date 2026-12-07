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
		draws := 75
		behaviours := map[string]int{"scripted_500": 3, "scripted_ok_slow": 3, "scripted_ok": 3, "scripted_500_slow": 3, "scripted_slow_ok": 6, "ok": admitted + 25 - draws}
		rng := rand.New(rand.NewPCG(123, 7))
		for range draws {
			behaviours[sinkBehaviour(rng.Float64())]++
		}
		return report{
			Seed: 123, Duration: "1m30s", Rate: 120, Workers: 3, Postgres: "18.6",
			Sent: 10800, Acked: admitted, Stored: admitted, NotAcked: 10800 - admitted,
			SinkReqs: int64(admitted+25) + afterIntervals, SinkFaults: behaviours,
			Checks: []check{
				{ID: "I1", Checked: admitted}, {ID: "I2", Checked: admitted}, {ID: "I3", Checked: admitted},
				{ID: "I16", Checked: admitted + 25 + int(afterIntervals) + 3 + 6 - 1},
			},
			Accounting: &accounting{
				AfterIntervals: &afterIntervals, OutageRefusals: &refusals, SinkDraws: &draws,
				APITransport: "inherited", Machine: "darwin/arm64, 10 logical CPUs",
				Binary: strings.Repeat("a", 64), Harness: strings.Repeat("b", 64),
				Allocation: fmt.Sprintf("%064x", id), Durability: [3]string{"on", "on", "on"},
				Intervals: []interval{
					{Name: "fault", Seconds: 90, intake: intake{Offered: 10800, Acknowledged: admitted, Unknown: 10800 - admitted - refusals, Refused: map[string]int{"503/unavailable": refusals}},
						tally: tally{Committed: admitted, Accepted: admitted, Admitted: admitted, Received: 1000, Terminal: 1000, Due: admitted - 1000}},
					{Name: "drain", Seconds: 5, tally: tally{Terminal: admitted - 1000, Received: int64(admitted - 1000)}},
					{Name: "healthy", Seconds: 4, intake: intake{Offered: 25, Acknowledged: 25},
						tally: tally{Committed: 25, Accepted: 25, Admitted: 25, Terminal: 25, Received: 25}},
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
	late.Checks[3].Checked++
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
			i.Terminal -= shed
			i.Received -= shed
			i.Refused["503/unavailable"] += shed
			r.Acked -= shed
			r.Stored -= shed
			r.NotAcked += shed
			for j := range r.Checks {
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
	w := refusalObserver{config: conn.Config(), probes: make(chan struct{}, 32)}
	// Even during a scheduled crash, a real SQL response on the owned
	// database provides no evidence for an API that returns 503.
	w.kill.Store(1)
	if w.observe(w.atOffer(), 1) {
		t.Fatal("503 credited while PostgreSQL is available")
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
	var w refusalObserver
	w.kill.Store(2) // A later crash has already started.
	for _, downAtOffer := range []bool{true, false} {
		atOffer := make(chan bool, 1)
		atOffer <- downAtOffer
		if got := w.observe(atOffer, 1); got != downAtOffer {
			t.Fatalf("completed offer probe = %v, credited refusal = %v", downAtOffer, got)
		}
	}
	if w.observe(nil, 0) {
		t.Fatal("a later crash corroborated a refusal completed while healthy")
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
	a.finish("drain", time.Second, 0, intake{}, 0, tally{Admitted: 500, Terminal: 3, Received: 6, Due: 497}, tally{Admitted: 500, Terminal: 400, Received: 406, Due: 100})
	i := a.Intervals[0]
	if i.Admitted != 0 || i.Terminal != 397 || i.Received != 400 || i.Due != 100 || i.TerminalRate != 397 || i.AdmittedRate != 0 {
		t.Fatal("incorrect interval deltas")
	}
}

func TestAdmissionComparisonOccupancyCrossesBoundaries(t *testing.T) {
	start := time.Now()
	cuts := []time.Time{start, start.Add(time.Second), start.Add(2 * time.Second), start.Add(3 * time.Second)}
	a := accounting{Intervals: make([]interval, 3)}
	a.accountOccupancy(map[string][]seen{"delivery": {{Arrived: start.Add(500 * time.Millisecond), Done: cuts[3]}, {Arrived: cuts[3], Done: cuts[3].Add(time.Second)}}}, time.Second, cuts)
	for i, want := range []int64{500000000, 500000000, 0} {
		if a.Intervals[i].OccupiedNS != want {
			t.Fatalf("interval %d occupied %d ns, want %d", i, a.Intervals[i].OccupiedNS, want)
		}
	}
}
