package integration

import (
	"bytes"
	"context"
	"github.com/apet97/wrongendpoint/internal/metrics"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"net/netip"
	"testing"
)

func deniedIPCount(t *testing.T) float64 {
	t.Helper()
	m, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range m {
		if f.GetName() == "wrongendpoint_ingest_requests_total" {
			for _, s := range f.Metric {
				for _, l := range s.Label {
					if l.GetName() == "result" && l.GetValue() == "ip_not_allowed" {
						return s.GetCounter().GetValue()
					}
				}
			}
		}
	}
	return 0
}
func TestEndpointIPAllowlistUsesTrustedClientAndStoresNothingOnDenial(t *testing.T) {
	for _, trusted := range []bool{false, true} {
		name := "direct"
		if trusted {
			name = "proxy"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) {
				if trusted {
					c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
				}
			}})
			ep, url := f.endpoint(nil)
			path := "/endpoints/" + ep
			member := invite(t, f.env, f.c, "sender-policy@example.invalid", "member")
			ranges := map[string]any{"ip_allowlist": []string{"192.0.2.34/24", "2001:db8::1/32"}}
			member.Patch(path, ranges).Want(403)
			f.c.Patch(path, map[string]any{"ip_allowlist": []string{"not-a-prefix"}}).Want(422)
			f.c.Patch(path+"?dry_run=true", ranges).Want(200)
			post := func(ip string, n int, want int) {
				t.Helper()
				h := map[string]string{}
				if ip != "" {
					h["X-Forwarded-For"] = ip
				}
				resp, _ := raw(t, "POST", url, bytes.Repeat([]byte("x"), n), h)
				if resp.StatusCode != want {
					t.Fatalf("status %d want %d", resp.StatusCode, want)
				}
				if want == 403 && resp.Header.Get("X-Wrongendpoint-Event-Id") != "" {
					t.Fatal("denial returned an event id")
				}
			}
			post("", 1, 200)
			f.c.Patch(path, ranges).Want(200)
			items := f.c.Get(path).Want(200).Map()["ip_allowlist"].([]any)
			if len(items) != 2 || items[0] != "192.0.2.0/24" || items[1] != "2001:db8::/32" {
				t.Fatal(items)
			}
			ctx := context.Background()
			count := func() int {
				t.Helper()
				var n int
				if err := f.env.App.Pool.QueryRow(ctx, `select count(*) from events where endpoint_id=$1`, ep).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := count()
			metric := deniedIPCount(t)
			post("203.0.113.4", 1, 403)
			post("203.0.113.4", (1<<20)+1, 403)
			f.c.Post(path+"/send", map[string]string{"body": "synthetic"}).Want(403)
			if count() != before || deniedIPCount(t)-metric != 3 {
				t.Fatal("denied requests stored or not counted exactly once")
			}
			if trusted {
				post("192.0.2.255", 1, 200)
				post("2001:db8::ff", 1, 200)
				post("192.0.3.0", 1, 403)
			} else {
				post("192.0.2.1", 1, 403)
			}
			f.c.Patch(path, map[string]any{"ip_allowlist": []string{}}).Want(200)
			post("", 1, 200)
		})
	}
}
