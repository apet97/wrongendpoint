package store

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/wrongendpoint/wrongendpoint/internal/rules"
	"github.com/wrongendpoint/wrongendpoint/internal/signature"
	"github.com/wrongendpoint/wrongendpoint/pkg/api"
)

const eventCols = `ev.id, ev.source, ev.endpoint_id, ev.mock_id, ev.mock_rule_id, ev.origin, ev.received_at, ev.method, ev.path, ev.query,
	ev.content_type, ev.body_size, ev.remote_addr, ev.host, ev.proto, ev.tls, ev.user_agent, ev.request_id, ev.verification_status,
	ev.schema_status, ev.accepted, ev.response_status, ev.response_delay_ms, ev.route_count`

// EventRow is a complete stored event including the original bytes.
type EventRow struct {
	api.Event
	WorkspaceID  string
	Headers      []api.Header
	Body         []byte
	Verification *signature.Outcome
	SchemaErrors []string
}

// Input converts the event to rule-evaluation input.
func (e *EventRow) Input() *rules.Input {
	h := make([][2]string, len(e.Headers))
	for i, x := range e.Headers {
		h[i] = [2]string{x.Name, x.Value}
	}
	endpointID := ""
	if e.EndpointID != nil {
		endpointID = *e.EndpointID
	}
	return &rules.Input{
		Method: e.Method, Path: e.Path, RawQuery: e.Query, ContentType: e.ContentType, Headers: h, Body: e.Body,
		EventID: e.ID, EndpointID: endpointID, ReceivedAt: e.ReceivedAt, Verification: e.VerificationStatus,
	}
}

// NewDelivery describes a delivery to schedule.
type NewDelivery struct {
	ID               string
	EventID          string
	DestinationID    string
	RouteID          *string
	ReplayID         *string
	SourceDeliveryID *string
	Trigger          string
	MaxAttempts      int
	DeadlineAt       time.Time
	Transform        *rules.Transform
	Override         *RequestOverride
	BodyOverride     []byte
}

// RequestOverride holds the explicit edits of a replay. When HasBody is set the delivery
// sends BodyOverride (which may be empty) instead of the event body.
type RequestOverride struct {
	Method        string       `json:"method,omitempty"`
	SetHeaders    []api.Header `json:"set_headers,omitempty"`
	RemoveHeaders []string     `json:"remove_headers,omitempty"`
	HasBody       bool         `json:"has_body,omitempty"`
}

const searchTextLimit = 64 << 10

// searchText builds the bounded text used for search: path, query string, headers and
// the first part of a text body. Binary bodies contribute nothing.
func searchText(e *EventRow) string {
	var sb strings.Builder
	sb.WriteString(e.Path)
	sb.WriteByte('\n')
	sb.WriteString(e.Query)
	sb.WriteByte('\n')
	for _, h := range e.Headers {
		sb.WriteString(h.Name)
		sb.WriteString(": ")
		sb.WriteString(h.Value)
		sb.WriteByte('\n')
		if sb.Len() > 16<<10 {
			break
		}
	}
	b := e.Body
	if len(b) > searchTextLimit {
		b = b[:searchTextLimit]
		// Do not cut a multi-byte rune in half.
		for i := 0; i < 4 && len(b) > 0 && b[len(b)-1]&0xC0 == 0x80; i++ {
			b = b[:len(b)-1]
		}
		if len(b) > 0 && b[len(b)-1]&0xC0 == 0xC0 {
			b = b[:len(b)-1]
		}
	}
	if body := string(b); strings.IndexByte(body, 0) < 0 && strings.ToValidUTF8(body, "") == body {
		sb.WriteString(body)
	}
	// Metadata was sanitized by the ingest path; guard anyway, PostgreSQL text rejects NUL.
	return strings.ToLower(strings.ToValidUTF8(strings.ReplaceAll(sb.String(), "\x00", ""), ""))
}

// QueueEvent adds the INSERT for an event to a batch.
func QueueEvent(b *pgx.Batch, e *EventRow) {
	if e.Headers == nil {
		e.Headers = []api.Header{}
	}
	if e.Body == nil {
		e.Body = []byte{}
	}
	b.Queue(`INSERT INTO events (id, workspace_id, source, endpoint_id, mock_id, mock_rule_id, origin, received_at, method, path, query,
		headers, body, body_size, search_text, content_type, remote_addr, host, proto, tls, user_agent, request_id, verification_status,
		verification, schema_status, schema_errors, accepted, response_status, response_delay_ms, route_count)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30)`,
		e.ID, e.WorkspaceID, e.Source, e.EndpointID, e.MockID, e.MockRuleID, e.Origin, e.ReceivedAt, e.Method, e.Path, e.Query,
		e.Headers, e.Body, len(e.Body), searchText(e), e.ContentType, e.RemoteAddr, e.Host, e.Proto, e.TLS, e.UserAgent, e.RequestID,
		e.VerificationStatus, e.Verification, e.SchemaStatus, e.SchemaErrors, e.Accepted, e.ResponseStatus, e.ResponseDelayMs, e.RouteCount)
}

// QueueDelivery adds the INSERT for a pending delivery to a batch.
func QueueDelivery(b *pgx.Batch, ws string, d NewDelivery) {
	b.Queue(`INSERT INTO deliveries (id, workspace_id, event_id, destination_id, route_id, replay_id, source_delivery_id, trigger, status,
		max_attempts, next_attempt_at, deadline_at, transform, request_override, body_override)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending', $9, now(), $10, $11, $12, $13)`,
		d.ID, ws, d.EventID, d.DestinationID, d.RouteID, d.ReplayID, d.SourceDeliveryID, d.Trigger, d.MaxAttempts, d.DeadlineAt,
		d.Transform, d.Override, d.BodyOverride)
}

// InsertEventWithDeliveries stores an event and its deliveries atomically in one round
// trip. A pgx batch without explicit transaction control runs as one implicit transaction,
// so either the event and all deliveries are committed or none are.
func (s *Store) InsertEventWithDeliveries(ctx context.Context, e *EventRow, deliveries []NewDelivery) error {
	b := &pgx.Batch{}
	QueueEvent(b, e)
	for _, d := range deliveries {
		QueueDelivery(b, e.WorkspaceID, d)
	}
	return s.Pool.SendBatch(ctx, b).Close()
}

// EventFilter narrows event listings.
type EventFilter struct {
	EndpointID   string
	MockID       string
	Source       string
	Method       string
	Verification string
	Search       string
	Since        *time.Time
	Until        *time.Time
	Accepted     *bool
	After        string // return events with id greater than this (ascending catch-up)
}

func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(q) + "%"
}

func (s *Store) ListEvents(ctx context.Context, ws string, f EventFilter, p PageParams) (api.Page[api.Event], error) {
	limit := p.limit()
	var search *string
	if q := strings.TrimSpace(f.Search); q != "" {
		pat := likePattern(strings.ToLower(q))
		search = &pat
	}
	order := "DESC"
	if f.After != "" {
		order = "ASC"
	}
	// The search predicate is added only when a search is requested, as a single LIKE on
	// the lower-cased, trigram-indexed column, so that the planner can choose the index for rare terms
	// and the time-ordered index for common ones.
	searchClause := ""
	if search != nil {
		searchClause = " AND ev.search_text LIKE $8"
	} else {
		searchClause = " AND $8::text IS NULL"
	}
	args := []any{ws, nullable(p.Cursor), nullable(f.EndpointID), nullable(f.MockID), f.Source, strings.ToUpper(f.Method), f.Verification, search,
		f.Since, f.Until, f.Accepted, nullable(f.After), limit + 1}
	if search != nil {
		// Plan each search with its actual term. A cached generic plan cannot estimate how
		// selective an unknown pattern is and may read every event of the workspace.
		args = append([]any{pgx.QueryExecModeExec}, args...)
	}
	rows, err := queryAll[api.Event](ctx, s.Pool, `SELECT `+eventCols+` FROM events ev
		WHERE ev.workspace_id = $1
		AND ($2::uuid IS NULL OR ev.id < $2)
		AND ($3::uuid IS NULL OR ev.endpoint_id = $3)
		AND ($4::uuid IS NULL OR ev.mock_id = $4)
		AND ($5 = '' OR ev.source = $5)
		AND ($6 = '' OR ev.method = $6)
		AND ($7 = '' OR ev.verification_status = $7)`+searchClause+`
		AND ($9::timestamptz IS NULL OR ev.received_at >= $9)
		AND ($10::timestamptz IS NULL OR ev.received_at < $10)
		AND ($11::boolean IS NULL OR ev.accepted = $11)
		AND ($12::uuid IS NULL OR ev.id > $12)
		ORDER BY ev.id `+order+` LIMIT $13`,
		args...)
	if err != nil {
		return api.Page[api.Event]{}, err
	}
	return page(rows, limit, func(e api.Event) string { return e.ID }), nil
}

// EventSummaries returns summaries for specific events of a workspace (live stream fan-out).
func (s *Store) EventSummaries(ctx context.Context, ws string, eventIDs []string) ([]api.Event, error) {
	return queryAll[api.Event](ctx, s.Pool, `SELECT `+eventCols+` FROM events ev WHERE ev.workspace_id = $1 AND ev.id = ANY($2::uuid[]) ORDER BY ev.id`, ws, eventIDs)
}

func (s *Store) GetEvent(ctx context.Context, ws, id string) (*EventRow, error) {
	return queryOne[EventRow](ctx, s.Pool, `SELECT `+eventCols+`, ev.workspace_id, ev.headers, ev.body, ev.verification, ev.schema_errors
		FROM events ev WHERE ev.workspace_id = $1 AND ev.id = $2`, ws, id)
}

// GetEvents loads complete events for a set of identifiers, restricted to the workspace.
func (s *Store) GetEvents(ctx context.Context, ws string, eventIDs []string) ([]EventRow, error) {
	return queryAll[EventRow](ctx, s.Pool, `SELECT `+eventCols+`, ev.workspace_id, ev.headers, ev.body, ev.verification, ev.schema_errors
		FROM events ev WHERE ev.workspace_id = $1 AND ev.id = ANY($2::uuid[]) ORDER BY ev.id`, ws, eventIDs)
}

// DeleteEvents removes events that have no active delivery. It returns the number of
// deleted events and bytes, and how many were kept because a delivery is still active.
func (s *Store) DeleteEvents(ctx context.Context, ws string, eventIDs []string) (deleted int, bytes int64, kept int, err error) {
	err = s.Pool.QueryRow(ctx, `WITH del AS (
			DELETE FROM events ev WHERE ev.workspace_id = $1 AND ev.id = ANY($2::uuid[])
			AND NOT EXISTS (SELECT 1 FROM deliveries d WHERE d.event_id = ev.id AND d.status IN ('pending', 'running'))
			RETURNING ev.body_size)
		SELECT count(*)::int, coalesce(sum(body_size), 0)::bigint,
			(SELECT count(*) FROM events WHERE workspace_id = $1 AND id = ANY($2::uuid[]))::int FROM del`, ws, eventIDs).Scan(&deleted, &bytes, &kept)
	kept -= deleted
	return deleted, bytes, kept, err
}

// ---- usage counters

// ReadUsage returns the stored usage counters of a workspace.
func (s *Store) ReadUsage(ctx context.Context, ws string) (count, bytes int64, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT event_count, storage_bytes FROM workspace_usage WHERE workspace_id = $1`, ws).Scan(&count, &bytes)
	if err == pgx.ErrNoRows {
		return 0, 0, nil
	}
	return count, bytes, err
}

// AddUsage applies a delta to the usage counters.
func (s *Store) AddUsage(ctx context.Context, ws string, count, bytes int64) error {
	_, err := s.Pool.Exec(ctx, `UPDATE workspace_usage SET event_count = greatest(0, event_count + $2),
		storage_bytes = greatest(0, storage_bytes + $3) WHERE workspace_id = $1`, ws, count, bytes)
	return err
}

// ReconcileUsage recomputes the counters of one workspace from the events table.
func (s *Store) ReconcileUsage(ctx context.Context, ws string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE workspace_usage u SET event_count = t.n, storage_bytes = t.b, reconciled_at = now()
		FROM (SELECT count(*) AS n, coalesce(sum(body_size), 0) AS b FROM events WHERE workspace_id = $1) t
		WHERE u.workspace_id = $1`, ws)
	return err
}
