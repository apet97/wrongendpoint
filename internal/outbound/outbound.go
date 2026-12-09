package outbound

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type Policy struct {
	CheckAuthority   func() error
	Mode             string
	AllowCIDRs       []netip.Prefix
	DenyCIDRs        []netip.Prefix
	AllowPorts       []int
	RequireHTTPS     bool
	AllowHosts       []string
	AllowURLPrefixes []string
	// Origin limits requests to one explicitly configured scheme, host and port.
	Origin             string
	SelfReturnEndpoint func(rawURL string) string
	SelfReturnHost     func(host, scheme string) bool
	SelfReturnPeers    []netip.Prefix
	requireReturnPeers bool
	exactURL           string
}

const HeaderSelfReturn = "X-Wrongendpoint-Return-Envelope"

func (p *Policy) internalReturn(u *url.URL) bool {
	return p.SelfReturnHost != nil && p.SelfReturnHost(u.Host, u.Scheme) &&
		strings.HasPrefix(path.Clean(u.Path)+"/", config.SelfReturnPath)
}

type BlockedError struct {
	Reason string
}

func (e *BlockedError) Error() string { return "blocked by outbound policy: " + e.Reason }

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

var metadataPrefixes = mustPrefixes(
	"169.254.169.254/32",
	"169.254.170.2/32",
	"169.254.169.123/32",
	"100.100.100.200/32",
	"168.63.129.16/32",
	"192.0.0.192/32",
	"fd00:ec2::/32",
	"fd20:ce::254/128",
)

var specialPrefixes = mustPrefixes(
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.88.99.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"::/128",
	"::1/128",
	"64:ff9b:1::/48",
	"100::/64",
	"2001::/23",
	"2001:db8::/32",
	"3fff::/20",
	"5f00::/16",
	"fc00::/7",
	"fe80::/10",
	"fec0::/10",
	"ff00::/8",
)

var (
	nat64Prefix    = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour      = netip.MustParsePrefix("2002::/16")
	v4Compatible   = netip.MustParsePrefix("::/96")
	v4Translated   = netip.MustParsePrefix("::ffff:0:0:0/96")
	globalUnicast6 = netip.MustParsePrefix("2000::/3")
)

func embeddedIPv4(a netip.Addr) (netip.Addr, bool) {
	// Native IPv6 loopback shares the deprecated IPv4-compatible prefix.
	// Its last bytes are part of ::1 and do not identify an IPv4 peer.
	if !a.Is6() || a.IsLoopback() || a.IsUnspecified() {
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
		if (p.Mode == "local" || p.Mode == "local-private") &&
			!a.IsLoopback() && !(p.Mode == "local-private" && a.IsPrivate()) {
			return &BlockedError{Reason: "the address is outside the permitted local network"}
		}
	}
	for _, a := range candidates {
		if contains(p.AllowCIDRs, a) {
			continue
		}
		if contains(metadataPrefixes, a) {
			return &BlockedError{Reason: fmt.Sprintf("address %s is a cloud metadata service", a)}
		}
		if p.Mode == "local" || p.Mode == "local-private" {
			continue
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
		if a.Is6() && !globalUnicast6.Contains(a) && !nat64Prefix.Contains(a) {
			return &BlockedError{Reason: fmt.Sprintf("address %s is not a global unicast address", a)}
		}
	}
	return nil
}

func (p *Policy) checkPort(port int) error {
	allowed := p.AllowPorts
	if len(allowed) == 0 {
		if p.Mode == "trusted" || p.Origin != "" {
			return nil
		}
		allowed = []int{80, 443}
	}
	if !slices.Contains(allowed, port) {
		return &BlockedError{Reason: fmt.Sprintf("port %d is not permitted", port)}
	}
	return nil
}

func (p *Policy) CheckURL(raw string) (*url.URL, error) {
	if p.exactURL != "" && raw != p.exactURL {
		return nil, &BlockedError{Reason: "the URL is outside the approved resource"}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, &BlockedError{Reason: "the URL cannot be parsed"}
	}
	if u.Opaque != "" || (u.Scheme != "http" && u.Scheme != "https") {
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
	if p.Origin != "" {
		approved, err := url.Parse(p.Origin)
		if err != nil || origin(u) != origin(approved) {
			return nil, &BlockedError{Reason: "the URL is outside the approved origin"}
		}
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
	if addr, err := netip.ParseAddr(host); err == nil {
		if err := p.CheckAddr(addr); err != nil {
			return nil, err
		}
	} else if strings.ContainsAny(host, " \t\r\n\\") {
		return nil, &BlockedError{Reason: "the URL host is invalid"}
	}
	return u, nil
}

func origin(u *url.URL) string {
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

func OriginOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return origin(u)
}

func (p *Policy) underAllowedPrefix(u *url.URL) bool {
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

type returnPeerKey struct{}
type permitPeerKey struct{}
type writeDeadlineKey struct{}

func (p *Policy) control(ctx context.Context, network, address string, _ syscall.RawConn) error {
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
	if host, ok := ctx.Value(returnPeerKey{}).(string); ok {
		ip := ap.Addr().Unmap().WithZone("")
		literal, err := netip.ParseAddr(host)
		if (err == nil && ip != literal.Unmap().WithZone("")) || ((err != nil || p.requireReturnPeers) && !contains(p.SelfReturnPeers, ip)) {
			return &BlockedError{Reason: "the resolved peer is outside the local enrollment"}
		}
	}
	if permit, ok := ctx.Value(permitPeerKey{}).(func(netip.AddrPort) bool); ok && !permit(ap) {
		return &BlockedError{Reason: "the resolved peer is a protected application listener"}
	}
	return p.checkPort(int(ap.Port()))
}

type Client struct {
	policy    *Policy
	transport *http.Transport
	userAgent string
}

func NewClient(policy Policy, userAgent string) *Client {
	p := &policy
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	tr := &http.Transport{
		DialContext:            p.dialPinned,
		Protocols:              protocols,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    10 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     true,
	}
	return &Client{policy: p, transport: tr, userAgent: userAgent}
}

func (c *Client) Policy() *Policy { return c.policy }

func (c *Client) Close() { c.transport.CloseIdleConnections() }

type guardedTransport struct{ client *Client }

// HTTPClient supplies the same egress boundary to integrations that use
// net/http directly. Redirect responses are returned to the calling protocol.
func (c *Client) HTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Transport: guardedTransport{client: c},
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (t guardedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	_, err := t.client.policy.CheckURL(r.URL.String())
	if err == nil && t.client.policy.internalReturn(r.URL) {
		err = &BlockedError{Reason: "an enrolled return needs an application transmission envelope"}
	}
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, err
	}
	r = r.Clone(r.Context())
	r.Header.Del(HeaderSelfReturn)
	return t.client.roundTrip(r)
}

func (c *Client) roundTrip(r *http.Request) (*http.Response, error) {
	if c.policy.CheckAuthority != nil {
		if err := c.policy.CheckAuthority(); err != nil {
			if r.Body != nil {
				_ = r.Body.Close()
			}
			return nil, err
		}
	}
	if (r.Host != "" && r.Host != r.URL.Host) || r.Method == http.MethodConnect {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, &BlockedError{Reason: "alternate hosts and CONNECT are not permitted"}
	}
	r = r.Clone(r.Context())
	r.GetBody = nil
	for name := range r.Header {
		if IsHopHeader(name) {
			delete(r.Header, name)
		}
	}
	// HTTP/1 can retry a replayable request on a reused connection. Each
	// application send owns a fresh transport, so it cannot enter that retry
	// path even if its caller supplied an idempotency header.
	tr := c.transport.Clone()
	defer tr.CloseIdleConnections()
	return tr.RoundTrip(r)
}

type Request struct {
	Mode             string
	Frames           []string
	Method           string
	URL              string
	Headers          [][2]string
	Body             []byte
	Timeout          time.Duration
	MaxResponseBytes int
	ReturnEnvelope   string
	WriteFinished    func()
	WriteDeadline    time.Time
	RequestWritten   func() // Called only after Go reports writing the complete HTTP request.
	PermitPeer       func(netip.AddrPort) bool
	CapturePartial   bool
	// InspectResponseFields observes transport-bounded fields before evidence limits.
	// trailersComplete is true after a successful read to EOF or when the framing cannot carry trailers.
	// The callback must neither modify nor retain the header maps.
	InspectResponseFields func(headers, trailers http.Header, trailersComplete bool)
}

type Response struct {
	CertificateExpiresAt *time.Time
	CloseCode            int
	Frames               []Frame
	Termination          string
	Trailers             [][2]string
	Status               int
	Headers              [][2]string
	Body                 []byte
	Truncated            bool
	OmittedFields        int
	ConnectionFields     map[string]bool
	RemoteAddr           string
	Duration             time.Duration
}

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

type Error struct {
	ExpiredCertificateAt *time.Time
	Kind                 string
	Err                  error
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
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return &Error{Kind: KindCanceled, Err: errors.New("the request was canceled")}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return &Error{Kind: KindDNS, Err: fmt.Errorf("DNS lookup failed for %q", dnsErr.Name)}
	}
	var tlsErr *tls.CertificateVerificationError
	var recordErr tls.RecordHeaderError
	if errors.As(err, &tlsErr) || errors.As(err, &recordErr) || strings.Contains(err.Error(), "tls: ") {
		e := &Error{Kind: KindTLS, Err: errors.New(trimURLError(err))}
		// The peer's leaf lifetime is diagnostic only when verification fails.
		// The failed handshake still prevents the HTTP request from being written.
		if tlsErr != nil && len(tlsErr.UnverifiedCertificates) > 0 {
			expiry := tlsErr.UnverifiedCertificates[0].NotAfter
			if expiry.Before(time.Now()) {
				e.ExpiredCertificateAt = &expiry
			}
		}
		return e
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

func trimURLError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return err.Error()
}

var hopHeaders = map[string]bool{
	"Connection": true, "Proxy-Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true,
	"Proxy-Authorization": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
	"Host": true, "Content-Length": true, "Expect": true,
}

// ConnectionFields identifies hop-specific nominations before bounded
// observation can omit the Connection header itself.
func ConnectionFields(h http.Header) map[string]bool {
	names := make(map[string]bool)
	for _, line := range h.Values("Connection") {
		for name := range strings.SplitSeq(line, ",") {
			names[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
		}
	}
	return names
}

func IsHopHeader(name string) bool { return hopHeaders[http.CanonicalHeaderKey(name)] }

func (c *Client) Do(ctx context.Context, req Request) (*Response, error) {
	u, err := c.policy.CheckURL(req.URL)
	if err != nil {
		return nil, &Error{Kind: KindBlocked, Err: err}
	}
	if (c.policy.internalReturn(u) || req.ReturnEnvelope != "") && (req.ReturnEnvelope == "" ||
		c.policy.SelfReturnEndpoint == nil || c.policy.SelfReturnEndpoint(req.URL) == "") {
		return nil, &Error{Kind: KindBlocked, Err: &BlockedError{Reason: "an enrolled return needs an application transmission envelope"}}
	}
	if req.Mode != "" && (req.ReturnEnvelope != "" || c.policy.internalReturn(u) || req.Method != http.MethodGet) {
		return nil, &Error{Kind: KindBlocked, Err: errors.New("streams require a regular GET destination")}
	}
	timeout := req.Timeout
	if timeout <= 0 || timeout > 2*time.Minute {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if !req.WriteDeadline.IsZero() {
		ctx = context.WithValue(ctx, writeDeadlineKey{}, req.WriteDeadline)
	}
	if req.PermitPeer != nil {
		ctx = context.WithValue(ctx, permitPeerKey{}, req.PermitPeer)
	}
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
		if IsHopHeader(h[0]) || strings.EqualFold(h[0], HeaderSelfReturn) ||
			(req.Mode == "websocket" && strings.HasPrefix(strings.ToLower(h[0]), "sec-websocket-")) {
			continue
		}
		hreq.Header.Add(h[0], h[1])
	}
	if req.ReturnEnvelope != "" {
		hreq.Header.Set(HeaderSelfReturn, req.ReturnEnvelope)
		ctx = context.WithValue(ctx, returnPeerKey{}, u.Hostname())
	}
	if hreq.Header.Get("User-Agent") == "" {
		hreq.Header.Set("User-Agent", c.userAgent)
	}
	hreq.Header.Set("Accept-Encoding", "identity")

	start := time.Now()
	if req.WriteFinished != nil || req.RequestWritten != nil {
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
			if req.RequestWritten != nil && info.Err == nil {
				req.RequestWritten()
			}
			if req.WriteFinished != nil {
				req.WriteFinished()
			}
		}})
	}
	if req.Mode == "websocket" {
		if len(req.Frames) > 4 {
			return nil, &Error{Kind: KindBlocked, Err: errors.New("too many outgoing frames")}
		}
		for _, frame := range req.Frames {
			if len(frame) > streamFrameBytes {
				return nil, &Error{Kind: KindBlocked, Err: errors.New("outgoing frame exceeds the byte limit")}
			}
		}
		req.URL = u.String()
		return c.webSocket(ctx, req, hreq.Header)
	}
	if req.Mode == "sse" {
		hreq.Header.Set("Accept", "text/event-stream")
	}
	hreq = hreq.WithContext(withConnTrace(ctx, &remote))
	resp, err := c.roundTrip(hreq)
	if err != nil {
		return nil, classify(ctx, err)
	}
	defer resp.Body.Close()

	out := &Response{Status: resp.StatusCode, RemoteAddr: remote}
	if resp.TLS != nil && len(resp.TLS.VerifiedChains) > 0 {
		expires := resp.TLS.VerifiedChains[0][0].NotAfter
		out.CertificateExpiresAt = &expires
	}
	if req.CapturePartial {
		out.ConnectionFields = ConnectionFields(resp.Header)
	}
	var partial error
	if req.Mode == "sse" && resp.StatusCode == http.StatusOK {
		contentType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if contentType == "text/event-stream" {
			readEventStream(ctx, resp.Body, out)
		} else {
			out.Termination = "unexpected_content_type"
		}
	} else {
		max := req.MaxResponseBytes
		if max <= 0 {
			max = 64 << 10
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, int64(max)+1))
		if len(body) > max {
			body = body[:max]
			out.Truncated = true
		}
		if err != nil {
			if len(body) == 0 && !req.CapturePartial {
				return nil, classify(ctx, err)
			}
			out.Termination = "incomplete"
			if req.CapturePartial {
				partial = classify(ctx, err)
			}
		}
		out.Body = body
	}
	if req.InspectResponseFields != nil {
		// Go accepts undeclared trailers on chunked responses. Hitting the
		// local body limit is not proof that the trailer section was read.
		canCarryTrailers := resp.ProtoMajor >= 2 || slices.Contains(resp.TransferEncoding, "chunked") ||
			len(resp.Trailer) != 0 || len(resp.Header.Values("Trailer")) != 0
		trailersComplete := !canCarryTrailers || (!out.Truncated && out.Termination == "")
		req.InspectResponseFields(resp.Header, resp.Trailer, trailersComplete)
	}
	headers, omittedHeaders := responseFields(resp.Header, req.CapturePartial)
	trailers, omittedTrailers := responseFields(resp.Trailer, req.CapturePartial)
	out.Headers, out.Trailers, out.OmittedFields = headers, trailers, omittedHeaders+omittedTrailers
	out.Duration = time.Since(start)
	return out, partial
}

func boundedHeaders(headers http.Header) [][2]string {
	fields, _ := responseFields(headers, false)
	return fields
}

func responseFields(headers http.Header, exact bool) ([][2]string, int) {
	omitted := 0
	result := make([][2]string, 0, len(headers))

	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		for _, v := range headers[name] {
			if len(result) >= 100 || (exact && len(v) > 4096) {
				omitted++
				continue
			}
			if len(v) > 4096 {
				v = v[:4096]
				omitted++
			}
			result = append(result, [2]string{name, v})
		}
	}
	return result, omitted
}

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

// AgentServicePolicy restricts the local agent to an explicitly consented
// numeric loopback service and a fixed request target. There is no DNS or
// environment proxy fallback for service traffic.
func AgentServicePolicy(raw string) (Policy, error) {
	p := Policy{Mode: "local", Origin: raw}
	u, err := p.CheckURL(raw)
	if err != nil {
		return Policy{}, err
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil || !addr.IsLoopback() || addr.Zone() != "" || u.Port() == "" || u.RawQuery != "" || u.ForceQuery ||
		u.RawPath != "" || u.Path == "" || path.Clean(u.Path) != u.Path || strings.Contains(u.Path, "\\") ||
		strings.HasPrefix(u.Path, "/internal/") || strings.HasPrefix(u.Path, "/api/") || strings.Contains(raw, "#") {
		return Policy{}, &BlockedError{Reason: "agent services require an exact loopback IP, port and path"}
	}
	return p, nil
}

// AgentReturnTarget validates the resource recorded in the local manifest.
func AgentReturnTarget(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.RawPath != "" || strings.Contains(raw, "#") {
		return nil, &BlockedError{Reason: "invalid designated return URL"}
	}
	ep, ok := strings.CutPrefix(u.Path, config.SelfReturnPath)
	ip, _ := netip.ParseAddr(u.Hostname())
	if !ok || !ids.Valid(ep) || u.Hostname() == "" || (u.Scheme != "https" && !(u.Scheme == "http" && ip.IsLoopback())) {
		return nil, &BlockedError{Reason: "invalid designated return endpoint"}
	}
	return u, nil
}

// ReturnGrant checks the installation policy before disclosing a capture to
// the agent. The agent repeats address restrictions where DNS is resolved.
func (p *Policy) ReturnGrant(raw string) (*api.TunnelReturnPolicy, error) {
	u, err := p.CheckURL(raw)
	if err != nil {
		return nil, err
	}
	peers := p.SelfReturnPeers
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && len(peers) == 0 {
		ip = ip.Unmap()
		peers = []netip.Prefix{netip.PrefixFrom(ip, ip.BitLen())}
	}
	grant := &api.TunnelReturnPolicy{Mode: p.Mode, AllowPorts: p.AllowPorts, RequireHTTPS: p.RequireHTTPS}
	for _, prefix := range peers {
		grant.Peers = append(grant.Peers, prefix.String())
	}
	for _, prefix := range p.AllowCIDRs {
		grant.AllowCIDRs = append(grant.AllowCIDRs, prefix.String())
	}
	for _, prefix := range p.DenyCIDRs {
		grant.DenyCIDRs = append(grant.DenyCIDRs, prefix.String())
	}
	_, err = AgentReturnPolicy(raw, grant)
	return grant, err
}

// AgentReturnPolicy intersects the enrolled peer set with the installation's
// address policy and constrains the transport to the exact reviewed resource.
func AgentReturnPolicy(raw string, grant *api.TunnelReturnPolicy) (Policy, error) {
	u, err := AgentReturnTarget(raw)
	if err != nil {
		return Policy{}, err
	}
	if grant == nil || len(grant.Peers) == 0 || len(grant.Peers) > 128 {
		return Policy{}, &BlockedError{Reason: "missing or oversized return peer policy"}
	}
	switch grant.Mode {
	case "strict", "trusted", "local", "local-private":
	default:
		return Policy{}, &BlockedError{Reason: "invalid installation outbound mode"}
	}
	p := Policy{exactURL: raw, Mode: grant.Mode, AllowPorts: grant.AllowPorts,
		RequireHTTPS: grant.RequireHTTPS || u.Scheme == "https", requireReturnPeers: true,
		DenyCIDRs: append([]netip.Prefix(nil), metadataPrefixes...)}
	for _, text := range grant.Peers {
		prefix, err := netip.ParsePrefix(text)
		if err != nil || prefix.Bits() == 0 {
			return Policy{}, &BlockedError{Reason: "invalid return peer policy"}
		}
		p.SelfReturnPeers = append(p.SelfReturnPeers, prefix.Masked())
	}
	for _, list := range []struct {
		values []string
		target *[]netip.Prefix
	}{{grant.AllowCIDRs, &p.AllowCIDRs}, {grant.DenyCIDRs, &p.DenyCIDRs}} {
		for _, text := range list.values {
			prefix, err := netip.ParsePrefix(text)
			if err != nil {
				return Policy{}, &BlockedError{Reason: "invalid installation outbound CIDR"}
			}
			*list.target = append(*list.target, prefix.Masked())
		}
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !contains(p.SelfReturnPeers, ip.Unmap()) {
		return Policy{}, &BlockedError{Reason: "the return address is outside the local enrollment"}
	}
	p.SelfReturnEndpoint = func(candidate string) string {
		if candidate == raw {
			return strings.TrimPrefix(u.Path, config.SelfReturnPath)
		}
		return ""
	}
	p.SelfReturnHost = func(host, scheme string) bool { return strings.EqualFold(host, u.Host) && scheme == u.Scheme }
	_, err = p.CheckURL(raw)
	return p, err
}

func agentApplicationHeader(name string) bool {
	canon := http.CanonicalHeaderKey(name)
	if !rules.ValidHeaderName(name) || IsHopHeader(canon) || redact.IsSensitiveHeader(canon) {
		return false
	}
	for _, prefix := range []string{"X-Wrongendpoint-", "X-Forwarded-", "X-Original-", "X-Rewrite-", "X-Real-", "X-Remote-", "X-Authenticated-", "X-Auth-", "X-Proxy-", "Proxy-", "X-Envoy-", "Cf-", "X-Forward-", "X-Amzn-", "True-Client-"} {
		if strings.HasPrefix(canon, prefix) {
			return false
		}
	}
	switch canon {
	case "Forwarded", "Via", "Authorization", "Cookie", "Cookie2", "Host", "Content-Length", "Accept-Encoding", "User-Agent", "Referer", "Origin",
		"Remote-User", "X-Http-Method-Override", "X-Http-Method", "X-Method-Override", "X-Original-Method", "X-Host", "X-Url-Scheme", "X-Cluster-Client-Ip", "X-Client-Ip", "X-Client-Cert", "X-User", "X-User-Id", "X-Request-Uri", "X-Accel-Redirect", "X-Forwarded":
		return false
	}
	return true
}

// AgentConsentHeaders gives the server and local manifest the same canonical
// representation. Reserved transport and trust headers cannot be consented.
func AgentConsentHeaders(names []string) ([]string, error) {
	if len(names) > 32 {
		return nil, &BlockedError{Reason: "too many consented application headers"}
	}
	result := make([]string, 0, len(names))
	for _, name := range names {
		name = http.CanonicalHeaderKey(strings.TrimSpace(name))
		if !agentApplicationHeader(name) || name == "Content-Type" {
			return nil, &BlockedError{Reason: "this header cannot be consented"}
		}
		result = append(result, name)
	}
	slices.Sort(result)
	return slices.Compact(result), nil
}

func AgentHeaderAllowed(name, value string, consent []string) bool {
	canon := http.CanonicalHeaderKey(name)
	return agentApplicationHeader(canon) && (canon == "Content-Type" || slices.Contains(consent, canon)) &&
		rules.ValidHeaderValue(value) && value != redact.Mask && !ids.ContainsControlCredential(value)
}
