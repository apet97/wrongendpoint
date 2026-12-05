package integration

import (
	"context"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"testing"
	"time"
)

func TestCaptureWaitsForEncryptionPolicyCommit(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, url := f.endpoint(nil)
	send(t, url, "warm cache", nil)
	ctx := context.Background()
	tx, e := f.env.App.Pool.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `update workspaces set encrypt_events=true where id=$1`, f.c.Workspace); e != nil {
		t.Fatal(e)
	}
	var pid int32
	if e = tx.QueryRow(ctx, `select pg_backend_pid()`).Scan(&pid); e != nil {
		t.Fatal(e)
	}
	done := make(chan string, 1)
	go func() { _, id := send(t, url, "private-while-enabling", nil); done <- id }()
	testutil.Eventually(t, 3*time.Second, "capture waiting for workspace policy lock", func() bool {
		var blocked bool
		return f.env.App.Pool.QueryRow(ctx, `select exists(select 1 from pg_stat_activity where datname=current_database() and $1=any(pg_blocking_pids(pid)))`, pid).Scan(&blocked) == nil && blocked
	})
	if e = tx.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	id := <-done
	if !f.c.Get("/events/" + id).Want(200).Map()["payload_sealed"].(bool) {
		t.Fatal("capture used stale policy")
	}
	mock := f.c.Post("/mocks", map[string]string{"name": "sealed mock"}).Want(201)
	resp, _ := raw(t, "POST", mock.Str("url")+"/record?field=secret-mock-value", []byte(`{"text":"sealed-mock-body"}`), nil)
	if resp.StatusCode == 500 {
		t.Fatal("mock failed")
	}
	v := f.c.Post("/mocks/"+mock.Str("id")+"/verify", map[string]any{"exactly": 1, "conditions": map[string]any{"expression": `query.field == "secret-mock-value"`}}).Want(200)
	if v.Map()["passed"] != true {
		t.Fatal("mock verification did not open the sealed row")
	}
	if len(f.c.Get("/events?q=secret-mock-value").Want(200).Items()) != 0 {
		t.Fatal("sealed mock query was indexed")
	}
}
