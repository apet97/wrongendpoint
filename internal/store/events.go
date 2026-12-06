package store

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const eventCols = `ev.id, ev.source, ev.endpoint_id, ev.mock_id, ev.mock_rule_id, ev.origin, ev.received_at, ev.method, ev.path, ev.query,
	ev.content_type, ev.body_size, ev.remote_addr, ev.host, ev.proto, ev.tls, ev.user_agent, ev.request_id, ev.verification_status,
	ev.schema_status, ev.accepted, ev.response_status, ev.response_delay_ms, ev.route_count,ev.sealed_meta, (ev.sealed_meta IS NOT NULL) AS payload_sealed`

type EventRow struct {
	api.Event
	WorkspaceID   string
	Headers       []api.Header
	Body          []byte
	Verification  *signature.Outcome
	SchemaErrors  []string
	SealedMeta    []byte
	SealedDetails []byte
}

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

type RequestOverride struct {
	Method        string       `json:"method,omitempty"`
	SetHeaders    []api.Header `json:"set_headers,omitempty"`
	RemoveHeaders []string     `json:"remove_headers,omitempty"`
	HasBody       bool         `json:"has_body,omitempty"`
}

func queueEvent(b *pgx.Batch, e *EventRow, searchText string) {
	if e.Headers == nil {
		e.Headers = []api.Header{}
	}
	if e.Body == nil {
		e.Body = []byte{}
	}
	b.Queue(`INSERT INTO events (id, workspace_id, source, endpoint_id, mock_id, mock_rule_id, origin, received_at, method, path, query,
		headers, body, body_size, search_text, content_type, remote_addr, host, proto, tls, user_agent, request_id, verification_status,
		verification, schema_status, schema_errors, accepted, response_status, response_delay_ms, route_count,sealed_meta,sealed_details)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30,$31,$32)`,
		e.ID, e.WorkspaceID, e.Source, e.EndpointID, e.MockID, e.MockRuleID, e.Origin, e.ReceivedAt, e.Method, e.Path, e.Query,
		e.Headers, e.Body, e.BodySize, searchText, e.ContentType, e.RemoteAddr, e.Host, e.Proto, e.TLS, e.UserAgent, e.RequestID,
		e.VerificationStatus, e.Verification, e.SchemaStatus, e.SchemaErrors, e.Accepted, e.ResponseStatus, e.ResponseDelayMs, e.RouteCount, e.SealedMeta, e.SealedDetails)
}

func QueueDelivery(b *pgx.Batch, ws string, d NewDelivery) {
	b.Queue(`INSERT INTO deliveries (id, workspace_id, event_id, destination_id, route_id, replay_id, source_delivery_id, trigger, status,
		max_attempts, next_attempt_at, deadline_at, transform, request_override, body_override)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending', $9, now(), $10, $11, $12, $13)`,
		d.ID, ws, d.EventID, d.DestinationID, d.RouteID, d.ReplayID, d.SourceDeliveryID, d.Trigger, d.MaxAttempts, d.DeadlineAt,
		d.Transform, d.Override, d.BodyOverride)
}

func (s *Store) InsertEventWithDeliveries(ctx context.Context, e *EventRow, deliveries []NewDelivery) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		enabled, err := eventWritePolicy(ctx, tx, e)
		if err != nil {
			return err
		}
		row := *e
		row.BodySize = len(row.Body)
		searchText := s.eventSearchText(&row, enabled)
		if enabled {
			if err := s.sealEvent(&row); err != nil {
				return err
			}
		}
		b := &pgx.Batch{}
		queueEvent(b, &row, searchText)
		for _, d := range deliveries {
			QueueDelivery(b, row.WorkspaceID, d)
		}
		e.PayloadSealed = enabled
		return tx.SendBatch(ctx, b).Close()
	})
}

// Legacy unsealed projections are entirely lowercase. An uppercase version
// prefix therefore cannot be produced by any captured path, header or body.
// Sealed rows retain their existing path-only index.
const searchVersion = "PUBLIC"
const searchableProjection = "(ev.origin <> 'ingest' OR ev.sealed_meta IS NOT NULL OR starts_with(ev.search_text, '" + searchVersion + "'))"

func (s *Store) eventSearchText(row *EventRow, sealed bool) string {
	if row.Origin == "ingest" {
		credentials := s.dataCredentials.WithHeaderCookies(row.Headers)
		summary := row.Event
		if filterPublicSummary(&summary, credentials) {
			if sealed {
				return ""
			}
			return searchVersion
		}
		if !sealed {
			return searchVersion + redact.SearchText(row.Path, row.Query, credentials.PublicHeaders(row.Headers), row.Body)
		}
	}
	if sealed {
		return strings.ToLower(row.Path)
	}
	return redact.SearchText(row.Path, row.Query, row.Headers, row.Body)
}

// RebuildPublicSearch commits a bounded keyset page at a time. The version
// travels with the projection in the same update. Concurrent readers ignore
// unfinished rows, and a restart can skip every committed update.
func (s *Store) RebuildPublicSearch(ctx context.Context) error {
	var cursor string
	for {
		var count int
		err := s.Tx(ctx, func(tx pgx.Tx) error {
			rows, err := queryAll[EventRow](ctx, tx, `SELECT id,path,query,origin,headers,substring(body from 1 for $2) AS body FROM events ev
				WHERE ($1::uuid IS NULL OR ev.id > $1) AND ev.origin='ingest' AND ev.sealed_meta IS NULL
				AND NOT coalesce(starts_with(ev.search_text,'`+searchVersion+`'),false)
				ORDER BY ev.id LIMIT 32 FOR UPDATE`, nullable(cursor), redact.SearchBodyLimit+1)
			if err != nil || len(rows) == 0 {
				return err
			}
			b := &pgx.Batch{}
			for i := range rows {
				row := &rows[i]
				b.Queue("UPDATE events SET search_text=$2 WHERE id=$1", row.ID, s.eventSearchText(row, false))
			}
			count = len(rows)
			cursor = rows[count-1].ID
			return tx.SendBatch(ctx, b).Close()
		})
		if err != nil || count == 0 {
			return err
		}
	}
}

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
	After        string
}

func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(q) + "%"
}

// Older sealed projections contain the path alone. A protected path must
// not contribute a hit, page boundary or has_more bit to a search result.
func (s *Store) ListEvents(ctx context.Context, ws string, f EventFilter, p PageParams) (api.Page[api.Event], error) {
	limit := p.limit()
	var visible []api.Event
	for {
		rows, err := s.listEventRows(ctx, ws, f, p)
		if err != nil {
			return api.Page[api.Event]{}, err
		}
		full := len(rows) > limit
		if full {
			last := rows[len(rows)-1].ID
			if f.After != "" {
				f.After = last
			} else {
				p.Cursor = last
			}
		}
		if strings.TrimSpace(f.Search) != "" {
			rows = slices.DeleteFunc(rows, func(e api.Event) bool { return e.Origin == "ingest" && e.Path == protectedPath })
		}
		visible = append(visible, rows...)
		if !full || len(visible) > limit {
			return page(visible, limit, func(e api.Event) string { return e.ID }), nil
		}
	}
}

func (s *Store) listEventRows(ctx context.Context, ws string, f EventFilter, p PageParams) ([]api.Event, error) {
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
	filters := `ev.workspace_id = $1`
	args := []any{ws, limit + 1}
	if search != nil {
		filters += " AND " + searchableProjection
		args = append(args, *search, 2*(limit+1))
	}
	add := func(condition string, value any) {
		args = append(args, value)
		filters += " AND ev." + condition + " $" + strconv.Itoa(len(args))
	}
	if p.Cursor != "" {
		add("id <", p.Cursor)
	}
	if f.After != "" {
		add("id >", f.After)
	}
	if f.EndpointID != "" {
		add("endpoint_id =", f.EndpointID)
	}
	if f.MockID != "" {
		add("mock_id =", f.MockID)
	}
	if f.Source != "" {
		add("source =", f.Source)
	}
	if f.Method != "" {
		add("method =", strings.ToUpper(f.Method))
	}
	if f.Verification != "" {
		add("verification_status =", f.Verification)
	}
	if f.Since != nil {
		add("received_at >=", f.Since)
	}
	if f.Until != nil {
		add("received_at <", f.Until)
	}
	if f.Accepted != nil {
		add("accepted =", f.Accepted)
	}
	if search == nil {
		return s.readSummaries(ctx, ws, `SELECT `+summaryCols+` FROM events ev WHERE `+filters+`
			ORDER BY ev.id `+order+` LIMIT $2`, args...)
	}

	unfiltered := f == (EventFilter{Search: f.Search}) && p.Cursor == ""
	key := shortPageKey(ws, *search)
	if unfiltered && s.shortSearch.recent(key, time.Now()) {
		return s.readSummaries(ctx, ws, `SELECT `+summaryCols+` FROM events ev WHERE ev.workspace_id=$1 AND `+searchableProjection+` AND ev.search_text LIKE $2 ORDER BY ev.id DESC LIMIT $3`, ws, *search, limit+1)
	}
	rows, err := s.readSummaries(ctx, ws, `WITH hits AS MATERIALIZED (
		SELECT `+summaryCols+` FROM (SELECT ev.* FROM events ev WHERE `+filters+` ORDER BY ev.id `+order+` LIMIT $4) ev
		WHERE ev.search_text LIKE $3 ORDER BY ev.id `+order+` LIMIT $2
	), choice AS (SELECT count(*) = $2 AS ready FROM hits)
	SELECT * FROM hits WHERE (SELECT ready FROM choice)
	UNION ALL (SELECT `+summaryCols+` FROM events ev WHERE NOT (SELECT ready FROM choice) AND `+filters+`
		AND ev.search_text LIKE $3 ORDER BY ev.id `+order+` LIMIT $2) ORDER BY id `+order, args...)
	if err != nil {
		return nil, err
	}
	if unfiltered && len(rows) <= limit {
		s.shortSearch.record(key, time.Now())
	}
	return rows, nil
}

func (s *Store) EventSummaries(ctx context.Context, ws string, eventIDs []string) ([]api.Event, error) {
	return s.readSummaries(ctx, ws, `SELECT `+summaryCols+` FROM events ev WHERE ev.workspace_id = $1 AND ev.id = ANY($2::uuid[]) ORDER BY ev.id`, ws, eventIDs)
}

func (s *Store) GetEvent(ctx context.Context, ws, id string) (*EventRow, error) {
	v, err := queryOne[EventRow](ctx, s.Pool, `SELECT `+eventCols+`, ev.workspace_id, ev.headers, ev.body, ev.verification, ev.schema_errors,ev.sealed_details
		FROM events ev WHERE ev.workspace_id = $1 AND ev.id = $2`, ws, id)
	if err != nil {
		return nil, err
	}
	if err = s.openEvent(v); err != nil {
		return nil, err
	}
	return v, nil
}

func (s *Store) GetEvents(ctx context.Context, ws string, eventIDs []string) ([]EventRow, error) {
	return s.readFullEvents(ctx, `SELECT `+eventCols+`, ev.workspace_id, ev.headers, ev.body, ev.verification, ev.schema_errors,ev.sealed_details
		FROM events ev WHERE ev.workspace_id = $1 AND ev.id = ANY($2::uuid[]) ORDER BY ev.id`, ws, eventIDs)
}

func (s *Store) DeleteEvents(ctx context.Context, ws string, eventIDs []string) (deleted int, bytes int64, kept int, err error) {
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text FROM events WHERE workspace_id = $1 AND id = ANY($2::uuid[]) ORDER BY id FOR UPDATE`, ws, eventIDs)
		if err != nil {
			return err
		}
		locked, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(locked) == 0 {
			return err
		}
		deleted, bytes, err = deleteEventsWithoutOpenDeliveries(ctx, tx, ws, locked)
		kept = len(locked) - deleted
		return err
	})
	return deleted, bytes, kept, err
}

func (s *Store) ReadUsage(ctx context.Context, ws string) (count, bytes int64, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT event_count, storage_bytes FROM workspace_usage WHERE workspace_id = $1`, ws).Scan(&count, &bytes)
	if err == pgx.ErrNoRows {
		return 0, 0, nil
	}
	return count, bytes, err
}

func (s *Store) AddUsage(ctx context.Context, ws string, count, bytes int64) error {
	_, err := s.Pool.Exec(ctx, `UPDATE workspace_usage SET event_count = greatest(0, event_count + $2),
		storage_bytes = greatest(0, storage_bytes + $3) WHERE workspace_id = $1`, ws, count, bytes)
	return err
}

func (s *Store) ReconcileUsage(ctx context.Context, ws string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE workspace_usage u SET event_count = t.n, storage_bytes = t.b, reconciled_at = now()
		FROM (SELECT count(*) AS n, coalesce(sum(body_size), 0) AS b FROM events WHERE workspace_id = $1) t
		WHERE u.workspace_id = $1`, ws)
	return err
}
