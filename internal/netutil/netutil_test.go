package netutil

import (
	"net/http"
	"net/netip"
	"testing"
)

func TestClientIP(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("10.0.0.5/32")}
	cases := []struct {
		name, peer string
		xff        []string
		want       string
	}{
		{"no proxy configured for this peer", "198.51.100.7:4000", []string{"203.0.113.9"}, "198.51.100.7"},
		{"trusted proxy, public client", "172.25.0.3:4000", []string{"203.0.113.9"}, "203.0.113.9"},
		{"spoofed left entries are ignored", "172.25.0.3:4000", []string{"1.2.3.4, 203.0.113.9"}, "203.0.113.9"},
		{"two trusted proxies", "172.25.0.3:4000", []string{"203.0.113.9, 10.0.0.5"}, "203.0.113.9"},
		{"several header lines", "172.25.0.3:4000", []string{"203.0.113.9", "10.0.0.5"}, "203.0.113.9"},
		{"client inside the trusted network", "172.25.0.3:4000", []string{"172.25.0.1"}, "172.25.0.1"},
		{"chain of trusted addresses: the first is the client", "172.25.0.3:4000", []string{"172.20.0.9, 10.0.0.5"}, "172.20.0.9"},
		{"trusted proxy without the header", "172.25.0.3:4000", nil, "172.25.0.3"},
		{"garbage in the header", "172.25.0.3:4000", []string{"unknown, , not-an-ip"}, "172.25.0.3"},
		{"IPv4-mapped peer", "[::ffff:172.25.0.3]:4000", []string{"203.0.113.9"}, "203.0.113.9"},
		{"IPv6 client", "172.25.0.3:4000", []string{"2001:db8::1"}, "2001:db8::1"},
	}
	for _, c := range cases {
		r, _ := http.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.peer
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := ClientIP(r, trusted); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}
