package ingest

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wrongendpoint/wrongendpoint/internal/netutil"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

// MaxResponseDelay bounds the configured response delay.
const MaxResponseDelay = 30 * time.Second

// HeadersFromRequest returns the request headers in a stable order. net/http does not
// expose the original header order, so headers are sorted by name; values keep their order.
func HeadersFromRequest(r *http.Request) []api.Header {
	names := make([]string, 0, len(r.Header))
	for name := range r.Header {
		names = append(names, name)
	}
	sortStrings(names)
	out := make([]api.Header, 0, len(names)+1)
	if r.Host != "" {
		out = append(out, api.Header{Name: "Host", Value: r.Host})
	}
	for _, name := range names {
		for _, v := range r.Header[name] {
			out = append(out, api.Header{Name: name, Value: v})
		}
	}
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// SplitTokenPath splits "/in/<token>/rest" (after the prefix was removed) into token and rest.
func SplitTokenPath(escapedPath, prefix string) (token, rest string) {
	p := strings.TrimPrefix(escapedPath, prefix)
	token, rest, found := strings.Cut(p, "/")
	if found {
		rest = "/" + rest
	} else {
		rest = "/"
	}
	return token, rest
}

// Handler serves POST|GET|... /in/{token}[/path].
func (s *Service) Handler() http.Handler {
	scanLimiter := netutil.NewKeyedLimiter(2, 20, 100_000) // unknown-token probes per client address
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, rest := SplitTokenPath(r.URL.EscapedPath(), "/in/")
		ip := netutil.ClientIP(r, s.cfg.TrustedProxies)
		write := func(res Result) {
			extra := map[string]string{}
			if res.EventID != "" {
				extra["X-Wrongendpoint-Event-Id"] = res.EventID
			}
			if res.RetryAfter > 0 {
				extra["Retry-After"] = strconv.Itoa(res.RetryAfter)
			}
			WriteUntrusted(w, res.Status, res.Headers, []byte(res.Body), extra)
		}
		if len(token) < 8 || len(token) > 64 {
			write(refuse(http.StatusNotFound, "endpoint_not_found", "No endpoint exists at this URL."))
			return
		}
		maxBody, refusal := s.Lookup(r.Context(), token)
		if refusal != nil {
			if refusal.Status == http.StatusNotFound && !scanLimiter.Allow(ip) {
				r := refuse(http.StatusTooManyRequests, "rate_limited", "Too many requests to unknown endpoints.")
				r.RetryAfter = 30
				write(r)
				return
			}
			write(*refusal)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(maxBody)))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				write(refuse(http.StatusRequestEntityTooLarge, "payload_too_large", "The request body exceeds the limit of "+strconv.Itoa(maxBody)+" bytes."))
				return
			}
			write(refuse(http.StatusBadRequest, "bad_request", "The request body could not be read."))
			return
		}
		res := s.Capture(r.Context(), token, &Request{
			Method: r.Method, Path: rest, RawQuery: r.URL.RawQuery, Headers: HeadersFromRequest(r), Body: body,
			RemoteAddr: ip, Host: r.Host, Proto: r.Proto, TLS: netutil.ForwardedTLS(r, s.cfg.TrustedProxies),
			Origin: "ingest", RequestID: w.Header().Get("X-Request-Id"),
		})
		if res.DelayMs > 0 && res.ErrorCode == "" {
			delay := min(time.Duration(res.DelayMs)*time.Millisecond, MaxResponseDelay)
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		write(res)
	})
}
