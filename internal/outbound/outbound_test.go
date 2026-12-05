package outbound

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestCheckAddrStrict(t *testing.T) {
	p := &Policy{Mode: "strict"}
	blocked := []string{
		"127.0.0.1", "127.255.255.254", "10.0.0.1", "172.16.0.1", "172.31.255.255", "192.168.1.1", "169.254.169.254", "169.254.0.1",
		"100.64.0.1", "100.100.100.200", "0.0.0.0", "0.1.2.3", "224.0.0.1", "239.255.255.255", "240.0.0.1", "255.255.255.255",
		"192.0.2.1", "198.51.100.7", "203.0.113.9", "198.18.0.1", "192.0.0.192", "192.88.99.1", "168.63.129.16",
		"::1", "::", "fe80::1", "fc00::1", "fd00:ec2::254", "fd12:3456::1", "ff02::1", "2001:db8::1", "fec0::1", "100::1",
		"::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:169.254.169.254", // IPv4-mapped
		"64:ff9b::7f00:1", "64:ff9b::a00:1", "64:ff9b::a9fe:a9fe", // NAT64 of 127.0.0.1, 10.0.0.1, 169.254.169.254
		"2002:7f00:1::", "2002:a00:1::1", "2002:c0a8:101::", // 6to4 of 127.0.0.1, 10.0.0.1, 192.168.1.1
		"::127.0.0.1", "::10.0.0.1", // IPv4-compatible
		"2001::1", // Teredo range
		"64:ff9b:1::1",
		// IPv4-translated (SIIT, RFC 6145) and other IPv6 space outside 2000::/3. A
		// translator can route ::ffff:0:7f00:1 to 127.0.0.1. Found by the review.
		"::ffff:0:7f00:1", "::ffff:0:a00:1", "::ffff:0:a9fe:a9fe", "::1:7f00:1", "1::", "4000::1", "::ffff:ffff:7f00:1",
	}
	for _, s := range blocked {
		if err := p.CheckAddr(netip.MustParseAddr(s)); err == nil {
			t.Errorf("%s must be blocked in strict mode", s)
		}
	}
	allowed := []string{"1.1.1.1", "8.8.8.8", "93.184.216.34", "2606:4700:4700::1111", "2a00:1450:4001:81b::200e", "64:ff9b::808:808", "172.32.0.1", "100.128.0.1", "169.253.1.1"}
	for _, s := range allowed {
		if err := p.CheckAddr(netip.MustParseAddr(s)); err != nil {
			t.Errorf("%s must be allowed in strict mode: %v", s, err)
		}
	}
}

func TestCheckAddrTrustedAndLists(t *testing.T) {
	p := &Policy{Mode: "trusted", DenyCIDRs: []netip.Prefix{netip.MustParsePrefix("10.9.0.0/16")}}
	for _, s := range []string{"127.0.0.1", "10.0.0.5", "192.168.1.10", "::1", "fd12::1", "8.8.8.8"} {
		if err := p.CheckAddr(netip.MustParseAddr(s)); err != nil {
			t.Errorf("%s must be allowed in trusted mode: %v", s, err)
		}
	}
	// Metadata services stay blocked in trusted mode; the deny list always wins.
	for _, s := range []string{"169.254.169.254", "::ffff:169.254.169.254", "::ffff:0:a9fe:a9fe", "fd00:ec2::254", "100.100.100.200", "168.63.129.16", "10.9.1.1", "::ffff:10.9.1.1", "0.0.0.0", "224.0.0.1"} {
		if err := p.CheckAddr(netip.MustParseAddr(s)); err == nil {
			t.Errorf("%s must be blocked in trusted mode", s)
		}
	}
	// An explicit allow entry opens exactly that range, even in strict mode ...
	p = &Policy{Mode: "strict", AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24"), netip.MustParsePrefix("169.254.169.254/32")},
		DenyCIDRs: []netip.Prefix{netip.MustParsePrefix("10.20.0.99/32")}}
	if err := p.CheckAddr(netip.MustParseAddr("10.20.0.7")); err != nil {
		t.Errorf("allow-listed address blocked: %v", err)
	}
	if err := p.CheckAddr(netip.MustParseAddr("169.254.169.254")); err != nil {
		t.Errorf("explicitly allow-listed metadata address blocked: %v", err)
	}
	// ... but not its neighbours, and deny still wins over allow.
	for _, s := range []string{"10.20.1.7", "10.20.0.99", "169.254.169.253"} {
		if err := p.CheckAddr(netip.MustParseAddr(s)); err == nil {
			t.Errorf("%s must be blocked", s)
		}
	}
}

func TestCheckURL(t *testing.T) {
	p := &Policy{Mode: "strict"}
	bad := []string{
		"ftp://example.com/x", "file:///etc/passwd", "gopher://example.com", "//example.com", "example.com/hook", "http://", "https://user:pw@example.com/",
		"http://127.0.0.1/", "http://[::1]/", "http://169.254.169.254/latest/meta-data", "http://[::ffff:10.0.0.1]/", "http://10.0.0.1:80/",
		"https://example.com:8443/", "http://example.com:22/", "https://example.com/#frag", "http://exa mple.com/",
		"http://0x7f.0.0.1/", // not an IP literal for Go: resolved (and then blocked) at dial time
	}
	for _, u := range bad[:len(bad)-1] {
		if _, err := p.CheckURL(u); err == nil {
			t.Errorf("%s must be rejected", u)
		}
	}
	for _, u := range []string{"https://example.com/hook?x=1", "http://example.com", "https://8.8.8.8/x", "https://[2606:4700:4700::1111]/"} {
		if _, err := p.CheckURL(u); err != nil {
			t.Errorf("%s must be accepted: %v", u, err)
		}
	}
	https := &Policy{Mode: "strict", RequireHTTPS: true}
	if _, err := https.CheckURL("http://example.com/"); err == nil {
		t.Error("http must be rejected when https is required")
	}
	hosts := &Policy{Mode: "trusted", AllowHosts: []string{"sink.example.com"}}
	if _, err := hosts.CheckURL("http://sink.example.com/x"); err != nil {
		t.Errorf("allow-listed host rejected: %v", err)
	}
	if _, err := hosts.CheckURL("http://other.example.com/x"); err == nil {
		t.Error("host outside the allow list must be rejected")
	}
	ports := &Policy{Mode: "trusted", AllowPorts: []int{8080}}
	if _, err := ports.CheckURL("http://example.com:8080/"); err != nil {
		t.Errorf("allowed port rejected: %v", err)
	}
	if _, err := ports.CheckURL("http://example.com/"); err == nil {
		t.Error("port 80 must be rejected when only 8080 is allowed")
	}
}

// The policy is enforced on the address that is actually dialed. A hostname that resolves
// to a forbidden address (the DNS rebinding case) is blocked even though the URL itself
// looks harmless.
func TestDialTimeEnforcement(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("internal")) }))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]

	strict := NewClient(Policy{Mode: "trusted", DenyCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}}, "test")
	// "localhost" passes the static URL check (it is a name, not an address) ...
	if _, err := strict.Policy().CheckURL("http://localhost:" + port + "/"); err != nil {
		t.Fatalf("static check should pass for a hostname: %v", err)
	}
	// ... and is blocked when the connection is made.
	_, err := strict.Do(context.Background(), Request{Method: "GET", URL: "http://localhost:" + port + "/", Timeout: 5 * time.Second})
	var oe *Error
	if err == nil {
		t.Fatal("request to a hostname resolving to a denied address must fail")
	}
	if !asError(err, &oe) || oe.Kind != KindBlocked {
		t.Fatalf("want blocked, got %v", err)
	}

	trusted := NewClient(Policy{Mode: "trusted"}, "test")
	resp, err := trusted.Do(context.Background(), Request{Method: "GET", URL: srv.URL, Timeout: 5 * time.Second})
	if err != nil || string(resp.Body) != "internal" || resp.RemoteAddr == "" {
		t.Fatalf("trusted mode must reach loopback: %v %+v", err, resp)
	}

	std := NewClient(Policy{Mode: "strict", AllowPorts: []int{80, 443, mustAtoi(port)}}, "test")
	if _, err := std.Do(context.Background(), Request{Method: "GET", URL: srv.URL, Timeout: 5 * time.Second}); !asError(err, &oe) || oe.Kind != KindBlocked {
		t.Fatalf("strict mode must block loopback, got %v", err)
	}
}

func mustAtoi(s string) int {
	n := 0
	for _, c := range s {
		n = n*10 + int(c-'0')
	}
	return n
}

func asError(err error, target **Error) bool {
	e, ok := err.(*Error)
	if ok {
		*target = e
	}
	return ok
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	hits := 0
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer internal.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/secret", http.StatusFound)
	}))
	defer redirector.Close()
	c := NewClient(Policy{Mode: "trusted"}, "test")
	resp, err := c.Do(context.Background(), Request{Method: "POST", URL: redirector.URL, Body: []byte("x"), Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != http.StatusFound || hits != 0 {
		t.Fatalf("redirect was followed: status %d, hits %d", resp.Status, hits)
	}
}

func TestResponseBoundsAndClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			w.Write([]byte(strings.Repeat("a", 10_000)))
		case "/slow":
			time.Sleep(2 * time.Second)
		case "/headers":
			if r.Header.Get("Connection") == "close" || r.Header.Get("X-Keep") != "1" || r.Header.Get("Accept-Encoding") != "identity" || r.Header.Get("User-Agent") != "test-agent" {
				w.WriteHeader(400)
			}
		}
	}))
	defer srv.Close()
	c := NewClient(Policy{Mode: "trusted"}, "test-agent")
	resp, err := c.Do(context.Background(), Request{Method: "GET", URL: srv.URL + "/big", MaxResponseBytes: 100, Timeout: 5 * time.Second})
	if err != nil || len(resp.Body) != 100 || !resp.Truncated {
		t.Fatalf("response capture must be bounded: %v", err)
	}
	var oe *Error
	if _, err = c.Do(context.Background(), Request{Method: "GET", URL: srv.URL + "/slow", Timeout: 200 * time.Millisecond}); !asError(err, &oe) || oe.Kind != KindTimeout {
		t.Fatalf("want timeout, got %v", err)
	}
	if _, err = c.Do(context.Background(), Request{Method: "GET", URL: "http://127.0.0.1:1/", Timeout: 2 * time.Second}); !asError(err, &oe) || oe.Kind != KindConnect {
		t.Fatalf("want connect error, got %v", err)
	}
	if _, err = c.Do(context.Background(), Request{Method: "GET", URL: "http://does-not-exist.invalid/", Timeout: 5 * time.Second}); !asError(err, &oe) || oe.Kind != KindDNS {
		t.Fatalf("want dns error, got %v", err)
	}
	resp, err = c.Do(context.Background(), Request{Method: "GET", URL: srv.URL + "/headers", Timeout: 5 * time.Second,
		Headers: [][2]string{{"Connection", "close"}, {"X-Keep", "1"}, {"Host", "evil"}, {"Content-Length", "999"}}})
	if err != nil || resp.Status != 200 {
		t.Fatalf("hop-by-hop headers must be dropped: %v %+v", err, resp)
	}
}

// Environment proxies would bypass the address checks, so they must be ignored.
func TestEnvironmentProxyIsIgnored(t *testing.T) {
	proxyHit := false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { proxyHit = true }))
	defer proxy.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("direct")) }))
	defer target.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	c := NewClient(Policy{Mode: "trusted"}, "test")
	// 127.0.0.1 is normally excluded from proxying, so use the machine-independent check on the transport.
	if c.transport.Proxy != nil {
		t.Fatal("the transport must not use a proxy function")
	}
	resp, err := c.Do(context.Background(), Request{Method: "GET", URL: target.URL, Timeout: 5 * time.Second})
	if err != nil || string(resp.Body) != "direct" || proxyHit {
		t.Fatalf("request must go direct: %v", err)
	}
}
