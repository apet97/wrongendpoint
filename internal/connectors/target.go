package connectors

import (
	"net"
	"net/netip"
	"net/url"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/outbound"
)

func TargetAllowed(cfg *config.Config, listener netip.AddrPort, policy *outbound.Policy, b Binding, d Driver) bool {
	peer := b.Addr()
	if !peer.IsValid() || len(b.Target) > 2048 || !d.ValidateBinding(b, policy) {
		return false
	}
	u, err := url.Parse(b.Target)
	if err != nil {
		return false
	}
	return ApplicationTargetAllowed(cfg, listener, u, peer)
}

// Check both the canonical origin and the actual bound socket. Callers
// evaluating a hostname before resolution also check the final numeric peer.
func ApplicationTargetAllowed(cfg *config.Config, listenerAddr netip.AddrPort, u *url.URL, peer netip.Addr) bool {
	targetPort, ok := outbound.URLPort(u)
	if !ok {
		return false
	}
	if peer.IsValid() && targetPort == listenerAddr.Port() {
		listener := listenerAddr.Addr()
		if listener.Unmap().WithZone("") == peer.Unmap() || (listener.IsUnspecified() && outbound.IsLocalPeer(peer)) {
			return false
		}
	}
	host := outbound.CanonicalHost(u.Hostname())
	protected := func(origin *url.URL) bool {
		if origin == nil {
			return false
		}
		port, ok := outbound.URLPort(origin)
		return ok && port == targetPort && host == outbound.CanonicalHost(origin.Hostname())
	}
	if protected(cfg.BaseURL) || protected(cfg.IngestBaseURL) {
		return false
	}
	for _, origin := range cfg.SelfReturnOrigins {
		if protected(origin) {
			return false
		}
	}
	listenHost, rawPort, err := net.SplitHostPort(cfg.ListenAddr)
	listenPort, ok := outbound.TCPPort(rawPort)
	if err != nil || !ok || targetPort != listenPort {
		return true
	}
	listenHost = outbound.CanonicalHost(listenHost)
	listener, _ := netip.ParseAddr(listenHost)
	if host == listenHost || listener.Unmap() == peer.Unmap() {
		return false
	}
	if listenHost == "localhost" {
		return !peer.IsLoopback()
	}
	if peer.IsValid() && (listenHost == "" || listener.IsUnspecified()) {
		return !outbound.IsLocalPeer(peer)
	}
	return true
}
