package integration

import (
	"bytes"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/jackc/pgx/v5"
)

func TestGatewayLegacyVolatileForwardUpgrade(t *testing.T) {
	ctx := t.Context()
	legacy, start := legacyUpgradeFixture(t, 55)
	ws, ep, dest, route, token := ids.New(), ids.New(), ids.New(), ids.New(), ids.Token(20)
	sink := newSink(t)
	sink.setHandler(func(n int, _ received) (int, string, time.Duration) {
		if n == 1 {
			return 503, "retry", 0
		}
		return 204, "", 0
	})
	err := pgx.BeginFunc(ctx, legacy, func(tx pgx.Tx) error {
		for _, insert := range []struct {
			query string
			args  []any
		}{
			{"INSERT INTO workspaces(id,name) VALUES($1,'baseline gateway')", []any{ws}},
			{"INSERT INTO workspace_usage(workspace_id) VALUES($1)", []any{ws}},
			{"INSERT INTO endpoints(id,workspace_id,name,token) VALUES($1,$2,'baseline endpoint',$3)", []any{ep, ws, token}},
			{`INSERT INTO destinations(id,workspace_id,name,url,verification_code,retry_policy)
			    VALUES($1,$2,'baseline receiver',$3,'baseline fixture',$4)`, []any{dest, ws, sink.URL, fastRetry(2)}},
			{"INSERT INTO destination_state(destination_id,workspace_id) VALUES($1,$2)", []any{dest, ws}},
			{`INSERT INTO routes(id,workspace_id,endpoint_id,name,filter,transform) VALUES($1,$2,$3,'volatile route',
				jsonb_build_object('expression', 'now() > timestamp(0)'::text),jsonb_build_object('body_expression', 'uuid()'::text))`, []any{route, ws, ep}},
			{"INSERT INTO route_destinations(route_id,destination_id,workspace_id) VALUES($1,$2,$3)", []any{route, dest, ws}},
		} {
			if _, err := tx.Exec(ctx, insert.query, insert.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	env := start()
	var profile, mode string
	var revision int
	if err := env.App.Pool.QueryRow(ctx, "SELECT cel_mode,gateway->>'mode',revision FROM routes WHERE id=$1", route).Scan(&profile, &mode, &revision); err != nil ||
		profile != "legacy-route-v1" || mode != "single" || revision != 1 {
		t.Fatalf("baseline policy changed on upgrade: %s %s %d %v", profile, mode, revision, err)
	}
	status, event := send(t, env.BaseURL+"/in/"+token, "{}", nil)
	if status != 200 || event == "" {
		t.Fatal("baseline capture did not route")
	}
	testutil.Eventually(t, 8*time.Second, "first upgraded delivery and retry", func() bool { return sink.Count() == 2 })
	got := sink.Requests()
	if !bytes.Equal(got[0].Body, got[1].Body) || got[0].DeliveryID != got[1].DeliveryID {
		t.Fatal("legacy retry lost pinned bytes")
	}
}
