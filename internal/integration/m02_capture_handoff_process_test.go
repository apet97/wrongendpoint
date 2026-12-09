//go:build unix

package integration

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/app"
	"github.com/apet97/wrongendpoint/internal/ingest"
	"github.com/apet97/wrongendpoint/internal/testutil"
	testfixture "github.com/apet97/wrongendpoint/internal/testutil/fixture"
)

func TestCaptureHandoffCrashAfterCommit(t *testing.T) {
	testCaptureHandoffCrashAfterCommit(t, false)
}

func TestContractObservationHandoffCrashAfterCommit(t *testing.T) {
	testCaptureHandoffCrashAfterCommit(t, true)
}

func testCaptureHandoffCrashAfterCommit(t *testing.T, customer bool) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	endpoint, u := f.endpoint(nil)
	watch := observer(f, endpoint, true)
	var contract string
	if customer {
		contract = importCustomer(t, f, `{"openapi":"3.1.0","paths":{"/":{"post":{"responses":{"200":{}}}}}}`)
		bindCustomer(f, contract, "capture", endpoint)
	}
	token := u[strings.LastIndexByte(u, '/')+1:]
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestM02CaptureChild$")
	cmd.Env = append(os.Environ(), "WE_M02_CAPTURE_CHILD_DB="+f.env.DBURL, "WE_M02_CAPTURE_CHILD_TOKEN="+token)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	scanner := bufio.NewScanner(pipe)
	if !scanner.Scan() || scanner.Text() != "capture committed with wake withheld" {
		t.Fatal("child did not reach the post-commit barrier")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("capture child did not terminate by kill")
	}
	var event string
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT id FROM events WHERE endpoint_id=$1 AND request_id='m02-crash-barrier'`, endpoint).Scan(&event); err != nil {
		t.Fatal(err)
	}
	workers := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	for range 3 {
		workers.App.Notifier.EventCommitted(f.c.Workspace, event)
	}
	testutil.Eventually(t, 5*time.Second, "crash-recovered admission work", func() bool {
		return countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1 AND observer_id=$2 AND revision=1 AND observed_at IS NOT NULL`, event, watch.Str("id")) == 2
	})
	if customer {
		rows := contractHistory(f, contract, "capture", 2)
		request := findObservation(t, rows, event, "request")
		if request.Revision != 1 || request.Finding.Outcome != "violation" || request.Finding.Operation != "POST /" {
			t.Fatalf("replayed wake did not recover the pinned request: %+v", request)
		}
	}
	if countRows(f, `SELECT count(*) FROM capture_observations WHERE event_id=$1`, event) != 2 {
		t.Fatal("replayed wakes introduced duplicate work")
	}
}

// The child stops on the first instruction after the admission commit. The
// callback that sends the event and job notifications has not run.
func TestM02CaptureChild(t *testing.T) {
	dbURL := os.Getenv("WE_M02_CAPTURE_CHILD_DB")
	if dbURL == "" {
		t.Skip("capture subprocess only")
	}
	if err := testfixture.CheckApplicationURL(t.Context(), dbURL); err != nil {
		t.Fatal("invalid allocated fixture schema")
	}
	cfg := testutil.BaseConfig(dbURL)
	cfg.Role = "api"
	a, err := app.New(t.Context(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), app.Options{SkipMigrate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	result := a.Ingest.Capture(t.Context(), os.Getenv("WE_M02_CAPTURE_CHILD_TOKEN"), &ingest.Request{
		Origin: "ingest", Method: "POST", Path: "/", RemoteAddr: "127.0.0.1", RequestID: "m02-crash-barrier", Body: []byte("crashed after commit"),
		AfterCommit: func(func()) {
			fmt.Println("capture committed with wake withheld")
			<-t.Context().Done()
		},
	})
	if result.Status != 200 {
		t.Fatal("child capture did not commit")
	}
}
