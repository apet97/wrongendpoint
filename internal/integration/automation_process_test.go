//go:build unix

package integration

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	pgfixture "github.com/apet97/wrongendpoint/internal/testutil/fixture"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func killAutomationChild(t *testing.T, testName, barrier string, env ...string) {
	t.Helper()
	killAutomationChildWhenReady(t, testName, barrier, "", nil, env...)
}

func killAutomationChildWhenReady(t *testing.T, testName, barrier, ready string, start func(), env ...string) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-test.run=^"+testName+"$")
	cmd.Env = append(os.Environ(), env...)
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
	if start != nil {
		if !scanner.Scan() || scanner.Text() != ready {
			t.Fatal("subprocess did not become ready")
		}
		start()
	}
	if !scanner.Scan() || scanner.Text() != barrier {
		t.Fatal("subprocess did not reach the committed boundary")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("subprocess did not terminate by kill")
	}
}

func TestGatewayAggregateCommittedMemberSurvivesCaptureProcessLoss(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	ep, url := f.endpoint(nil)
	f.route(ep, []string{dest}, map[string]any{"gateway": api.GatewayPolicy{Mode: "count", Key: "'group'", WindowSeconds: 300}})
	killAutomationChild(t, "TestM02CaptureChild", "capture committed with wake withheld", "WE_M02_CAPTURE_CHILD_DB="+f.env.DBURL,
		"WE_M02_CAPTURE_CHILD_TOKEN="+url[strings.LastIndexByte(url, '/')+1:])
	if countRows(f, "SELECT count(*) FROM gateway_dispositions WHERE disposition='admitted'") != 1 {
		t.Fatal("membership was not committed")
	}
	sqlExec(f, "UPDATE gateway_groups SET window_end=now()-interval '1 second'")
	automationWorker(t, f, delivery.Config{})
	item := mustReceive(t, sink)
	if !strings.Contains(string(item.Body), `"count":1`) || countRows(f, "SELECT count(*) FROM deliveries WHERE trigger='gateway'") != 1 {
		t.Fatal("closure did not recover the committed membership")
	}
}

func TestWorkflowJoinRecoversAfterWorkerProcessLoss(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	w := createWorkflow(f, api.WorkflowStep{ID: "left", Kind: "branch", When: "true"}, api.WorkflowStep{ID: "right", Kind: "branch", When: "true"},
		api.WorkflowStep{ID: "join", Kind: "join", After: []string{"left", "right"}}, api.WorkflowStep{ID: "send", Kind: "http", DestinationID: dest, After: []string{"join"}})
	run := runWorkflow(f, f.c, w, "join-crash", nil)
	killAutomationChild(t, "TestM06JoinChild", "join dependencies committed", "WE_M06_JOIN_DB="+f.env.DBURL, "WE_M06_JOIN_ID="+run.ID)
	automationWorker(t, f, delivery.Config{})
	automationWorker(t, f, delivery.Config{})
	mustReceive(t, sink)
	workflowState(f, run.ID, "succeeded")
	if countRows(f, "SELECT count(*) FROM workflow_steps WHERE run_id=$1 AND step_id='join' AND status='succeeded'", run.ID) != 1 ||
		countRows(f, "SELECT count(*) FROM deliveries WHERE trigger='workflow'") != 1 {
		t.Fatal("recovery fired the join twice")
	}
}

func TestM06JoinChild(t *testing.T) {
	raw := os.Getenv("WE_M06_JOIN_DB")
	if raw == "" {
		t.Skip("join subprocess only")
	}
	if err := pgfixture.CheckApplicationURL(t.Context(), raw); err != nil {
		t.Fatal("invalid isolated schema")
	}
	pool, err := db.Connect(t.Context(), raw, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := store.New(pool, nil, testutil.BaseConfig(raw))
	for range 2 {
		if err := s.AdvanceWorkflows(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var steps, join int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE step_id IN ('left','right') AND status='succeeded'),
		count(*) FILTER (WHERE step_id='join') FROM workflow_steps WHERE run_id=$1`, os.Getenv("WE_M06_JOIN_ID")).Scan(&steps, &join); err != nil || steps != 2 || join != 0 {
		t.Fatal("did not reach the join settlement boundary")
	}
	fmt.Println("join dependencies committed")
	<-t.Context().Done()
}

func TestWorkflowCaptureSurvivesIngressProcessLoss(t *testing.T) {
	f := automationAPI(t)
	dest, sink := automationSink(t, f, nil)
	ep, u := f.endpoint(nil)
	w := createWorkflow(f, api.WorkflowStep{ID: "captured", Kind: "http", DestinationID: dest})
	saveWorkflowTrigger(f, w, ep, true, false)
	killAutomationChild(t, "TestM02CaptureChild", "capture committed with wake withheld", "WE_M02_CAPTURE_CHILD_DB="+f.env.DBURL,
		"WE_M02_CAPTURE_CHILD_TOKEN="+u[strings.LastIndexByte(u, '/')+1:])
	if countRows(f, "SELECT count(*) FROM workflow_capture_starts WHERE consumed_at IS NULL") != 1 {
		t.Fatal("capture eligibility was lost at process exit")
	}
	worker := automationWorker(t, f, delivery.Config{})
	automationWorker(t, f, delivery.Config{})
	worker.App.Notifier.JobsQueued()
	worker.App.Notifier.JobsQueued()
	mustReceive(t, sink)
	testutil.Eventually(t, 6*time.Second, "one workflow after capture loss", func() bool {
		return countRows(f, "SELECT count(*) FROM workflow_runs WHERE source='capture' AND status='succeeded'") == 1
	})
	if countRows(f, "SELECT count(*) FROM deliveries WHERE trigger='workflow'") != 1 {
		t.Fatal("duplicate wakes reproduced the effect")
	}
}
