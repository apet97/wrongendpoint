package integration

import (
	"context"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"testing"
	"time"
)

func TestAlertWorkerRechecksNetworkAndDestinationPolicy(t *testing.T) {
	for _, mode := range []string{"strict", "paused", "unverified"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
			sink := newSink(t)
			id := f.destination("notify", sink.URL, nil)
			ctx := context.Background()
			if _, err := f.env.App.Pool.Exec(ctx, `update destination_state set consecutive_failures=3 where destination_id=$1`, id); err != nil {
				t.Fatal(err)
			}
			if _, err := f.env.App.Pool.Exec(ctx, `update destinations set paused=$2,verified_at=null where id=$1`, id, mode == "paused"); err != nil {
				t.Fatal(err)
			}
			f.c.Post("/alert-rules", map[string]any{"name": "guard", "kind": "destination_failing", "subject_destination_id": id, "destination_id": id, "threshold": 1, "cooldown_seconds": 60, "format": "generic", "enabled": true}).Want(201)
			testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) {
				c.Role = "worker"
				if mode == "unverified" {
					c.DestinationVerification = "required"
				}
				if mode == "strict" {
					c.Outbound.Mode = "strict"
				}
			}})
			testutil.Eventually(t, 4*time.Second, "blocked alert history", func() bool {
				v := f.c.Get("/alert-history").Want(200).Items()
				return len(v) == 1 && v[0]["outcome"] == "blocked"
			})
			if sink.Count() != 0 {
				t.Fatal("blocked alert reached destination")
			}
		})
	}
}
