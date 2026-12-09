package store

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"net/url"
	"strings"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/secrets"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type eventMeta struct{ Query, ContentType, Host, UserAgent, RemoteAddr, RequestID string }
type eventDetails struct {
	Exchange     *api.CaptureExchange `json:",omitempty"`
	Headers      []api.Header
	Verification *signature.Outcome
	SchemaErrors []string
}

// Summary reads need only the original Cookie fields to recognize
// aliases. For sealed events those fields live inside the authenticated details.
const cookieCols = `jsonb_path_query_array(ev.headers, '$[*] ? (@.name like_regex "^cookie$" flag "i")') AS cookies, ev.sealed_details`
const summaryCols = eventCols + ", " + cookieCols + `, EXISTS (SELECT 1 FROM endpoints ep WHERE ep.id=ev.endpoint_id AND ep.workspace_id=ev.workspace_id AND
        (jsonb_array_length(coalesce(nullif(ep.redaction->'json_fields','null'),'[]'))>0 OR jsonb_array_length(coalesce(nullif(ep.redaction->'patterns','null'),'[]'))>0)) AS protect_verdict`

type cookieRow struct {
	Cookies       []api.Header
	SealedDetails []byte
}

type summaryRow struct {
	ProtectVerdict bool
	api.Event
	cookieRow
	SealedMeta []byte
}

func openEventDetails(b *secrets.Box, ws, id string, cipher []byte) (eventDetails, error) {
	var details eventDetails
	raw, err := b.Open(cipher, eventPart(ws, id, "details"))
	if err != nil {
		return details, err
	}
	err = json.Unmarshal(raw, &details)
	return details, err
}

func (s *Store) originalHeaders(ws, id string, plain []api.Header, sealed []byte) ([]api.Header, error) {
	if sealed == nil {
		return plain, nil
	}
	box, err := s.Box.EventWorkspace(ws)
	if err != nil {
		return nil, err
	}
	details, err := openEventDetails(box, ws, id, sealed)
	return details.Headers, err
}

// The saved transform belongs to the delivery. A later route edit cannot
// establish the provenance of any field in an earlier wire snapshot.
type AttemptSource struct {
	Credentials   config.DataCredentials
	Protected     bool
	forwarded     map[api.Header]bool
	privateValues []string
}

// Forwarded fields keep their order and multiplicity. Values computed from a
// protected input can encode it even when they share no text with the input.
func (s AttemptSource) AllowsHeader(h api.Header) bool {
	if !s.Protected {
		return true
	}
	h.Name = http.CanonicalHeaderKey(h.Name)
	if s.forwarded != nil && !s.forwarded[h] {
		return false
	}
	for _, private := range s.privateValues {
		if private != "" && (strings.Contains(h.Value, private) || strings.Contains(h.Name, private)) {
			return false
		}
	}
	return !s.Credentials.ContainsOutputCredential(h.Name) && !s.Credentials.ContainsOutputCredential(h.Value)
}

func (s *Store) HistoricalAttemptSource(ctx context.Context, ws, deliveryID string) (AttemptSource, error) {
	type sourceRow struct {
		EventRow
		SetHeaders []string
	}
	row, err := queryOne[sourceRow](ctx, s.Pool, `SELECT ev.id, ev.origin, ev.path, ev.query, ev.headers, ev.sealed_meta, ev.sealed_details,
		ARRAY(SELECT jsonb_object_keys(dl.transform->'set_headers')
			UNION ALL SELECT h->>'name' FROM jsonb_array_elements(dl.request_override->'set_headers') h) AS set_headers
		FROM deliveries dl JOIN events ev ON (ev.workspace_id,ev.id)=(dl.workspace_id,dl.event_id)
		WHERE dl.workspace_id=$1 AND dl.id=$2 AND `+sequenceEvidenceVisible, ws, deliveryID)
	if err != nil {
		return AttemptSource{}, err
	}
	if _, err := s.openEventMetadata(ws, &row.EventRow); err != nil {
		return AttemptSource{}, err
	}
	headers := row.Headers
	src := AttemptSource{Credentials: s.dataCredentials.WithHeaderCookies(headers)}
	for key, value := range protectedEventFields(&row.Event, src.Credentials) {
		src.Protected = true
		if key == "" && value == "" {
			src.forwarded = map[api.Header]bool{}
			return src, nil
		}
		src.privateValues = append(src.privateValues, key, value)
	}
	verifyForwarded := src.Protected
	for _, h := range headers {
		if v, ok := src.Credentials.PublicHeader(h.Name, h.Value); !ok || v != h.Value {
			src.Protected = true
			// Original platform cookie values are already bound to the
			// credential filter, including when copied to another field.
			if !strings.EqualFold(h.Name, "Cookie") || !src.Credentials.HasPlatformCookies() {
				verifyForwarded = true
			}
			if h.Value != "" {
				src.privateValues = append(src.privateValues, h.Value)
			}
		}
	}
	if src.Protected && (verifyForwarded || len(row.SetHeaders) > 0) {
		derived := make(map[string]bool, len(row.SetHeaders))
		for _, name := range row.SetHeaders {
			derived[http.CanonicalHeaderKey(name)] = true
		}
		src.forwarded = make(map[api.Header]bool)
		for _, h := range src.Credentials.PublicHeaders(headers) {
			h.Name = http.CanonicalHeaderKey(h.Name)
			if !derived[h.Name] {
				src.forwarded[h] = true
			}
		}
	}
	return src, nil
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
	if e.SealedDetails, err = seal("details", eventDetails{Exchange: e.Exchange, Headers: e.Headers, Verification: e.Verification, SchemaErrors: e.SchemaErrors}); err != nil {
		return err
	}
	if e.Body, err = b.Seal(e.Body, eventPart(e.WorkspaceID, e.ID, "body")); err != nil {
		return err
	}
	e.Headers = []api.Header{}
	e.Query, e.ContentType, e.Host, e.UserAgent, e.RemoteAddr, e.RequestID = "", "", "", "", "", ""
	e.Verification = nil
	e.SchemaErrors = nil
	e.Exchange = nil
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

const protectedPath = "[protected]"

var ErrProtectedCapture = errors.New("the capture contains a protected request target")

// A legacy public event may contain platform fields in either storage format.
func (s *Store) openEvent(e *EventRow) error {
	if err := s.decryptEvent(e); err != nil {
		return err
	}
	if e.Origin != "ingest" {
		return nil
	}
	credentials := s.dataCredentials.WithHeaderCookies(e.Headers)
	if filterPublicSummary(&e.Event, credentials) {
		return ErrProtectedCapture
	}
	e.Headers = credentials.PublicHeaders(e.Headers)
	return nil
}

// filterPublicSummary reports whether using the original target must be denied.
func filterPublicSummary(e *api.Event, credentials config.DataCredentials) bool {
	if e.Origin != "ingest" {
		return false
	}
	// Old request IDs could be supplied verbatim by a browser, including
	// opaque cookie values. Only expose IDs in the server-generated format.
	_, safeID := credentials.PublicHeader("Id", e.RequestID)
	if !safeID || len(e.RequestID) != 20 || !strings.HasPrefix(e.RequestID, "req_") ||
		strings.Trim(e.RequestID[4:], "abcdefghijklmnopqrstuvwxyz234567") != "" {
		e.RequestID = "req_" + e.ID
	}
	e.UserAgent, _ = credentials.PublicHeader("User-Agent", e.UserAgent)
	e.ContentType, _ = credentials.PublicHeader("Content-Type", e.ContentType)
	for range protectedEventFields(e, credentials) {
		e.Path, e.Query = protectedPath, ""
		return true
	}
	return false
}

func protectedEventFields(e *api.Event, credentials config.DataCredentials) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		if e.Origin != "ingest" {
			return
		}
		path, err := url.PathUnescape(e.Path)
		if err != nil {
			yield("", "")
			return
		}
		credentials.ProtectedTargetFields(&url.URL{Path: path, RawQuery: e.Query})(yield)
	}
}

// Open the authenticated source metadata without reading or opening the body.
func (s *Store) openEventMetadata(ws string, e *EventRow) (*secrets.Box, error) {
	if e.SealedMeta == nil {
		return nil, nil
	}
	b, err := s.Box.EventWorkspace(ws)
	if err != nil {
		return nil, err
	}
	if err = openEventMeta(b, ws, &e.Event, e.SealedMeta); err != nil {
		return nil, err
	}
	data, err := openEventDetails(b, ws, e.ID, e.SealedDetails)
	if err != nil {
		return nil, err
	}
	e.Headers, e.Verification, e.SchemaErrors, e.Exchange = data.Headers, data.Verification, data.SchemaErrors, data.Exchange
	return b, nil
}

func (s *Store) decryptEvent(e *EventRow) error {
	b, err := s.openEventMetadata(e.WorkspaceID, e)
	if err != nil || b == nil {
		return err
	}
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
		if r.ProtectVerdict {
			result[i].SchemaStatus = "skipped"
		}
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
		if r.Origin == "ingest" {
			fields, err := s.originalHeaders(ws, r.ID, r.Cookies, r.SealedDetails)
			if err != nil {
				return nil, err
			}
			filterPublicSummary(&result[i], s.dataCredentials.WithHeaderCookies(fields))
		}
	}
	return result, nil
}
func (s *Store) readFullEvents(ctx context.Context, query string, args ...any) ([]EventRow, error) {
	rows, err := queryAll[EventRow](ctx, s.DB(ctx), query, args...)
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
