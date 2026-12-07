//go:build unix

package integration

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"testing"

	"github.com/apet97/wrongendpoint/internal/app"
	"github.com/apet97/wrongendpoint/internal/config"
	pgfixture "github.com/apet97/wrongendpoint/internal/testutil/fixture"
)

type poolCost struct {
	Acquires int64 `json:"acquires"`
	Waited   int64 `json:"waited"`
	WaitNS   int64 `json:"wait_ns"`
	Canceled int64 `json:"canceled"`
}

// The separate diagnostic uses the checkout's real worker role and reads
// pgxpool's cumulative counters before pool close. A frozen executable need
// not implement this observer. TestDirectedDrain always uses the selected
// executable for all three workers.
func TestDirectedPoolWait(t *testing.T) {
	if os.Getenv("WE_TEST_POOL_WORKER") != "1" {
		runDirectedDrain(t, true)
		return
	}
	cfg, err := config.Load()
	if err != nil || cfg.Role != "worker" {
		t.Fatal("invalid pool probe configuration")
	}
	cfg.DatabaseURL, err = pgfixture.ApplicationURL(t.Context(), cfg.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()
	a, err := app.New(ctx, cfg, app.NewLogger(cfg), app.Options{})
	if err != nil {
		t.Fatal("cannot start pool probe worker")
	}
	defer a.Close()
	if err := a.Run(ctx); err != nil {
		t.Fatal("pool probe worker failed")
	}
	s := a.Pool.Stat()
	f := os.NewFile(3, "fixture pool counters")
	if f == nil {
		t.Fatal("missing pool counter descriptor")
	}
	defer f.Close()
	err = json.NewEncoder(f).Encode(poolCost{s.AcquireCount(), s.EmptyAcquireCount(), s.EmptyAcquireWaitTime().Nanoseconds(), s.CanceledAcquireCount()})
	if err != nil {
		t.Fatal(err)
	}
}

func poolProbeWorker(t *testing.T, env []string) (*exec.Cmd, *os.File) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDirectedPoolWait$", "-test.count=1")
	cmd.Env = append(env, "WE_TEST_POOL_WORKER=1", "WE_FIXTURE_DATABASE="+os.Getenv("WE_FIXTURE_DATABASE"), "WE_FIXTURE_OWNER="+os.Getenv("WE_FIXTURE_OWNER"))
	f, err := os.CreateTemp(t.TempDir(), "pool-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	cmd.ExtraFiles = []*os.File{f}
	return cmd, f
}

func readPoolCost(f *os.File) (c poolCost, err error) {
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return
	}
	err = json.NewDecoder(io.LimitReader(f, 512)).Decode(&c)
	if err == nil && (c.Acquires <= 0 || c.Waited < 0 || c.Waited > c.Acquires || c.WaitNS < 0 || c.Canceled < 0) {
		err = errors.New("invalid worker pool observation")
	}
	return
}
