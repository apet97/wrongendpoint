package httpapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/pkg/api"
)

// Masking of outbound requests.
//
// A delivery request is built from a captured event. Every view of it (attempt history,
// request previews) masks what the event detail masks: credential-like query
// parameters, credential headers, the headers and body fields that the endpoint
// configures, and the body patterns. delivery.Finalize already masks credential headers
// and destination credentials with deliveryMask.

const deliveryMask = "••••••••"

// redactionOfEvent returns the redaction settings that apply to an event. A failed
// lookup falls back to no configured fields: the built-in masks still apply.
func (s *Server) redactionOfEvent(ctx context.Context, ws, eventID string) api.Redaction {
	r, err := s.store.EventRedaction(ctx, ws, eventID)
	if err != nil {
		s.log.Warn("load redaction settings", "event_id", eventID, "error", err)
	}
	return r
}

// maskURL masks credential-like query parameters of a URL.
func maskURL(raw string) string {
	i := strings.IndexByte(raw, '?')
	if i < 0 {
		return raw
	}
	return raw[:i+1] + redact.RawQuery(raw[i+1:])
}

// maskHeaders masks credential headers and the configured header names. It returns a copy.
func maskHeaders(headers []api.Header, cfg api.Redaction) []api.Header {
	extra := map[string]bool{}
	for _, name := range cfg.Headers {
		extra[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
	}
	out := make([]api.Header, len(headers))
	for i, h := range headers {
		out[i] = h
		if h.Value == deliveryMask || strings.HasSuffix(h.Value, " "+deliveryMask) {
			continue // already masked by delivery.Finalize
		}
		if delivery.IsSensitiveHeader(h.Name) || extra[http.CanonicalHeaderKey(h.Name)] {
			out[i].Value = deliveryMask
		}
	}
	return out
}

// maskPreview applies the masks to a rendered request preview.
func maskPreview(p *api.RequestPreview, body []byte, cfg api.Redaction) {
	p.URL = maskURL(p.URL)
	p.Headers = maskHeaders(p.Headers, cfg)
	masked, _, changed := redact.Body(body, cfg)
	p.Body = displayBody(masked, changed)
	p.Body.Size = len(body)
}
