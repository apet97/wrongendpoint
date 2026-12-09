package outbound

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPhysicalSend(t *testing.T) {
	for _, tls := range []bool{false, true} {
		scheme := "http"
		if tls {
			scheme = "https"
		}
		for _, header := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
			for _, body := range []string{"", "change state"} {
				t.Run(scheme+"/"+header+"/"+body, func(t *testing.T) {
					var mu sync.Mutex
					var primed string
					var sends int
					sink := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						mu.Lock()
						defer mu.Unlock()
						if r.URL.Path == "/prime" {
							primed = r.RemoteAddr
							w.WriteHeader(http.StatusNoContent)
							return
						}
						sends++
						data, err := io.ReadAll(r.Body)
						if err != nil || string(data) != body || r.Header.Get(header) != "caller-key" {
							t.Errorf("received an altered request: body %q, read error %v", data, err)
						}
						if r.RemoteAddr == primed || r.ProtoMajor != 1 {
							t.Error("unsafe send must use a fresh HTTP/1 connection")
						}
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						_ = conn.Close()
					}))
					c := NewClient(Policy{Mode: "trusted"}, "test")
					if tls {
						sink.EnableHTTP2 = true
						sink.StartTLS()
						c.transport.TLSClientConfig = sink.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
					} else {
						sink.Start()
					}
					defer sink.Close()
					if _, err := c.Do(t.Context(), Request{Method: "GET", URL: sink.URL + "/prime"}); err != nil {
						t.Fatal(err)
					}
					if _, err := c.Do(t.Context(), Request{Method: "POST", URL: sink.URL + "/write", Headers: [][2]string{{header, "caller-key"}}, Body: []byte(body)}); err == nil {
						t.Fatal("the receiver closed the connection without acknowledging the request")
					}
					mu.Lock()
					defer mu.Unlock()
					if sends != 1 {
						t.Fatalf("receiver saw %d sends, want one", sends)
					}
				})
			}
		}
	}
}

func TestPhysicalSendMeterDetectsTransportReplay(t *testing.T) {
	var sends atomic.Int32
	var primed atomic.Value
	var lostOnReused atomic.Bool
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/prime" {
			primed.Store(r.RemoteAddr)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if sends.Add(1) == 1 {
			lostOnReused.Store(r.RemoteAddr == primed.Load())
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer sink.Close()
	client := sink.Client()
	resp, err := client.Get(sink.URL + "/prime")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	req, err := http.NewRequestWithContext(t.Context(), "POST", sink.URL+"/write", strings.NewReader("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Idempotency-Key", "caller-enabled-replay")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if !lostOnReused.Load() {
		t.Fatal("the comparison transport must lose the response on a reused connection")
	}
	if sends.Load() != 2 {
		t.Fatalf("the unsafe control should fail the one-send meter, got %d sends", sends.Load())
	}
}

func TestSelfReturnEnforcesLivePeerPolicy(t *testing.T) {
	var received atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		if r.Header.Get(HeaderSelfReturn) != "trusted-envelope" {
			t.Error("receiver did not obtain the application envelope")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer sink.Close()
	target := strings.Replace(sink.URL, "127.0.0.1", "localhost", 1) + "/internal/return/target"
	client := NewClient(Policy{Mode: "trusted", SelfReturnHost: func(host, scheme string) bool { return true },
		SelfReturnEndpoint: func(raw string) string { return "target" }, SelfReturnPeers: mustPrefixes("127.0.0.1/32")}, "test")
	r := Request{Method: http.MethodPost, URL: target, ReturnEnvelope: "trusted-envelope"}
	if _, err := client.Do(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	client.Policy().SelfReturnPeers = mustPrefixes("203.0.113.0/24")
	if _, err := client.Do(t.Context(), r); !IsBlocked(err) {
		t.Fatalf("changed peer policy returned %v", err)
	}
	r.ReturnEnvelope = ""
	r.Headers = [][2]string{{HeaderSelfReturn, "untrusted-header"}}
	if _, err := client.Do(t.Context(), r); !IsBlocked(err) || received.Load() != 1 {
		t.Fatal("a stale peer or untrusted header received traffic")
	}
}

func TestPhysicalSendUsesGuardedTCPAndTLSStreamPeers(t *testing.T) {
	var accepted, downstream atomic.Int32
	next := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downstream.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer next.Close()
	sink := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/discovery" {
			http.Redirect(w, r, next.URL, http.StatusTemporaryRedirect)
			return
		}
		_, _ = io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "second\n")
	}))
	sink.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			accepted.Add(1)
		}
	}
	sink.StartTLS()
	defer sink.Close()
	makeClient := func(policy Policy) *Client {
		c := NewClient(policy, "test")
		c.transport.TLSClientConfig = sink.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		return c
	}
	allow := makeClient(Policy{Mode: "trusted"})
	response, err := allow.HTTPClient(time.Second).Get(sink.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || string(body) != "first\nsecond\n" {
		t.Fatalf("guarded TLS stream returned %q: %v", body, err)
	}
	redirect, err := allow.HTTPClient(time.Second).Get(sink.URL + "/discovery")
	if err != nil {
		t.Fatal(err)
	}
	redirect.Body.Close()
	if redirect.StatusCode != http.StatusTemporaryRedirect || downstream.Load() != 0 {
		t.Fatal("a discovered peer was contacted without approval")
	}
	deny := makeClient(Policy{Mode: "trusted", DenyCIDRs: mustPrefixes("127.0.0.0/8", "::1/128")})
	if _, err := deny.HTTPClient(time.Second).Get(sink.URL + "/stream"); !IsBlocked(err) {
		t.Fatalf("reconnect to a newly denied peer: %v", err)
	}
	if conn, err := deny.transport.DialContext(t.Context(), "tcp", sink.Listener.Addr().String()); !IsBlocked(err) {
		if conn != nil {
			conn.Close()
		}
		t.Fatalf("raw TCP dial reached a denied peer: %v", err)
	}
	if accepted.Load() != 2 {
		t.Fatalf("expected two allowed connections, observed %d", accepted.Load())
	}
}

func TestCheckAddrStrict(t *testing.T) {
	p := &Policy{Mode: "strict"}
	blocked := []string{
		"127.0.0.1", "127.255.255.254", "10.0.0.1", "172.16.0.1", "172.31.255.255", "192.168.1.1", "169.254.169.254", "169.254.0.1",
		"100.64.0.1", "100.100.100.200", "0.0.0.0", "0.1.2.3", "224.0.0.1", "239.255.255.255", "240.0.0.1", "255.255.255.255",
		"192.0.2.1", "198.51.100.7", "203.0.113.9", "198.18.0.1", "192.0.0.192", "192.88.99.1", "168.63.129.16",
		"::1", "::", "fe80::1", "fc00::1", "fd00:ec2::254", "fd12:3456::1", "ff02::1", "2001:db8::1", "fec0::1", "100::1",
		"::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:169.254.169.254",
		"64:ff9b::7f00:1", "64:ff9b::a00:1", "64:ff9b::a9fe:a9fe",
		"2002:7f00:1::", "2002:a00:1::1", "2002:c0a8:101::",
		"::127.0.0.1", "::10.0.0.1",
		"2001::1",
		"64:ff9b:1::1",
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
	for _, s := range []string{"169.254.169.254", "::ffff:169.254.169.254", "::ffff:0:a9fe:a9fe", "fd00:ec2::254", "100.100.100.200", "168.63.129.16", "10.9.1.1", "::ffff:10.9.1.1", "0.0.0.0", "224.0.0.1"} {
		if err := p.CheckAddr(netip.MustParseAddr(s)); err == nil {
			t.Errorf("%s must be blocked in trusted mode", s)
		}
	}
	p = &Policy{Mode: "strict", AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24"), netip.MustParsePrefix("169.254.169.254/32")},
		DenyCIDRs: []netip.Prefix{netip.MustParsePrefix("10.20.0.99/32")}}
	if err := p.CheckAddr(netip.MustParseAddr("10.20.0.7")); err != nil {
		t.Errorf("allow-listed address blocked: %v", err)
	}
	if err := p.CheckAddr(netip.MustParseAddr("169.254.169.254")); err != nil {
		t.Errorf("explicitly allow-listed metadata address blocked: %v", err)
	}
	for _, s := range []string{"10.20.1.7", "10.20.0.99", "169.254.169.253"} {
		if err := p.CheckAddr(netip.MustParseAddr(s)); err == nil {
			t.Errorf("%s must be blocked", s)
		}
	}
}

func TestNativeIPv6LoopbackRequiresExplicitPolicy(t *testing.T) {
	loopback := netip.IPv6Loopback()
	for _, p := range []Policy{
		{Mode: "local"}, {Mode: "strict", AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("::1/128")}},
	} {
		if err := p.CheckAddr(loopback); err != nil {
			t.Fatalf("explicit loopback access rejected: %v", err)
		}
		if err := p.CheckAddr(netip.MustParseAddr("::127.0.0.1")); err == nil {
			t.Fatal("deprecated IPv4-compatible aliases cannot inherit IPv6 loopback access")
		}
	}
}

func TestCheckURL(t *testing.T) {
	p := &Policy{Mode: "strict"}
	bad := []string{
		"ftp://example.com/x", "file:///etc/passwd", "gopher://example.com", "//example.com", "example.com/hook", "http://", "https://user:pw@example.com/",
		"http://127.0.0.1/", "http://[::1]/", "http://169.254.169.254/latest/meta-data", "http://[::ffff:10.0.0.1]/", "http://10.0.0.1:80/",
		"https://example.com:8443/", "http://example.com:22/", "https://example.com/#frag", "http://exa mple.com/",
		"http://0x7f.0.0.1/",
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

func TestDialTimeEnforcement(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("internal")) }))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]

	strict := NewClient(Policy{Mode: "trusted", DenyCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}}, "test")
	if _, err := strict.Policy().CheckURL("http://localhost:" + port + "/"); err != nil {
		t.Fatalf("static check should pass for a hostname: %v", err)
	}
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

func TestEnvironmentProxyIsIgnored(t *testing.T) {
	proxyHit := false
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { proxyHit = true }))
	defer proxy.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("direct")) }))
	defer target.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	c := NewClient(Policy{Mode: "trusted"}, "test")
	if c.transport.Proxy != nil {
		t.Fatal("the transport must not use a proxy function")
	}
	resp, err := c.Do(context.Background(), Request{Method: "GET", URL: target.URL, Timeout: 5 * time.Second})
	if err != nil || string(resp.Body) != "direct" || proxyHit {
		t.Fatalf("request must go direct: %v", err)
	}
}

func TestAgentReturnPolicyRejectsPeerBeforeHTTP(t *testing.T) {
	var requests atomic.Int32
	sink := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(204)
	}))
	defer sink.Close()
	target := strings.Replace(sink.URL, "127.0.0.1", "localhost", 1) + "/internal/return/00000000-0000-4000-8000-000000000001"
	if _, err := AgentReturnPolicy(target, nil); !IsBlocked(err) {
		t.Fatalf("missing peer policy: %v", err)
	}
	r := Request{Method: http.MethodPost, URL: target, ReturnEnvelope: "grant"}
	for _, tt := range []struct {
		peer    string
		deny    []string
		allowed bool
	}{{"203.0.113.0/24", nil, false}, {"127.0.0.1/32", []string{"127.0.0.1/32"}, false}, {"127.0.0.1/32", nil, true}} {
		installation := Policy{Mode: "trusted", SelfReturnPeers: mustPrefixes(tt.peer), AllowCIDRs: mustPrefixes("127.0.0.1/32"), DenyCIDRs: mustPrefixes(tt.deny...)}
		grant, err := installation.ReturnGrant(target)
		if err != nil {
			t.Fatal(err)
		}
		p, err := AgentReturnPolicy(target, grant)
		if err != nil {
			t.Fatal(err)
		}
		c := NewClient(p, "agent")
		c.transport.TLSClientConfig.RootCAs = sink.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
		// The bundled httptest certificate has example.com as its DNS SAN.
		c.transport.TLSClientConfig.ServerName = "example.com"
		_, err = c.Do(t.Context(), r)
		c.Close()
		if tt.allowed && (err != nil || requests.Load() != 1) {
			t.Fatalf("allowed peer failed: %v", err)
		}
		if !tt.allowed && (!IsBlocked(err) || requests.Load() != 0) {
			t.Fatalf("denied peer reached transport: %v", err)
		}
	}
}

func TestAgentReturnGrantChecksInstallationURL(t *testing.T) {
	target := "http://127.0.0.1:7300/internal/return/00000000-0000-4000-8000-000000000001"
	for _, p := range []Policy{
		{Mode: "trusted", AllowHosts: []string{"example.org"}},
		{Mode: "trusted", AllowPorts: []int{443}},
		{Mode: "trusted", RequireHTTPS: true},
		{Mode: "trusted", AllowURLPrefixes: []string{"http://127.0.0.1:7300/elsewhere/"}},
	} {
		if _, err := p.ReturnGrant(target); !IsBlocked(err) {
			t.Fatalf("installation URL policy did not block the return grant: %v", err)
		}
	}
}

func TestClientStreamsCancellationAndDeadline(t *testing.T) {
	for _, test := range []struct {
		name    string
		timeout time.Duration
	}{
		{"cancelled", 5 * time.Second},
		{"deadline", time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			started := make(chan struct{})
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: ready\n\n")
				w.(http.Flusher).Flush()
				close(started)
				<-r.Context().Done()
			}))
			defer peer.Close()
			ctx, cancel := context.WithTimeout(t.Context(), test.timeout)
			defer cancel()
			client := NewClient(Policy{Mode: "trusted"}, "test")
			type evidence struct {
				response *Response
				err      error
			}
			done := make(chan evidence, 1)
			go func() {
				response, err := client.Do(ctx, Request{Method: http.MethodGet, URL: peer.URL, Mode: "sse"})
				done <- evidence{response, err}
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("stream did not start")
			}
			if test.name == "cancelled" {
				cancel()
			}
			select {
			case got := <-done:
				var failure *Error
				if got.response == nil && test.name == "cancelled" && errors.As(got.err, &failure) && failure.Kind == KindCanceled {
					// Cancellation also owns the race with delivery of the response headers.
					return
				}
				if got.err != nil || got.response == nil || got.response.Termination != test.name {
					t.Fatalf("termination = %+v (%v)", got.response, got.err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("stream did not stop")
			}
		})
	}
}
