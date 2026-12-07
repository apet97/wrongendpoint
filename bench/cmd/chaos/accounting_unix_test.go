//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAdmissionComparison(t *testing.T) {
	makeReport := func(id, admitted int) report {
		return report{Accounting: &accounting{APITransport: "inherited",
			Binary: strings.Repeat("a", 64), Harness: strings.Repeat("b", 64), Allocation: fmt.Sprintf("%064x", id), Durability: [3]string{"on", "on", "on"}, Machine: "darwin/arm64, 10 logical CPUs",
			Intervals: []interval{
				{Name: "fault", Seconds: 90, intake: intake{Offered: 10800, Acknowledged: admitted, Unknown: 10800 - admitted}, tally: tally{Committed: admitted, Accepted: admitted, Admitted: admitted, Received: 100, Terminal: 100, Due: admitted - 100}},
				{Name: "drain", Seconds: 5, tally: tally{Terminal: admitted - 100, Received: int64(admitted - 100)}},
				{Name: "healthy", Seconds: 4, intake: intake{Offered: 25, Acknowledged: 25}, tally: tally{Committed: 25, Accepted: 25, Admitted: 25, Terminal: 25, Received: 25}},
			}},
			Concurrency: map[string]concurrencySample{"/hook": {32, 32, admitted + 25, 0}, "/late": {4, 1, 6, 0}, "/c1": {1, 1, 6, 0}},
			Faults:      map[string]int{"SIGKILL postgres": 1, "SIGKILL api": 3, "SIGKILL worker-1": 3, "SIGSTOP worker-2 for 4s (longer than the lease)": 1},
			Seed:        123, Duration: "1m30s", Rate: 120, Workers: 3, Postgres: "18.6", Sent: 10800, Acked: admitted, Stored: admitted,
		}
	}
	controls := []report{makeReport(1, 10000), makeReport(2, 10200)}
	if err := matchedAdmission(controls, makeReport(3, 10100)); err != nil {
		t.Fatal(err)
	}
	// Exercise the same reader used on fresh external JSON artifacts.
	dir := t.TempDir()
	var paths []string
	for n, r := range append(controls, makeReport(3, 10100)) {
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, fmt.Sprintf("%d.json", n))
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	if err := compareFiles(strings.Join(paths, ",")); err != nil {
		t.Fatal(err)
	}
	if err := compareFiles(strings.Join([]string{paths[0], paths[0], paths[2]}, ",")); err == nil {
		t.Fatal("accepted duplicate controls")
	}
	data, err := os.ReadFile(paths[2])
	if err != nil {
		t.Fatal(err)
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
		"outside control range": func(r *report) { *r = makeReport(3, 9900) },
		"deliberate shedding inside numeric envelope": func(r *report) {
			i := &r.Accounting.Intervals[0]
			i.Unknown--
			i.Refused = map[string]int{"429/rate_limited": 1}
		},
		"missing data":             func(r *report) { r.Accounting = nil },
		"disabled PG fault":        func(r *report) { delete(r.Faults, "SIGKILL postgres") },
		"changed slots":            func(r *report) { s := r.Concurrency["/hook"]; s.Limit++; r.Concurrency["/hook"] = s },
		"admitted without fanout":  func(r *report) { r.Accounting.Intervals[0].Admitted-- },
		"weaker durability":        func(r *report) { r.Accounting.Durability[1] = "off" },
		"silent dedup":             func(r *report) { r.Accounting.Intervals[0].Deduplicated++ },
		"reused fixture":           func(r *report) { r.Accounting.Allocation = controls[1].Accounting.Allocation },
		"changed seed":             func(r *report) { r.Seed++ },
		"shorter deadline profile": func(r *report) { r.Duration = "10s" },
	} {
		t.Run(name, func(t *testing.T) {
			r := makeReport(3, 10100)
			change(&r)
			if matchedAdmission(controls, r) == nil {
				t.Fatal("unmatched run admitted")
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
