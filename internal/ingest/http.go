package ingest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/metrics"
	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const MaxResponseDelay = 30 * time.Second

func HeadersFromRequest(r *http.Request) []api.Header {
	out := flattenHeaders(r.Header)
	if r.Host != "" {
		out = append([]api.Header{{Name: "Host", Value: r.Host}}, out...)
	}
	return out
}

func flattenHeaders(headers http.Header) []api.Header {
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sortStrings(names)
	out := make([]api.Header, 0, len(names))
	for _, name := range names {
		for _, v := range headers[name] {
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

func (s *Service) Handler(transport func(context.Context) (string, bool), cleanTrailers func(context.Context, http.Header) int) http.Handler {
	scanLimiter := netutil.NewKeyedLimiter(2, 20, 100_000)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, rest := SplitTokenPath(r.URL.EscapedPath(), "/in/")
		ip, secure := transport(r.Context())
		write := func(res Result) {
			prepared := res.prepared
			if prepared == nil {
				prepared = res.prepare(r.Method, w.Header().Get("X-Request-Id"))
			}
			controller := http.NewResponseController(w)
			deadline := time.Now().Add(time.Minute)
			if res.settleBy != nil {
				deadline = *res.settleBy
			}
			_ = controller.SetWriteDeadline(deadline)
			complete := prepared.write(w)
			if res.EventID != "" {
				complete = complete && controller.Flush() == nil && r.Context().Err() == nil
				s.recordResponse(r.Context(), res, complete)
			}
		}
		if len(token) < 8 || len(token) > 64 {
			write(refuse(http.StatusNotFound, "endpoint_not_found", "No endpoint exists at this URL."))
			return
		}
		maxBody, refusal := s.Lookup(r.Context(), token, ip)
		if refusal != nil {
			if refusal.ErrorCode == "ip_not_allowed" {
				metrics.IngestRequests.WithLabelValues(refusal.ErrorCode).Inc()
			}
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
		// The response clock starts at durable admission. No response
		// bytes are written while the store is waiting to admit the capture.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		res := s.Capture(r.Context(), token, &Request{
			WireURI: r.URL.RequestURI(), Method: r.Method, Path: rest, RawQuery: r.URL.RawQuery, Headers: HeadersFromRequest(r), Body: body,
			RemoteAddr: ip, Host: r.Host, Proto: r.Proto, TLS: secure,
			Origin: "ingest", PublicResponse: true, TokenOnlyPath: r.URL.EscapedPath() == "/in/"+token, ForceQuery: r.URL.ForceQuery, HasBody: r.Body != http.NoBody || r.Header.Get("Content-Length") != "",
			OmittedFields: cleanTrailers(r.Context(), r.Trailer), Trailers: flattenHeaders(r.Trailer), RequestID: w.Header().Get("X-Request-Id"),
		})
		if res.DelayMs > 0 && res.ErrorCode == "" {
			delay := min(time.Duration(res.DelayMs)*time.Millisecond, MaxResponseDelay)
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				s.recordResponse(r.Context(), res, false)
				return
			}
		}
		write(res)
	})
}
