package outbound

import (
	"context"
	"crypto/tls"
	"github.com/apet97/wrongendpoint/internal/netutil"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type pinnedPeer struct {
	host string
	addr netip.AddrPort
}
type pinnedPeerKey struct{}

// TCPPort canonicalizes the numeric port used by the socket and by checks
// against protected installation listeners.
func TCPPort(raw string) (uint16, bool) {
	port, err := strconv.ParseUint(raw, 10, 16)
	return uint16(port), err == nil && port != 0
}

func URLPort(u *url.URL) (uint16, bool) {
	if port := u.Port(); port != "" {
		return TCPPort(port)
	}
	switch u.Scheme {
	case "http":
		return 80, true
	case "https":
		return 443, true
	default:
		return 0, false
	}
}

func CanonicalHost(host string) string {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// IsLocalPeer identifies addresses covered by a wildcard listener. On an
// interface enumeration failure, treat the address as potentially local.
func IsLocalPeer(peer netip.Addr) bool {
	peer = peer.Unmap()
	if peer.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true
	}
	for _, addr := range addrs {
		prefix, err := netip.ParsePrefix(addr.String())
		if err == nil && prefix.Addr().Unmap() == peer {
			return true
		}
	}
	return false
}

func (p *Policy) checkPinned(u *url.URL, peer netip.Addr, encrypted bool) error {
	if !peer.IsValid() || peer.Zone() != "" {
		return &BlockedError{Reason: "invalid enrolled peer"}
	}
	if literal, err := netip.ParseAddr(u.Hostname()); err == nil && literal.Unmap() != peer.Unmap() {
		return &BlockedError{Reason: "the address differs from the enrolled peer"}
	}
	// Cleartext connectors are only available to explicitly allowed local
	// loopback receivers. All other targets require authenticated TLS.
	if !encrypted && (p.RequireHTTPS || !peer.IsLoopback() || (p.Mode != "trusted" && p.Mode != "local" && p.Mode != "local-private")) {
		return &BlockedError{Reason: "TLS is required for the enrolled peer"}
	}
	return p.CheckAddr(peer)
}

func (p *Policy) CheckPinnedHTTP(raw string, peer netip.Addr) error {
	u, err := p.CheckURL(raw)
	if err != nil {
		return err
	}
	if p.internalReturn(u) {
		return &BlockedError{Reason: "internal returns are not connector destinations"}
	}
	return p.checkPinned(u, peer, u.Scheme == "https")
}

func (c *Client) DoPinned(ctx context.Context, req Request, peer netip.Addr) (*Response, error) {
	if err := c.policy.CheckPinnedHTTP(req.URL, peer); err != nil {
		return nil, &Error{Kind: KindBlocked, Err: err}
	}
	u, _ := url.Parse(req.URL)
	port, _ := URLPort(u)
	ctx = context.WithValue(ctx, pinnedPeerKey{}, pinnedPeer{CanonicalHost(u.Hostname()), netip.AddrPortFrom(peer.Unmap(), port)})
	return c.Do(ctx, req)
}

func (p *Policy) CheckStream(raw string, peer netip.Addr) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "tls" && u.Scheme != "tcp") || u.Port() == "" ||
		u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.User != nil || u.Opaque != "" {
		return &BlockedError{Reason: "invalid enrolled stream endpoint"}
	}
	if p.Origin != "" || len(p.AllowURLPrefixes) != 0 {
		return &BlockedError{Reason: "stream endpoints are outside the permitted HTTP resources"}
	}
	web := *u
	web.Scheme = "https"
	if _, err := p.CheckURL(web.String()); err != nil {
		return err
	}
	return p.checkPinned(u, peer, u.Scheme == "tls")
}

func (p *Policy) dialPinned(ctx context.Context, network, address string) (net.Conn, error) {
	if p.CheckAuthority != nil {
		if err := p.CheckAuthority(); err != nil {
			return nil, err
		}
	}
	if pin, ok := ctx.Value(pinnedPeerKey{}).(pinnedPeer); ok {
		host, rawPort, err := net.SplitHostPort(address)
		port, ok := TCPPort(rawPort)
		if err != nil || !ok || CanonicalHost(host) != pin.host || port != pin.addr.Port() {
			return nil, &BlockedError{Reason: "connection differs from the enrolled peer"}
		}
		address = pin.addr.String()
	}
	dialer := net.Dialer{Timeout: 10 * time.Second, ControlContext: p.control}
	deadline, bounded := ctx.Value(writeDeadlineKey{}).(time.Time)
	if bounded {
		// The HTTP transport may detach a dial from request cancellation.
		// Carry the absolute cutoff to both the dial and the connection.
		dialCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		ctx = dialCtx
	}
	conn, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	if p.CheckAuthority != nil {
		conn = netutil.GuardConnection(conn, p.CheckAuthority)
	}
	if !bounded {
		return conn, nil
	}
	if err := conn.SetWriteDeadline(deadline); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return writeDeadlineConn{Conn: conn, deadline: deadline}, nil
}

type writeDeadlineConn struct {
	net.Conn
	deadline time.Time
}

func (c writeDeadlineConn) SetWriteDeadline(t time.Time) error {
	if t.IsZero() || t.After(c.deadline) {
		t = c.deadline
	}
	return c.Conn.SetWriteDeadline(t)
}

func (c writeDeadlineConn) SetDeadline(t time.Time) error {
	if err := c.Conn.SetReadDeadline(t); err != nil {
		return err
	}
	return c.SetWriteDeadline(t)
}

const ConnectorResponseLimit = 256 << 10

type connectorConn struct {
	net.Conn
	reader io.Reader
	stop   func() bool
}

func (c connectorConn) Read(b []byte) (int, error) { return c.reader.Read(b) }

func (c connectorConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func ConnectorTLS(host string) *tls.Config {
	return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
}

// OpenStream opens only the attested numeric peer. Protocols which negotiate
// TLS themselves must use ConnectorTLS before sending application credentials.
func (c *Client) OpenStream(ctx context.Context, raw string, peer netip.Addr, tlsFirst bool) (net.Conn, error) {
	if err := c.policy.CheckStream(raw, peer); err != nil {
		return nil, err
	}
	u, _ := url.Parse(raw)
	port, _ := URLPort(u)
	conn, err := c.policy.dialPinned(ctx, "tcp", netip.AddrPortFrom(peer.Unmap(), port).String())
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			conn.Close()
			return nil, err
		}
	}
	rawConn := conn
	conn = connectorConn{Conn: rawConn, reader: io.LimitReader(rawConn, ConnectorResponseLimit),
		stop: context.AfterFunc(ctx, func() { _ = rawConn.Close() })}
	if tlsFirst && u.Scheme == "tls" {
		secure := tls.Client(conn, ConnectorTLS(u.Hostname()))
		if err := secure.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		return secure, nil
	}
	return conn, nil
}
