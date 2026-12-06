package store

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/apet97/wrongendpoint/internal/secrets"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type eventMeta struct{ Query, ContentType, Host, UserAgent, RemoteAddr, RequestID string }
type eventDetails struct {
	Headers      []api.Header
	Verification *signature.Outcome
	SchemaErrors []string
}
type summaryRow struct {
	api.Event
	SealedMeta []byte
}

func eventPart(ws, id, part string) string { return "event/v1/" + ws + "/" + id + "/" + part }
func (s *Store) sealEvent(e *EventRow) error {
	b, err := s.Box.EventWorkspace(e.WorkspaceID)
	if err != nil {
		return err
	}
	seal := func(part string, v any) ([]byte, error) {
		raw, e2 := json.Marshal(v)
		if e2 != nil {
			return nil, e2
		}
		return b.Seal(raw, eventPart(e.WorkspaceID, e.ID, part))
	}
	if e.SealedMeta, err = seal("summary", eventMeta{e.Query, e.ContentType, e.Host, e.UserAgent, e.RemoteAddr, e.RequestID}); err != nil {
		return err
	}
	if e.SealedDetails, err = seal("details", eventDetails{e.Headers, e.Verification, e.SchemaErrors}); err != nil {
		return err
	}
	if e.Body, err = b.Seal(e.Body, eventPart(e.WorkspaceID, e.ID, "body")); err != nil {
		return err
	}
	e.Headers = []api.Header{}
	e.Query, e.ContentType, e.Host, e.UserAgent, e.RemoteAddr, e.RequestID = "", "", "", "", "", ""
	e.Verification = nil
	e.SchemaErrors = nil
	e.SearchText = strings.ToLower(e.Path)
	return nil
}
func openEventMeta(b *secrets.Box, ws string, e *api.Event, cipher []byte) error {
	raw, err := b.Open(cipher, eventPart(ws, e.ID, "summary"))
	if err != nil {
		return err
	}
	var m eventMeta
	if err = json.Unmarshal(raw, &m); err != nil {
		return err
	}
	e.Query, e.ContentType, e.Host, e.UserAgent = m.Query, m.ContentType, m.Host, m.UserAgent
	e.RemoteAddr, e.RequestID = m.RemoteAddr, m.RequestID
	return nil
}

var ErrProtectedCapture = errors.New("the capture contains a protected request target")

// A legacy public event may contain platform fields in either storage format.
func (s *Store) openEvent(e *EventRow) error {
	if err := s.decryptEvent(e); err != nil {
		return err
	}
	if e.Origin != "ingest" {
		return nil
	}
	if s.filterPublicSummary(&e.Event) {
		return ErrProtectedCapture
	}
	kept := e.Headers[:0]
	for _, field := range e.Headers {
		if value, ok := s.dataCredentials.PublicHeader(field.Name, field.Value); ok {
			field.Value = value
			kept = append(kept, field)
		}
	}
	clear(e.Headers[len(kept):])
	e.Headers = kept
	return nil
}

// filterPublicSummary reports whether using the original target must be denied.
func (s *Store) filterPublicSummary(e *api.Event) bool {
	if e.Origin != "ingest" {
		return false
	}
	// Old request IDs could be supplied verbatim by a browser, including
	// opaque cookie values. Only expose IDs in the server-generated format.
	if len(e.RequestID) != 20 || !strings.HasPrefix(e.RequestID, "req_") ||
		strings.Trim(e.RequestID[4:], "abcdefghijklmnopqrstuvwxyz234567") != "" {
		e.RequestID = "req_" + e.ID
	}
	e.UserAgent, _ = s.dataCredentials.PublicHeader("User-Agent", e.UserAgent)
	e.ContentType, _ = s.dataCredentials.PublicHeader("Content-Type", e.ContentType)
	path, err := url.PathUnescape(e.Path)
	if err != nil || s.dataCredentials.ProtectedTarget(&url.URL{Path: path, RawQuery: e.Query}) {
		e.Path, e.Query = "[protected]", ""
		return true
	}
	return false
}

func (s *Store) decryptEvent(e *EventRow) error {
	if e.SealedMeta == nil {
		return nil
	}
	b, err := s.Box.EventWorkspace(e.WorkspaceID)
	if err != nil {
		return err
	}
	if err = openEventMeta(b, e.WorkspaceID, &e.Event, e.SealedMeta); err != nil {
		return err
	}
	raw, err := b.Open(e.SealedDetails, eventPart(e.WorkspaceID, e.ID, "details"))
	if err != nil {
		return err
	}
	var data eventDetails
	if err = json.Unmarshal(raw, &data); err != nil {
		return err
	}
	e.Headers, e.Verification, e.SchemaErrors = data.Headers, data.Verification, data.SchemaErrors
	e.Body, err = b.Open(e.Body, eventPart(e.WorkspaceID, e.ID, "body"))
	return err
}
func (s *Store) readSummaries(ctx context.Context, ws, query string, args ...any) ([]api.Event, error) {
	rows, err := queryAll[summaryRow](ctx, s.Pool, query, args...)
	if err != nil {
		return nil, err
	}
	result := make([]api.Event, len(rows))
	var box *secrets.Box
	for i, r := range rows {
		result[i] = r.Event
		if r.SealedMeta != nil {
			if box == nil {
				box, err = s.Box.EventWorkspace(ws)
				if err != nil {
					return nil, err
				}
			}
			if err = openEventMeta(box, ws, &result[i], r.SealedMeta); err != nil {
				return nil, err
			}
		}
		s.filterPublicSummary(&result[i])
	}
	return result, nil
}
func (s *Store) readFullEvents(ctx context.Context, query string, args ...any) ([]EventRow, error) {
	rows, err := queryAll[EventRow](ctx, s.Pool, query, args...)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if err = s.openEvent(&rows[i]); err != nil {
			return nil, err
		}
	}
	return rows, nil
}
