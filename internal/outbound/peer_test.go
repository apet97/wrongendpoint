package outbound

import (
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
)

func TestConnectorPeerTLS(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Host != "example.com:"+r.URL.Query().Get("port") {
			t.Error("expected the approved authority on the wire")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	peer := netip.MustParseAddr(u.Hostname())
	target := "https://example.com:" + u.Port() + "/approved?port=" + u.Port()
	policy := Policy{Mode: "trusted", AllowPorts: []int{port}, AllowHosts: []string{"example.com", "wrong.example"}}
	client := NewClient(policy, "fixture")
	defer client.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	client.transport.TLSClientConfig.RootCAs = roots

	if r, err := client.DoPinned(t.Context(), Request{URL: target, Method: "POST"}, peer); err != nil || r.Status != 204 {
		t.Fatalf("the pinned socket did not preserve TLS verification: %v", err)
	}
	if _, err := client.DoPinned(t.Context(), Request{URL: "https://wrong.example:" + u.Port(), Method: "POST"}, peer); err == nil {
		t.Fatal("the peer certificate was accepted for a different hostname")
	}
	client.Policy().DenyCIDRs = []netip.Prefix{netip.PrefixFrom(peer, peer.BitLen())}
	if _, err := client.DoPinned(t.Context(), Request{URL: target, Method: "POST"}, peer); !IsBlocked(err) || requests.Load() != 1 {
		t.Fatalf("the pinned connection bypassed live address restrictions: %v", err)
	}
}
