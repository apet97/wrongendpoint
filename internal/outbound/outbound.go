// Package outbound is the single place where WrongEndpoint opens outbound HTTP connections.
//
// Every forwarding path (deliveries, replays, destination verification, server-side tests)
// uses a Client from this package. The address policy is enforced in the socket Control
// hook, after DNS resolution and immediately before connect(2). The check therefore applies
// to the address that is actually dialed, which defeats DNS rebinding and covers every
// address family and Happy Eyeballs attempt. Redirects are never followed and proxies from
// the environment are ignored.
package outbound

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Policy is the operator-configured outbound network policy.
type Policy struct {
	// Mode "strict" denies loopback, private, link-local and other special-purpose
	// addresses. Mode "trusted" permits private and loopback addresses, for self-hosted
	// installations that forward to internal services.
	Mode string
	// AllowCIDRs are permitted even when a built-in rule would deny them.
	AllowCIDRs []netip.Prefix
	// DenyCIDRs are always denied. They take precedence over everything else.
	DenyCIDRs []netip.Prefix
	// AllowPorts restricts destination ports. Empty means 80 and 443 in strict mode and
	// any port in trusted mode.
	AllowPorts []int
	// RequireHTTPS rejects plain http URLs.
	RequireHTTPS bool
	// AllowHosts, when non-empty, is an exhaustive list of permitted hostnames.
	AllowHosts []string
	// AllowURLPrefixes, when non-empty, is an exhaustive list of permitted destinations:
	// a URL must have the scheme and host:port of a prefix and a path below its path.
	// Demo installations use it to restrict forwarding to the built-in sink.
	AllowURLPrefixes []string
}

// BlockedError reports a request that the policy refused.
type BlockedError struct {
	Reason string
}

func (e *BlockedError) Error() string { return "blocked by outbound policy: " + e.Reason }

// IsBlocked reports whether err was caused by the outbound policy.
func IsBlocked(err error) bool {
	var b *BlockedError
	return errors.As(err, &b)
}

func mustPrefixes(list ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, s := range list {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// metadataPrefixes are cloud metadata and platform service addresses. They are denied in
// every mode unless the operator allow-lists them explicitly.
var metadataPrefixes = mustPrefixes(
	"169.254.169.254/32", // AWS, GCP, Azure, DigitalOcean, OpenStack IMDS
	"169.254.170.2/32",   // AWS ECS task metadata
	"169.254.169.123/32", // AWS time sync
	"100.100.100.200/32", // Alibaba Cloud metadata
	"168.63.129.16/32",   // Azure platform services (WireServer)
	"192.0.0.192/32",     // Oracle Cloud metadata
	"fd00:ec2::/32",      // AWS IMDS and related services over IPv6
	"fd20:ce::254/128",   // GCP metadata over IPv6
)

// specialPrefixes are non-global ranges (IANA special-purpose registries) denied in strict mode.
var specialPrefixes = mustPrefixes(
	"0.0.0.0/8",       // "this network"
	"10.0.0.0/8",      // private
	"100.64.0.0/10",   // carrier-grade NAT
	"127.0.0.0/8",     // loopback
	"169.254.0.0/16",  // link-local
	"172.16.0.0/12",   // private
	"192.0.0.0/24",    // IETF protocol assignments
	"192.0.2.0/24",    // documentation
	"192.88.99.0/24",  // 6to4 relay anycast (deprecated)
	"192.168.0.0/16",  // private
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // documentation
	"203.0.113.0/24",  // documentation
	"224.0.0.0/4",     // multicast
	"240.0.0.0/4",     // reserved, includes broadcast
	"::/128",          // unspecified
	"::1/128",         // loopback
	"64:ff9b:1::/48",  // local-use NAT64
	"100::/64",        // discard-only
	"2001::/23",       // IETF protocol assignments, includes Teredo
	"2001:db8::/32",   // documentation
	"3fff::/20",       // documentation
	"5f00::/16",       // segment routing
	"fc00::/7",        // unique local
	"fe80::/10",       // link-local
	"fec0::/10",       // site-local (deprecated)
	"ff00::/8",        // multicast
)

var (
	nat64Prefix    = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour      = netip.MustParsePrefix("2002::/16")
	v4Compatible   = netip.MustParsePrefix("::/96")
	v4Translated   = netip.MustParsePrefix("::ffff:0:0:0/96") // SIIT (RFC 6145)
	globalUnicast6 = netip.MustParsePrefix("2000::/3")
)

// embeddedIPv4 returns the IPv4 address carried inside transition-mechanism IPv6 addresses.
// A packet to such an address can reach the embedded IPv4 host, so the IPv4 rules must apply.
func embeddedIPv4(a netip.Addr) (netip.Addr, bool) {
	if !a.Is6() {
		return netip.Addr{}, false
	}
	b := a.As16()
	switch {
	case nat64Prefix.Contains(a), v4Compatible.Contains(a), v4Translated.Contains(a):
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
	case sixToFour.Contains(a):
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), true
	}
	return netip.Addr{}, false
}

func contains(prefixes []netip.Prefix, a netip.Addr) bool {
	for _, p := range prefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// CheckAddr decides whether a connection to addr is permitted.
func (p *Policy) CheckAddr(addr netip.Addr) error {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return &BlockedError{Reason: "invalid address"}
	}
	candidates := []netip.Addr{addr}
	if v4, ok := embeddedIPv4(addr); ok {
		candidates = append(candidates, v4)
	}
	for _, a := range candidates {
		if contains(p.DenyCIDRs, a) {
			return &BlockedError{Reason: fmt.Sprintf("address %s is on the operator deny list", a)}
		}
	}
	for _, a := range candidates {
		if contains(p.AllowCIDRs, a) {
			continue
		}
		if contains(metadataPrefixes, a) {
			return &BlockedError{Reason: fmt.Sprintf("address %s is a cloud metadata service", a)}
		}
		if p.Mode == "trusted" {
			if a.IsUnspecified() || a.IsMulticast() {
				return &BlockedError{Reason: fmt.Sprintf("address %s is not a unicast host address", a)}
			}
			continue
		}
		if contains(specialPrefixes, a) || a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() ||
			a.IsMulticast() || a.IsUnspecified() || a.IsInterfaceLocalMulticast() || a.IsLinkLocalMulticast() {
			return &BlockedError{Reason: fmt.Sprintf("address %s is not a public internet address", a)}
		}
		// IANA assigns global unicast IPv6 only from 2000::/3. Everything else is reserved
		// or special-purpose; a translator can route some of it to IPv4 hosts. The NAT64
		// prefix is the exception: its embedded IPv4 address was checked above.
		if a.Is6() && !globalUnicast6.Contains(a) && !nat64Prefix.Contains(a) {
			return &BlockedError{Reason: fmt.Sprintf("address %s is not a global unicast address", a)}
		}
	}
	return nil
}

func (p *Policy) checkPort(port int) error {
	allowed := p.AllowPorts
	if len(allowed) == 0 {
		if p.Mode == "trusted" {
			return nil
		}
		allowed = []int{80, 443}
	}
	if !slices.Contains(allowed, port) {
		return &BlockedError{Reason: fmt.Sprintf("port %d is not permitted", port)}
	}
	return nil
}

// CheckURL validates the static parts of a destination URL: scheme, host, port and
// credentials. It does not resolve DNS; connection-time checks remain authoritative.
func (p *Policy) CheckURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, &BlockedError{Reason: "the URL cannot be parsed"}
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, &BlockedError{Reason: "only http and https URLs are supported"}
	}
	if p.RequireHTTPS && u.Scheme != "https" {
		return nil, &BlockedError{Reason: "this installation requires https destinations"}
	}
	if u.User != nil {
		return nil, &BlockedError{Reason: "credentials in the URL are not allowed; configure destination authentication instead"}
	}
	host := u.Hostname()
	if host == "" {
		return nil, &BlockedError{Reason: "the URL has no host"}
	}
	if u.Fragment != "" {
		return nil, &BlockedError{Reason: "the URL must not contain a fragment"}
	}
	if len(p.AllowURLPrefixes) > 0 && !p.underAllowedPrefix(u) {
		return nil, &BlockedError{Reason: "this installation only permits its built-in destinations"}
	}
	port := 80
	if u.Scheme == "https" {
		port = 443
	}
	if ps := u.Port(); ps != "" {
		port, err = strconv.Atoi(ps)
		if err != nil || port < 1 || port > 65535 {
			return nil, &BlockedError{Reason: "the URL port is invalid"}
		}
	}
	if err := p.checkPort(port); err != nil {
		return nil, err
	}
	if len(p.AllowHosts) > 0 && !slices.Contains(p.AllowHosts, strings.ToLower(strings.TrimSuffix(host, "."))) {
		return nil, &BlockedError{Reason: fmt.Sprintf("host %q is not on the list of permitted hosts", host)}
	}
	// Reject obviously forbidden IP literals early for fast feedback.
	if addr, err := netip.ParseAddr(host); err == nil {
		if err := p.CheckAddr(addr); err != nil {
			return nil, err
		}
	} else if strings.ContainsAny(host, " \t\r\n\\") {
		return nil, &BlockedError{Reason: "the URL host is invalid"}
	}
	return u, nil
}

func (p *Policy) underAllowedPrefix(u *url.URL) bool {
	// Dot segments and encoded separators could step outside the permitted path.
	raw := strings.ToLower(u.EscapedPath())
	if strings.Contains(raw, "..") || strings.Contains(raw, "%2e") || strings.Contains(raw, "%2f") || strings.Contains(raw, "%5c") || strings.Contains(raw, "\\") || strings.Contains(raw, "//") {
		return false
	}
	for _, prefix := range p.AllowURLPrefixes {
		pu, err := url.Parse(prefix)
		if err != nil {
			continue
		}
		if u.Scheme == pu.Scheme && strings.EqualFold(u.Host, pu.Host) && strings.HasPrefix(u.Path, pu.Path) {
			return true
		}
	}
	return false
}

// control runs for every socket immediately before connect, with the resolved address.
func (p *Policy) control(network, address string, _ syscall.RawConn) error {
	if !strings.HasPrefix(network, "tcp") {
		return &BlockedError{Reason: "only TCP connections are permitted"}
	}
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return &BlockedError{Reason: "the resolved address cannot be parsed"}
	}
	if err := p.CheckAddr(ap.Addr()); err != nil {
		return err
	}
	return p.checkPort(int(ap.Port()))
}

// Client performs policy-checked outbound requests.
type Client struct {
	policy    *Policy
	transport *http.Transport
	userAgent string
}

// NewClient builds a client that enforces policy on every connection.
func NewClient(policy Policy, userAgent string) *Client {
	p := &policy
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   p.control,
	}
	tr := &http.Transport{
		Proxy:                  nil, // never use environment proxies: they would bypass the address checks
		DialContext:            dialer.DialContext,
		ForceAttemptHTTP2:      true,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  0, // bounded by the per-request context
		ExpectContinueTimeout:  time.Second,
		MaxIdleConns:           256,
		MaxIdleConnsPerHost:    8,
		MaxConnsPerHost:        0,
		IdleConnTimeout:        60 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     true, // capture responses as sent; avoids decompression bombs
	}
	return &Client{policy: p, transport: tr, userAgent: userAgent}
}

// Policy returns the enforced policy.
func (c *Client) Policy() *Policy { return c.policy }

// Close releases idle connections.
func (c *Client) Close() { c.transport.CloseIdleConnections() }

// Request describes one outbound HTTP request.
type Request struct {
	Method  string
	URL     string
	Headers [][2]string
	Body    []byte
	Timeout time.Duration
	// MaxResponseBytes bounds how much of the response body is kept.
	MaxResponseBytes int
}

// Response is the bounded result of an outbound request.
type Response struct {
	Status     int
	Headers    [][2]string
	Body       []byte
	Truncated  bool
	RemoteAddr string
	Duration   time.Duration
}

// Error kinds classify failures for retry decisions and diagnostics.
const (
	KindBlocked    = "blocked"
	KindDNS        = "dns"
	KindConnect    = "connect"
	KindTLS        = "tls"
	KindTimeout    = "timeout"
	KindCanceled   = "canceled"
	KindProtocol   = "protocol"
	KindInvalidURL = "invalid_url"
)

// Error is a classified transport failure.
type Error struct {
	Kind string
	Err  error
}

func (e *Error) Error() string { return e.Kind + ": " + e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

func classify(ctx context.Context, err error) *Error {
	var blocked *BlockedError
	if errors.As(err, &blocked) {
		return &Error{Kind: KindBlocked, Err: blocked}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &Error{Kind: KindTimeout, Err: errors.New("the request timed out")}
	}
	if errors.Is(err, context.Canceled) {
		return &Error{Kind: KindCanceled, Err: errors.New("the request was canceled")}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return &Error{Kind: KindDNS, Err: fmt.Errorf("DNS lookup failed for %q", dnsErr.Name)}
	}
	var tlsErr *tls.CertificateVerificationError
	var recordErr tls.RecordHeaderError
	if errors.As(err, &tlsErr) || errors.As(err, &recordErr) || strings.Contains(err.Error(), "tls: ") {
		return &Error{Kind: KindTLS, Err: errors.New(trimURLError(err))}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &Error{Kind: KindTimeout, Err: errors.New("the request timed out")}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return &Error{Kind: KindConnect, Err: errors.New(trimURLError(err))}
	}
	return &Error{Kind: KindProtocol, Err: errors.New(trimURLError(err))}
}

// trimURLError removes the "Post \"url\": " prefix so stored messages do not repeat the URL.
func trimURLError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return err.Error()
}

// hopHeaders are connection-specific and must not be forwarded.
var hopHeaders = map[string]bool{
	"Connection": true, "Proxy-Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true,
	"Proxy-Authorization": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
	"Host": true, "Content-Length": true, "Expect": true,
}

// IsHopHeader reports whether a header is connection-specific and is never forwarded.
func IsHopHeader(name string) bool { return hopHeaders[http.CanonicalHeaderKey(name)] }

// Do sends req. A non-2xx response is not an error; the caller inspects Response.Status.
func (c *Client) Do(ctx context.Context, req Request) (*Response, error) {
	u, err := c.policy.CheckURL(req.URL)
	if err != nil {
		return nil, &Error{Kind: KindBlocked, Err: err}
	}
	timeout := req.Timeout
	if timeout <= 0 || timeout > 2*time.Minute {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var remote string
	hreq, err := http.NewRequestWithContext(ctx, req.Method, u.String(), strings.NewReader(string(req.Body)))
	if err != nil {
		return nil, &Error{Kind: KindInvalidURL, Err: err}
	}
	hreq.ContentLength = int64(len(req.Body))
	if len(req.Body) == 0 {
		hreq.Body = http.NoBody
	}
	hreq.Header = make(http.Header, len(req.Headers)+1)
	for _, h := range req.Headers {
		if IsHopHeader(h[0]) {
			continue
		}
		hreq.Header.Add(h[0], h[1])
	}
	if hreq.Header.Get("User-Agent") == "" {
		hreq.Header.Set("User-Agent", c.userAgent)
	}
	// Do not let net/http add Accept-Encoding: responses are captured as sent.
	hreq.Header.Set("Accept-Encoding", "identity")

	start := time.Now()
	hreq = hreq.WithContext(withConnTrace(ctx, &remote))
	resp, err := c.transport.RoundTrip(hreq) // RoundTrip never follows redirects
	if err != nil {
		return nil, classify(ctx, err)
	}
	defer resp.Body.Close()

	max := req.MaxResponseBytes
	if max <= 0 {
		max = 64 << 10
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(max)+1))
	out := &Response{Status: resp.StatusCode, RemoteAddr: remote}
	if len(body) > max {
		body = body[:max]
		out.Truncated = true
	}
	if err != nil && len(body) == 0 {
		return nil, classify(ctx, err)
	}
	out.Body = body
	names := make([]string, 0, len(resp.Header))
	for name := range resp.Header {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		for _, v := range resp.Header[name] {
			if len(out.Headers) >= 100 {
				break
			}
			if len(v) > 4096 {
				v = v[:4096]
			}
			out.Headers = append(out.Headers, [2]string{name, v})
		}
	}
	out.Duration = time.Since(start)
	return out, nil
}

// Resolve performs an advisory DNS resolution and reports the first policy violation.
// It gives users early feedback when they save a destination; the dial-time check is
// what provides the guarantee.
func (c *Client) Resolve(ctx context.Context, rawURL string) error {
	u, err := c.policy.CheckURL(rawURL)
	if err != nil {
		return err
	}
	host := u.Hostname()
	if _, err := netip.ParseAddr(host); err == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return fmt.Errorf("DNS lookup failed for %q", host)
	}
	for _, a := range addrs {
		if err := c.policy.CheckAddr(a); err != nil {
			return err
		}
	}
	return nil
}
