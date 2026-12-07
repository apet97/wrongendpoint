//go:build unix

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/bench/recovery"
	"github.com/jackc/pgx/v5"
)

type intake struct {
	Offered      int            `json:"offered"`
	Acknowledged int            `json:"acknowledged"`
	Unknown      int            `json:"unknown_transport"`
	Refused      map[string]int `json:"refused"`
}

// The caller serializes updates. Never include captured text in evidence.
func (i *intake) record(status int, reason string) {
	i.Offered++
	switch {
	case status == 0:
		i.Unknown++
	case status >= 200 && status < 300:
		i.Acknowledged++
	default:
		if i.Refused == nil {
			i.Refused = map[string]int{}
		}
		i.Refused[fmt.Sprintf("%d/%s", status, reason)]++
	}
}

func observeResponse(resp *http.Response) string {
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return ""
	}
	var envelope struct{ Error struct{ Code string } }
	_ = json.NewDecoder(io.LimitReader(resp.Body, 2048)).Decode(&envelope)
	switch envelope.Error.Code {
	case "unavailable", "rate_limited", "quota_exceeded", "endpoint_paused", "workspace_expired", "endpoint_archived", "endpoint_not_found", "ip_not_allowed", "payload_too_large", "bad_request":
		return envelope.Error.Code
	default:
		return "other"
	}
}

type tally struct {
	Committed int   `json:"committed"`
	Accepted  int   `json:"accepted"`
	Admitted  int   `json:"admitted_deliveries"`
	Terminal  int   `json:"terminals"`
	Due       int   `json:"due_at_end"`
	Delayed   int   `json:"delayed_at_end"`
	Running   int   `json:"running_at_end"`
	Received  int64 `json:"receiver_arrivals"`
	ServiceNS int64 `json:"completed_receiver_service_ns"`
}

type interval struct {
	Name         string  `json:"name"`
	Seconds      float64 `json:"seconds"`
	ReadSeconds  float64 `json:"boundary_read_seconds"`
	AdmittedRate float64 `json:"admitted_per_second"`
	TerminalRate float64 `json:"terminals_per_second"`
	intake
	tally
	Deduplicated int   `json:"repeated_ack_ids"`
	OccupiedNS   int64 `json:"occupied_sink_slot_ns"`
}

// A recorded zero is evidence. An absent count in an older or incomplete
// report cannot be treated as a measured zero in a comparison.
func decodeObservation(raw []byte, dest any, required ...string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for _, key := range required {
		value, ok := fields[key]
		if !ok || (key != "refused" && string(value) == "null") {
			return errors.New("missing comparison observation")
		}
	}
	return json.Unmarshal(raw, dest)
}

func (i *interval) UnmarshalJSON(raw []byte) error {
	type wire interval
	return decodeObservation(raw, (*wire)(i), "name", "seconds", "boundary_read_seconds", "admitted_per_second", "terminals_per_second", "offered", "acknowledged", "unknown_transport", "refused", "committed", "accepted", "admitted_deliveries", "terminals", "due_at_end", "delayed_at_end", "running_at_end", "receiver_arrivals", "completed_receiver_service_ns", "occupied_sink_slot_ns", "repeated_ack_ids")
}

func (c *concurrencySample) UnmarshalJSON(raw []byte) error {
	type wire concurrencySample
	return decodeObservation(raw, (*wire)(c), "limit", "peak", "requests", "over_limit")
}

func (c *check) UnmarshalJSON(raw []byte) error {
	type wire check
	return decodeObservation(raw, (*wire)(c), "id", "checked", "violations")
}

type accounting struct {
	AfterIntervals *int64     `json:"receiver_arrivals_after_intervals"`
	SinkDraws      *int       `json:"sink_fault_draws"`
	OutageRefusals *int       `json:"pg_witnessed_refusals"`
	APITransport   string     `json:"api_transport"`
	Harness        string     `json:"harness_sha256"`
	Allocation     string     `json:"allocation_sha256"`
	Binary         string     `json:"binary_sha256"`
	Machine        string     `json:"machine"`
	Durability     [3]string  `json:"durability"`
	Intervals      []interval `json:"intervals"`
}

func fileDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("cannot open measured executable")
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func newAccounting(ctx context.Context, db *pgx.Conn, bin string) (*accounting, error) {
	a := &accounting{Machine: fmt.Sprintf("%s/%s, %d logical CPUs", runtime.GOOS, runtime.GOARCH, runtime.NumCPU())}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if a.Harness, err = fileDigest(self); err != nil {
		return nil, err
	}
	if a.Binary, err = fileDigest(bin); err != nil {
		return nil, err
	}
	var schema string
	if err := db.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		return nil, err
	}
	a.Allocation = fmt.Sprintf("%x", sha256.Sum256([]byte(os.Getenv("WE_FIXTURE_OWNER")+"\x00"+os.Getenv("WE_FIXTURE_DATABASE")+"\x00"+schema)))
	err = db.QueryRow(ctx, `SELECT current_setting('fsync'),current_setting('synchronous_commit'),current_setting('full_page_writes')`).Scan(&a.Durability[0], &a.Durability[1], &a.Durability[2])
	if err == nil && a.Durability != [3]string{"on", "on", "on"} {
		return nil, errors.New("control requires durable PostgreSQL settings")
	}
	return a, err
}

func observeBoundary(ctx context.Context, db *pgx.Conn, sk *sink) (tally, time.Duration) {
	start := time.Now()
	var t tally
	must(db.QueryRow(ctx, `SELECT (SELECT count(*) FROM events), (SELECT count(*) FROM events WHERE accepted),
		count(*), count(*) FILTER(WHERE status IN ('succeeded','dead','cancelled')),
		count(*) FILTER(WHERE status='pending' AND next_attempt_at<=now()), count(*) FILTER(WHERE status='pending' AND next_attempt_at>now()),
		count(*) FILTER(WHERE status='running') FROM deliveries`).Scan(&t.Committed, &t.Accepted, &t.Admitted, &t.Terminal, &t.Due, &t.Delayed, &t.Running))
	t.Received = sk.requests.Load()
	t.ServiceNS = sk.serviceNS.Load()
	return t, time.Since(start)
}

func (a *accounting) finish(name string, elapsed, read time.Duration, intake intake, repeats int, prev, now tally) {
	delta := now
	delta.Committed -= prev.Committed
	delta.Accepted -= prev.Accepted
	delta.Admitted -= prev.Admitted
	delta.Terminal -= prev.Terminal
	delta.Received -= prev.Received
	delta.ServiceNS -= prev.ServiceNS
	a.Intervals = append(a.Intervals, interval{Name: name, Seconds: elapsed.Seconds(), ReadSeconds: read.Seconds(),
		AdmittedRate: float64(delta.Admitted) / elapsed.Seconds(), TerminalRate: float64(delta.Terminal) / elapsed.Seconds(),
		intake: intake, tally: delta, Deduplicated: repeats})
}

// Integrate receiver occupancy after the run so the live query and HTTP
// paths do no extra work. Before the healthy cut all requests use /hook.
func (a *accounting) accountOccupancy(byID map[string][]seen, timeout time.Duration, cuts []time.Time) {
	for _, requests := range byID {
		for _, r := range requests {
			end := r.Done
			if expiry := r.Arrived.Add(timeout); expiry.Before(end) {
				end = expiry
			}
			for p := range a.Intervals {
				from, to := r.Arrived, end
				if from.Before(cuts[p]) {
					from = cuts[p]
				}
				if to.After(cuts[p+1]) {
					to = cuts[p+1]
				}
				if to.After(from) {
					a.Intervals[p].OccupiedNS += to.Sub(from).Nanoseconds()
				}
			}
		}
	}
}

func repeatedIDs(ids []string) int {
	seen := map[string]bool{}
	for _, id := range ids {
		seen[id] = true
	}
	return len(ids) - len(seen)
}

func (a *accounting) checkAdmission() error {
	if len(a.Intervals) != 3 || a.OutageRefusals == nil || *a.OutageRefusals != a.Intervals[0].Refused["503/unavailable"] {
		return errors.New("503 refusal lacks an independent PostgreSQL outage observation")
	}
	for _, i := range a.Intervals {
		for reason, count := range i.Refused {
			if i.Name != "fault" || reason != "503/unavailable" || count <= 0 {
				return errors.New("unexpected admission refusal")
			}
		}
		if i.Deduplicated != 0 || i.Accepted != i.Admitted || i.Accepted != i.Committed {
			return errors.New("admission or one-to-one routing changed")
		}
	}
	return nil
}

// Reconstruct the six random behaviours from the seed and the observed draw
// count. After the switch to a healthy sink, every ordinary arrival gets OK.
func checkReceiver(r report) error {
	a := r.Accounting
	if a.SinkDraws == nil || *a.SinkDraws < 1 || *a.SinkDraws > 120*1200*maxAttempts || len(r.Concurrency) != 3 {
		return errors.New("missing or invalid sink draw count")
	}
	if a.AfterIntervals == nil || *a.AfterIntervals < 0 {
		return errors.New("missing post-cut receiver observation")
	}
	var intervalArrivals int64
	for _, i := range a.Intervals {
		intervalArrivals += i.Received
	}
	const rounds = 3
	c1 := r.Concurrency["/c1"].Requests
	ordinary := int64(r.Concurrency["/hook"].Requests) - 2*rounds
	// A queue that missed its live deadline can still deliver ordinary
	// traffic during the scripted rounds. Keep it outside the live intervals.
	if int64(*a.SinkDraws) > a.Intervals[0].Received || ordinary < intervalArrivals ||
		r.Concurrency["/late"].Requests != 2*rounds || c1 < 2*rounds ||
		r.SinkReqs != intervalArrivals+*a.AfterIntervals ||
		r.SinkReqs != ordinary+4*rounds+int64(c1) {
		return errors.New("receiver arrivals do not reconcile")
	}
	expected := map[string]int{"scripted_500": rounds, "scripted_ok_slow": rounds,
		"scripted_ok": rounds, "scripted_500_slow": rounds, "scripted_slow_ok": c1}
	rng := rand.New(rand.NewPCG(r.Seed, 7))
	for range *a.SinkDraws {
		expected[sinkBehaviour(rng.Float64())]++
	}
	expected["ok"] += int(ordinary) - *a.SinkDraws
	if len(expected) != 11 || !maps.Equal(expected, r.SinkFaults) {
		return errors.New("receiver behaviour does not match seeded draws and directed requests")
	}
	return nil
}

func checkIdentityAndSlots(r report) error {
	// These counts come from identities in the quiescent history. An
	// edited ingress summary cannot replace that independent census.
	required := map[string]int{"I1": r.Acked, "I2": r.Stored, "I3": r.Stored,
		"I16": int(r.SinkReqs) + 3 + r.Concurrency["/c1"].Requests - 1}
	seen := map[string]bool{}
	for _, c := range r.Checks {
		if seen[c.ID] {
			return errors.New("duplicate invariant observation")
		}
		seen[c.ID] = true
		if want, ok := required[c.ID]; ok {
			if c.Violations != 0 || c.Checked != want {
				return errors.New("identity or slot invariant disagrees with observed counts")
			}
			delete(required, c.ID)
		}
	}
	if len(required) != 0 || r.NotAcked != r.Sent-r.Acked || r.StoredNoAck != r.Stored-r.Acked {
		return errors.New("missing or inconsistent admission identity history")
	}
	return nil
}

// The repeated-control envelope is fixed before looking at a candidate.
// Each comparison is specific to a duration, schedule, and receiving fixture.
func checkReports(reports []report, controlCount int) error {
	if controlCount < 2 || controlCount > len(reports) {
		return errors.New("two independent controls required")
	}
	base := reports[0]
	type metricKey struct {
		phase   int
		measure string
	}
	type bounds struct{ min, max int }
	bands := map[metricKey]bounds{}
	allocations := map[string]bool{}
	for n, r := range reports {
		a := r.Accounting
		if a == nil || len(a.Intervals) != 3 || allocations[a.Allocation] {
			return errors.New("missing intervals or reused allocation")
		}
		for _, digest := range []string{a.Binary, a.Harness, a.Allocation} {
			if len(digest) != sha256.Size*2 {
				return errors.New("missing evidence digest")
			}
			if _, err := hex.DecodeString(digest); err != nil {
				return errors.New("invalid evidence digest")
			}
		}
		if a.Durability != [3]string{"on", "on", "on"} || r.Rate != 120 || r.Workers != 3 || r.Seed == 0 ||
			(r.Duration != "1m30s" && r.Duration != "20m0s") || r.Postgres == "" || a.Machine == "" {
			return errors.New("incomplete or changed control profile")
		}
		if (a.APITransport != "inherited" && a.APITransport != "peer-checked") || a.APITransport != base.Accounting.APITransport {
			return errors.New("unmatched or missing API transport")
		}
		if a.Harness != base.Accounting.Harness || r.Seed != base.Seed || r.Duration != base.Duration || r.Postgres != base.Postgres || a.Machine != base.Accounting.Machine ||
			(n < controlCount && a.Binary != base.Accounting.Binary) {
			return errors.New("unmatched control configuration")
		}
		if err := a.checkAdmission(); err != nil {
			return err
		}
		if err := checkReceiver(r); err != nil {
			return err
		}
		if err := checkIdentityAndSlots(r); err != nil {
			return err
		}
		allocations[a.Allocation] = true
		for path, limit := range map[string]int{"/hook": 32, "/late": 4, "/c1": 1} {
			m := r.Concurrency[path]
			if m.Limit != limit || m.Requests < m.Peak || m.Peak <= 0 || m.Peak > limit || m.OverLimit != 0 {
				return errors.New("missing or changed slot exposure")
			}
		}
		if r.Faults["SIGKILL postgres"] <= 0 || r.Faults["SIGKILL api"] <= 0 {
			return errors.New("missing API or PostgreSQL crash")
		}
		var stopped, killed bool
		for k := range r.Faults {
			stopped = stopped || strings.HasPrefix(k, "SIGSTOP worker-")
			killed = killed || strings.HasPrefix(k, "SIGKILL worker-")
		}
		if !stopped || !killed {
			return errors.New("missing worker fault")
		}
		checkBand := func(key metricKey, v int) error {
			b := bands[key]
			if n == controlCount && (v < b.min || v > b.max) {
				return errors.New("outside repeated-control envelope")
			}
			if n == 0 {
				b = bounds{v, v}
			} else {
				b = bounds{min(v, b.min), max(v, b.max)}
			}
			bands[key] = b
			return nil
		}
		for k := range r.Faults {
			if _, ok := base.Faults[k]; !ok {
				return errors.New("different injected faults")
			}
		}
		for k := range base.Faults {
			if r.Faults[k] <= 0 {
				return errors.New("missing injected fault")
			}
			if err := checkBand(metricKey{-1, k}, r.Faults[k]); err != nil {
				return err
			}
		}
		open := 0
		for p, i := range a.Intervals {
			open += i.Admitted - i.Terminal
			if open != i.Due+i.Delayed+i.Running || i.Due < 0 || i.Delayed < 0 || i.Running < 0 || i.Terminal < 0 || i.Received < 0 || i.ServiceNS < 0 {
				return errors.New("unreconciled boundary observation")
			}
			refusals := 0
			for _, count := range i.Refused {
				refusals += count
			}
			if i.Name != []string{"fault", "drain", "healthy"}[p] || i.Seconds <= 0 || i.Offered != i.Acknowledged+i.Unknown+refusals ||
				i.Accepted < i.Acknowledged ||
				i.Accepted > i.Offered || i.Unknown < 0 || i.Acknowledged < 0 || (p == 0 && (i.Admitted <= 0 || i.Offered != r.Sent || i.Acknowledged != r.Acked || i.Committed != r.Stored)) ||
				(p == 1 && i.Offered != 0) || (p == 2 && (i.Offered != 25 || i.Acknowledged != 25)) {
				return errors.New("incomplete or inconsistent admission observations")
			}
			for key, v := range map[string]int{"offered": i.Offered, "admitted": i.Admitted, "acknowledged": i.Acknowledged, "unknown": i.Unknown, "refused": refusals} {
				if err := checkBand(metricKey{p, key}, v); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func readReports(list string) ([]report, error) {
	paths := strings.Split(list, ",")
	var reports []report
	unique := map[[32]byte]bool{}
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return nil, errors.New("cannot open comparison report")
		}
		data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
		f.Close()
		digest := sha256.Sum256(data)
		if err != nil || len(data) > 1<<20 || unique[digest] {
			return nil, errors.New("invalid or repeated comparison input")
		}
		unique[digest] = true
		var r report
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, errors.New("invalid comparison report")
		}
		reports = append(reports, r)
	}
	return reports, nil
}

func checkControlFiles(list string) error {
	reports, err := readReports(list)
	if err != nil {
		return err
	}
	return checkReports(reports, len(reports))
}

func matchedAdmission(controls []report, candidate report) error {
	reports := append(append([]report{}, controls...), candidate)
	return checkReports(reports, len(controls))
}

func compareFiles(list string) error {
	reports, err := readReports(list)
	if err != nil {
		return err
	}
	if len(reports) < 3 {
		return errors.New("supply controls followed by a candidate")
	}
	return matchedAdmission(reports[:len(reports)-1], reports[len(reports)-1])
}

func printDatabaseSample(ctx context.Context, db *pgx.Conn, label string) {
	sample, err := recovery.Observe(ctx, db)
	if err != nil {
		fmt.Printf("database_sample %s unavailable\n", label)
		return
	}
	raw, err := json.Marshal(sample)
	must(err)
	fmt.Printf("database_sample %s %s\n", label, raw)
}
