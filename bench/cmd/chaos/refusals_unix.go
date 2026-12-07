//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"sort"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The tuples hold the offer number, start and observed final refusal; or
// the crash index, probe start, probe end and outcome. Times are monotonic
// nanoseconds from load start. No request data is retained.
type timedRefusal [3]int64
type timedProbe [4]int64

// Crash tuples contain the epoch, kill start/end, verified stop observation
// (zero if unavailable) and restart start/end. Refusal details hold body
// completion time and the bounded ingest stage for the same offer position.
type timedCrash [6]int64
type refusalDetail [2]int64
type outageWindow struct{ start, end int64 }

const (
	probeUnknown = iota
	probeDown
	probeReady
)

const (
	refusalStageUnknown = iota
	refusalStageConfig
	refusalStageIPPolicy
	refusalStageStorage
)

const outageProbeInterval = 10 * time.Millisecond

func probeOutcome(err error) int64 {
	switch {
	case err == nil:
		return probeReady
	case databaseDown(err):
		return probeDown
	default:
		return probeUnknown
	}
}

func databaseDown(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == "57P01" || pg.Code == "57P02" || pg.Code == "57P03"
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func probeDatabase(ctx context.Context, config *pgx.ConnConfig) error {
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	return conn.Ping(ctx)
}

// The first probe must finish before a credited offer starts, and a later
// probe must start after the refusal. A positive or indeterminate observation
// breaks the window. The first readiness observation after loss closes the
// epoch permanently.
func outageWindows(probes []timedProbe) ([]outageWindow, error) {
	var windows []outageWindow
	var crash, firstFailure, lastEnd int64
	var sawFailure, recovered bool
	for _, p := range probes {
		if p[0] < crash || p[0] <= 0 || p[1] <= 0 || p[1] < lastEnd || p[2] < p[1] || p[3] < probeUnknown || p[3] > probeReady {
			return nil, errors.New("invalid PostgreSQL probe timeline")
		}
		if p[0] != crash {
			crash, firstFailure, sawFailure, recovered = p[0], 0, false, false
		} else if p[1]-lastEnd > (2 * outageProbeInterval).Nanoseconds() {
			firstFailure = 0
		}
		lastEnd = p[2]
		if recovered {
			return nil, errors.New("PostgreSQL probe continued after observed recovery")
		}
		if p[3] != probeDown {
			firstFailure = 0
			recovered = p[3] == probeReady && sawFailure
			continue
		}
		sawFailure = true
		if firstFailure == 0 {
			firstFailure = p[2]
		} else if last := len(windows) - 1; last >= 0 && windows[last].start == firstFailure {
			windows[last].end = p[1]
		} else {
			windows = append(windows, outageWindow{firstFailure, p[1]})
		}
	}
	return windows, nil
}

// Check independently while the fixture is in its existing dwell. A log
// message, an in-progress kill, or an auto-restarting container supplies
// no continuous downtime evidence.
func observeStoppedContainer(ctx context.Context, id string, origin time.Time) int64 {
	ctx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "inspect", "--type", "container",
		"--format", "{{.State.Status}} {{.State.ExitCode}} {{.HostConfig.RestartPolicy.Name}}", id).Output()
	if err != nil || string(out) != "exited 137 no\n" {
		return 0
	}
	return time.Since(origin).Nanoseconds()
}

func corroboratedWindows(probes []timedProbe, crashes []timedCrash) ([]outageWindow, error) {
	windows, err := outageWindows(probes)
	if err != nil {
		return nil, err
	}
	var lastEpoch, lastRestart int64
	for _, c := range crashes {
		if c[0] <= lastEpoch || c[1] <= lastRestart || c[2] < c[1] || c[4] <= c[2] || c[5] < c[4] ||
			(c[3] != 0 && (c[3] < c[2] || c[3] >= c[4])) {
			return nil, errors.New("invalid PostgreSQL crash timeline")
		}
		lastEpoch, lastRestart = c[0], c[5]
		if c[3] == 0 {
			continue
		}
		for _, p := range probes {
			if p[3] == probeReady && p[1] < c[4] && p[2] > c[3] {
				return nil, errors.New("PostgreSQL readiness conflicts with confirmed stop")
			}
		}
		windows = append(windows, outageWindow{c[3], c[4]})
	}
	// Union only positively observed, overlapping intervals. A request
	// merely intersecting the uncertain start or recovery edge is ineligible.
	sort.Slice(windows, func(i, j int) bool { return windows[i].start < windows[j].start })
	merged := windows[:0]
	for _, w := range windows {
		if last := len(merged) - 1; last >= 0 && w.start <= merged[last].end {
			merged[last].end = max(merged[last].end, w.end)
		} else {
			merged = append(merged, w)
		}
	}
	return merged, nil
}

func observeOutage(ctx context.Context, config *pgx.ConnConfig, origin time.Time, crash int64) []timedProbe {
	probes := make([]timedProbe, 0, 256)
	sawFailure := false
	tick := time.NewTicker(outageProbeInterval)
	defer tick.Stop()
	for ctx.Err() == nil {
		probeCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		start := time.Since(origin).Nanoseconds()
		outcome := probeOutcome(probeDatabase(probeCtx, config))
		end := time.Since(origin).Nanoseconds()
		cancel()
		probes = append(probes, timedProbe{crash, start, end, outcome})
		if sawFailure && outcome == probeReady {
			break
		}
		sawFailure = sawFailure || outcome == probeDown
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	return probes
}

func witnessedRefusals(refusals []timedRefusal, windows []outageWindow) int {
	confirmed := 0
	for _, r := range refusals {
		i := sort.Search(len(windows), func(i int) bool { return windows[i].end >= r[2] })
		if i < len(windows) && r[1] >= windows[i].start {
			confirmed++
		}
	}
	return confirmed
}

func (r *timedRefusal) UnmarshalJSON(data []byte) error {
	return decodeTimingTuple(data, r[:])
}

func (p *timedProbe) UnmarshalJSON(data []byte) error {
	return decodeTimingTuple(data, p[:])
}

func (c *timedCrash) UnmarshalJSON(data []byte) error {
	return decodeTimingTuple(data, c[:])
}

func (r *refusalDetail) UnmarshalJSON(data []byte) error {
	return decodeTimingTuple(data, r[:])
}

func decodeTimingTuple(data []byte, dest []int64) error {
	var values []*int64
	if err := json.Unmarshal(data, &values); err != nil || len(values) != len(dest) {
		return errors.New("invalid timing tuple")
	}
	for i, value := range values {
		if value == nil {
			return errors.New("missing timing value")
		}
		dest[i] = *value
	}
	return nil
}
