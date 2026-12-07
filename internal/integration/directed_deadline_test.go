//go:build unix

package integration

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/bench/recovery"
	pgfixture "github.com/apet97/wrongendpoint/internal/testutil/fixture"
)

func TestDirectedStalledDockerDiagnostic(t *testing.T) {
	raw := os.Getenv("WE_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("requires PostgreSQL fixture")
	}
	fixtureURL, err := pgfixture.URL(raw)
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("DOCKER_HOST", "")
	t.Setenv("WE_FIXTURE_CONTAINER_ID", id)
	t.Setenv("WE_TEST_DOCKER_INSPECT", fmt.Sprintf(`[%q,%q,[{"HostIP":"127.0.0.1","HostPort":%q}]]`,
		id, os.Getenv("WE_FIXTURE_OWNER"), fixtureURL.Port()))
	const docker = `#!/bin/sh
if [ "$1" = "$WE_TEST_DOCKER_STALL" ]; then
    : > "$WE_TEST_DOCKER_MARKER"
    exec /bin/sleep 6
fi
case "$1" in
context) printf 'unix:///fixture.sock\n';;
inspect) printf '%s\n' "$WE_TEST_DOCKER_INSPECT";;
*) exit 77;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(docker), 0700); err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"context", "inspect", "exec"} {
		t.Run(stage, func(t *testing.T) {
			conn, err := pgfixture.Open(t.Context(), raw, false)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(t.Context())
			marker := filepath.Join(t.TempDir(), "docker-started")
			t.Setenv("WE_TEST_DOCKER_STALL", stage)
			t.Setenv("WE_TEST_DOCKER_MARKER", marker)

			started := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			sample, err := recovery.Observe(ctx, conn)
			elapsed := time.Since(started)
			if _, err := os.Stat(marker); err != nil {
				t.Fatal("diagnostic did not reach the stalled Docker command")
			}
			// Require the caller's deadline to take effect before the longer device budget.
			if elapsed > 1750*time.Millisecond {
				t.Fatalf("diagnostic delayed teardown for %s", elapsed)
			}
			if err != nil || sample.At.IsZero() || sample.Bytes <= 0 || len(sample.DeviceIO) != 0 ||
				!slices.Contains(sample.Missing, "device_disk_io") {
				t.Fatalf("diagnostic lost the database observation or misreported device I/O: %+v, %v", sample, err)
			}
		})
	}
}

func TestDirectedBlockedReadDeadline(t *testing.T) {
	raw := os.Getenv("WE_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("requires PostgreSQL fixture")
	}
	conn, err := pgfixture.Open(t.Context(), raw, false)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	n := 0
	last, err := pollDirectedDrain(ctx, time.Millisecond, func(ctx context.Context) (directedCounts, error) {
		n++
		if n == 1 {
			return directedCounts{Due: 1}, nil
		}
		_, err := conn.Exec(ctx, "SELECT pg_sleep(30)")
		return directedCounts{}, err
	}, func(context.Context, directedSample) (bool, error) { return false, nil })
	if err == nil || n != 2 || last == nil || last.counts != (directedCounts{Due: 1}) || last.at.Before(started) {
		t.Fatalf("blocked observation failed to preserve the last sample: reads=%d last=%+v err=%v", n, last, err)
	}
	if time.Since(started) > 3*time.Second {
		t.Fatal("blocked PostgreSQL read outlasted the drain budget")
	}
}

func TestDirectedShutdownUnresponsiveChild(t *testing.T) {
	if os.Getenv("WE_TEST_DIRECTED_IGNORE_TERM") == "1" {
		signal.Ignore(syscall.SIGTERM)
		fmt.Print("ready")
		for {
			time.Sleep(time.Hour)
		}
	}
	out, ready, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	defer ready.Close()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDirectedShutdownUnresponsiveChild$")
	cmd.Env = append(os.Environ(), "WE_TEST_DIRECTED_IGNORE_TERM=1")
	cmd.Stdout = ready
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	ready.Close()
	reaped := make(chan struct{})
	var childExit error
	go func() {
		childExit = cmd.Wait()
		close(reaped)
	}()
	if err := out.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var marker [5]byte
	if _, err := io.ReadFull(out, marker[:]); err != nil || string(marker[:]) != "ready" {
		t.Fatalf("test child never armed its signal handler: %v", err)
	}
	forced, err := stopDirectedProcesses([]*exec.Cmd{cmd}, reaped, 50*time.Millisecond)
	if err != nil || !forced {
		t.Fatalf("SIGTERM-resistant child was not killed and reaped: forced=%v err=%v", forced, err)
	}
	if childExit == nil || !cmd.ProcessState.Sys().(syscall.WaitStatus).Signaled() ||
		cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("unexpected test child exit: %v", childExit)
	}
}
