package httpapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const deliveryMask = "••••••••"

func (s *Server) redactionOfEvent(ctx context.Context, ws, eventID string) api.Redaction {
	r, err := s.store.EventRedaction(ctx, ws, eventID)
	if err != nil {
		s.log.Warn("load redaction settings", "event_id", eventID, "error", err)
	}
	return r
}

// projectEvent prepares the input before evaluating any caller-controlled expression.
func (s *Server) projectEvent(ctx context.Context, ev *store.EventRow) error {
	cfg, err := s.store.CapturedTestRedaction(ctx, ev.WorkspaceID, ev.ID)
	if err != nil {
		return s.mapStoreErr(err, "event redaction")
	}
	ev.Project(cfg)
	return nil
}

func (s *Server) computationEvent(ctx context.Context, id string, original bool) (*store.EventRow, error) {
	p := mustPrincipal(ctx)
	if !p.HasScope("events:read") {
		return nil, errForbidden("Reading the source event requires events:read.")
	}
	if original && !(canReveal(p) && p.HasScope("diagnostics:original")) {
		return nil, errForbidden("An original diagnostic requires reveal and diagnostic access.")
	}
	ev, err := s.store.GetEvent(ctx, p.WorkspaceID, id)
	if err != nil {
		return nil, s.mapStoreErr(err, "The event")
	}
	if !original {
		if err = s.projectEvent(ctx, ev); err != nil {
			return nil, err
		}
	}
	return ev, nil
}

func maskURL(raw string) string {
	i := strings.IndexByte(raw, '?')
	if i < 0 {
		return raw
	}
	return raw[:i+1] + redact.RawQuery(raw[i+1:])
}

func maskHeaders(headers []api.Header, cfg api.Redaction) []api.Header {
	extra := map[string]bool{}
	for _, name := range cfg.Headers {
		extra[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
	}
	out := make([]api.Header, len(headers))
	for i, h := range headers {
		out[i] = h
		if h.Value == deliveryMask || h.Value == "Bearer "+deliveryMask || h.Value == "Basic "+deliveryMask {
			continue
		}
		if delivery.IsSensitiveHeader(h.Name) || extra[http.CanonicalHeaderKey(h.Name)] {
			out[i].Value = deliveryMask
		}
	}
	return out
}

func maskPreview(p *api.RequestPreview, body []byte, cfg api.Redaction) {
	p.URL = maskURL(p.URL)
	p.Headers = maskHeaders(p.Headers, cfg)
	masked, _, changed := redact.Body(body, cfg)
	p.Body = displayBody(masked, changed)
	p.Body.Size = len(body)
}
