package httpapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (s *Server) registerCapture() {
	const tag = "Capture"
	shares := perm(api.RoleMember, "events:share")
	type issueIn struct {
		IDIn
		Body struct {
			LifetimeSeconds int `json:"lifetime_seconds" minimum:"60" maximum:"86400"`
		}
	}
	regAtomic(s, http.MethodPost, "/events/{id}/shares", "create-capture-share", tag, "Create a time-limited capture share", shares,
		func(ctx context.Context, in *issueIn) (*Out[store.CaptureShare], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("events:read") || p.IsDemo {
				return nil, errForbidden("Create a share from a workspace with event read access.")
			}
			row, err := s.store.CreateCaptureShare(ctx, p.WorkspaceID, in.ID, in.Body.LifetimeSeconds)
			if err != nil {
				return nil, s.mapStoreErr(err, "share")
			}
			if err := s.audit(ctx, "event.share", "event", in.ID, map[string]any{"share_id": row.ID}); err != nil {
				return nil, err
			}
			return out(*row), nil
		}, status(http.StatusCreated))
	reg(s, http.MethodGet, "/events/{id}/shares", "list-capture-shares", tag, "List active event shares", shares,
		func(ctx context.Context, in *IDIn) (*Out[[]store.CaptureShare], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("events:read") {
				return nil, errForbidden("Reading shares requires events:read.")
			}
			events, err := s.store.EventSummaries(ctx, p.WorkspaceID, []string{in.ID})
			if err != nil {
				return nil, s.mapStoreErr(err, "event")
			}
			if len(events) == 0 {
				return nil, errNotFound("event")
			}
			rows, err := s.store.CaptureShares(ctx, p.WorkspaceID, in.ID)
			return out(rows), s.mapStoreErr(err, "shares")
		})
	regAtomic(s, http.MethodDelete, "/event-shares/{id}", "revoke-capture-share", tag, "Revoke an event share", shares,
		func(ctx context.Context, in *IDIn) (*struct{}, error) {
			if err := s.store.RevokeCaptureShare(ctx, mustPrincipal(ctx).WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "share")
			}
			return nil, s.audit(ctx, "event.share_revoke", "capture_share", in.ID, nil)
		}, status(http.StatusNoContent))
	type sharedIn struct {
		IDIn
		Credential string `header:"X-WrongEndpoint-Share" maxLength:"80"`
	}
	type sharedCapture struct {
		Method  string        `json:"method"`
		Path    string        `json:"path"`
		Query   string        `json:"query"`
		Headers []api.Header  `json:"headers"`
		Body    api.EventBody `json:"body"`
	}
	reg(s, http.MethodGet, "/event-shares/{id}", "get-shared-capture", tag, "Read a projected capture by share capability", permPublic,
		func(ctx context.Context, in *sharedIn) (*Out[sharedCapture], error) {
			if len(in.Credential) != 51 {
				return nil, s.mapStoreErr(store.ErrNotFound, "share")
			}
			var result sharedCapture
			err := s.store.Atomic(ctx, func(ctx context.Context) error {
				ev, err := s.store.SharedCapture(ctx, in.ID, in.Credential)
				if err != nil {
					return err
				}
				if err := s.projectEvent(ctx, ev); err != nil {
					return err
				}
				headers := make([]api.Header, 0, len(ev.Headers))
				for _, h := range ev.Headers {
					// Share only representation metadata. Sender-specific header
					// names and values can themselves carry credentials.
					switch strings.ToLower(h.Name) {
					case "content-type", "content-encoding":
						headers = append(headers, h)
					}
				}
				result = sharedCapture{Method: ev.Method, Path: ev.Path, Query: redact.RawQuery(ev.Query), Headers: headers, Body: displayBody(ev.Body, false)}
				if err := s.store.InsertAudit(ctx, s.store.DB(ctx), store.AuditRecord{WorkspaceID: ev.WorkspaceID, ActorType: "system",
					ActorLabel: "Share capability", Action: "event.share_read", TargetType: "capture_share", TargetID: in.ID}); err != nil {
					return newError(503, "audit_unavailable", "The required audit record could not be saved.")
				}
				return nil
			})
			if err != nil {
				return nil, s.mapStoreErr(err, "share")
			}
			return out(result), nil
		})

	admin := perm(api.RoleAdmin, "endpoints:write")
	reg(s, http.MethodGet, "/endpoints/{id}/observers", "list-capture-observers", tag, "List event observers", perm(api.RoleViewer, "endpoints:read"),
		func(ctx context.Context, in *IDIn) (*Out[[]store.CaptureObserver], error) {
			ws := mustPrincipal(ctx).WorkspaceID
			if _, err := s.store.GetEndpoint(ctx, ws, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "endpoint")
			}
			rows, err := s.store.CaptureObservers(ctx, ws, in.ID)
			return out(rows), s.mapStoreErr(err, "capture observers")
		})
	type saveObserver struct {
		Body struct {
			EndpointID    string `json:"endpoint_id" format:"uuid"`
			ID            string `json:"id,omitempty" format:"uuid"`
			Revision      int64  `json:"revision,omitempty" minimum:"1"`
			Name          string `json:"name" minLength:"1" maxLength:"100"`
			Enabled       bool   `json:"enabled"`
			AllowUnsigned bool   `json:"allow_unsigned"`
		}
	}
	regAtomic(s, http.MethodPost, "/capture-observers", "save-capture-observer", tag, "Save a revisioned event observer", admin,
		func(ctx context.Context, in *saveObserver) (*Out[store.CaptureObserver], error) {
			b := in.Body
			if (b.ID == "") != (b.Revision == 0) || strings.TrimSpace(b.Name) == "" {
				return nil, errInvalid("revision", "Enter a name and include the current revision when editing an observer.")
			}
			o, err := s.store.SaveCaptureObserver(ctx, mustPrincipal(ctx).WorkspaceID, store.CaptureObserver{
				ID: b.ID, EndpointID: b.EndpointID, Revision: b.Revision, Name: strings.TrimSpace(b.Name), Enabled: b.Enabled, AllowUnsigned: b.AllowUnsigned,
			})
			if err != nil {
				return nil, s.mapStoreErr(err, "observer revision")
			}
			if err := s.audit(ctx, "capture_observer.save", "capture_observer", o.ID, map[string]any{"revision": o.Revision, "allow_unsigned": o.AllowUnsigned}); err != nil {
				return nil, err
			}
			return out(*o), nil
		})
}
