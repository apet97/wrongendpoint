package outbound

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type pinnedPeer struct {
	host, port string
	ip         netip.Addr
}
type pinnedPeerKey struct{}

func httpsPort(u *url.URL) string {
	if u.Port() != "" {
		return u.Port()
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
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
	ctx = context.WithValue(ctx, pinnedPeerKey{}, pinnedPeer{u.Hostname(), httpsPort(u), peer})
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
	if pin, ok := ctx.Value(pinnedPeerKey{}).(pinnedPeer); ok {
		h, port, err := net.SplitHostPort(address)
		if err != nil || !strings.EqualFold(h, pin.host) || port != pin.port {
			return nil, &BlockedError{Reason: "connection differs from the enrolled peer"}
		}
		address = net.JoinHostPort(pin.ip.String(), port)
	}
	dialer := net.Dialer{Timeout: 10 * time.Second, ControlContext: p.control}
	return dialer.DialContext(ctx, network, address)
}

const ConnectorResponseLimit = 256 << 10

type connectorConn struct {
	net.Conn
	reader io.Reader
}

func (c connectorConn) Read(b []byte) (int, error) { return c.reader.Read(b) }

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
	port, _ := strconv.Atoi(u.Port())
	conn, err := c.policy.dialPinned(ctx, "tcp", net.JoinHostPort(peer.String(), strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			conn.Close()
			return nil, err
		}
	}
	conn = connectorConn{Conn: conn, reader: io.LimitReader(conn, ConnectorResponseLimit)}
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
