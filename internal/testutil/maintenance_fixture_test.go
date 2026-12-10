package testutil

import (
	"context"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/url"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/store"
)

func TestIndependentFixtureJanitors(t *testing.T) {
	ctx := t.Context()
	connect := func(uri string) *store.Store {
		pool, err := db.Connect(ctx, uri, 2)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return store.New(pool, nil, &config.Config{})
	}
	uri := NewDatabase(t)
	a, peer, b := connect(uri), connect(uri), connect(NewDatabase(t))
	// Two search paths can reach the same tables through different current schemas.
	for _, app := range []*store.Store{a, b} {
		if _, err := db.Migrate(ctx, app.Pool, BaseConfig(uri).SecretKey); err != nil {
			t.Fatal(err)
		}
	}
	alias, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	query := alias.Query()
	query.Set("search_path", "public,"+query.Get("search_path"))
	alias.RawQuery = query.Encode()
	aliasPeer := connect(alias.String())
	var calls int
	work := func(context.Context) error { calls++; return nil }
	ran, err := a.WithJanitorLock(ctx, func(context.Context) error {
		if ok, err := peer.WithJanitorLock(ctx, work); err != nil || ok {
			t.Fatalf("second janitor in same schema: ran=%v err=%v", ok, err)
		}
		if ok, err := aliasPeer.WithJanitorLock(ctx, work); err != nil || ok {
			t.Fatalf("janitor reaching same tables through another search path: ran=%v err=%v", ok, err)
		}
		if ok, err := b.WithJanitorLock(ctx, work); err != nil || !ok {
			t.Fatalf("independent fixture janitor: ran=%v err=%v", ok, err)
		}
		return nil
	})
	if err != nil || !ran || calls != 1 {
		t.Fatalf("maintenance callbacks: ran=%v calls=%d err=%v", ran, calls, err)
	}
	if ok, err := peer.WithJanitorLock(ctx, work); err != nil || !ok || calls != 2 {
		t.Fatalf("lock after release: ran=%v calls=%d err=%v", ok, calls, err)
	}
}

// Only the outer transaction's commit releases ReserveAlerts' transaction lock.
func TestIndependentFixtureAlertReservations(t *testing.T) {
	start := func() (*Env, *Client) {
		e := Start(t, Options{Config: func(c *config.Config) { c.Role = "api" }})
		return e, e.Setup()
	}
	a, clientA := start()
	b, clientB := start()
	dest := clientB.Post("/destinations", map[string]any{"name": "fixture", "url": b.BaseURL}).Want(201).Str("id")
	id := clientB.Post("/alert-rules", map[string]any{
		"name": "due", "kind": "dead_letters_over", "destination_id": dest,
		"format": "generic", "threshold": 0, "cooldown_seconds": 120, "enabled": true,
	}).Want(201).Str("id")
	ctx := t.Context()
	err := a.App.Store.LockedEdit(ctx, "workspaces", clientA.Workspace, "", "", func(txCtx context.Context) error {
		if _, err := a.App.Store.ReserveAlerts(txCtx, false); err != nil {
			return err
		}
		if _, err := b.App.Store.ReserveAlerts(ctx, false); err != nil {
			return err
		}
		var evaluated bool
		if err := b.App.Pool.QueryRow(ctx, "select next_check > created_at from alert_rules where id=$1", id).Scan(&evaluated); err != nil {
			return err
		}
		if !evaluated {
			t.Error("independent alert rule was due but not evaluated")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestFixtureUnrelatedWaiterDoesNotReleaseBarrier(t *testing.T) {
	ctx := t.Context()
	pool := func() *pgxpool.Pool {
		p, err := db.Connect(ctx, NewDatabase(t), 4)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		if _, err := p.Exec(ctx, "create table fixture_waiter(id int primary key); insert into fixture_waiter values (1)"); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a, b := pool(), pool()
	hold := func(p *pgxpool.Pool) pgx.Tx {
		tx, err := p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		if _, err = tx.Exec(ctx, "select * from fixture_waiter for update"); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	first, other := hold(a), hold(b)
	done := make(chan error, 1)
	go func() { _, err := b.Exec(ctx, "update fixture_waiter set id=id"); done <- err }()
	Eventually(t, 5*time.Second, "the second schema's writer to block", func() bool { n, err := BlockedQueries(ctx, b, other, "%fixture_waiter%"); return err == nil && n == 1 })
	if n, err := BlockedQueries(ctx, a, first, "%fixture_waiter%"); err != nil || n != 0 {
		t.Fatal("foreign wait satisfied the first barrier")
	}
	if err := other.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
