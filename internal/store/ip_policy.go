package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/pkg/api"
)

var (
	ErrEndpointExpired  = errors.New("capture endpoint expired")
	ErrEndpointPaused   = errors.New("capture endpoint paused")
	ErrEndpointArchived = errors.New("capture endpoint archived")
	ErrWorkspaceExpired = errors.New("capture workspace expired")
)

var ErrIPDenied = errors.New("client address is outside the endpoint allowlist")

func (s *Store) CheckEndpointIP(ctx context.Context, ws, id, token, ip string) error {
	var list []string
	err := s.DB(ctx).QueryRow(ctx, `select ip_allowlist from endpoints where workspace_id=$1 and id=$2 and token=$3`, ws, id, token).Scan(&list)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if !netutil.IPAllowed(list, ip) {
		return ErrIPDenied
	}
	return nil
}

type CaptureVerification struct {
	Redaction      api.Redaction
	At             time.Time
	Revision       int64
	Policy         signature.Policy
	Keys           []signature.Secret
	RejectInvalid  bool
	DiagnosticOnly bool
}

type eventPolicy struct {
	verification                    CaptureVerification
	seal                            bool
	approvalRevision                int64
	endpointExpiry, workspaceExpiry *time.Time
}

func eventWritePolicy(ctx context.Context, tx pgx.Tx, e *EventRow) (eventPolicy, error) {
	var p eventPolicy
	if e.EndpointID == nil {
		err := tx.QueryRow(ctx, `select encrypt_events from workspaces where id=$1 for share`, e.WorkspaceID).Scan(&p.seal)
		return p, err
	}
	var list []string
	var token string
	var archivedAt *time.Time
	var paused bool
	err := tx.QueryRow(ctx, `WITH policy AS MATERIALIZED (
		SELECT w.encrypt_events,w.approval_revision,ep.ip_allowlist,ep.redaction,ep.verification,ep.reject_invalid,ep.token,ep.expires_at,w.expires_at AS workspace_expires_at,ep.archived_at,ep.paused
		FROM workspaces w JOIN endpoints ep ON ep.workspace_id=w.id
		WHERE w.id=$1 AND ep.id=$2 FOR SHARE OF w,ep
	) SELECT policy.*,clock_timestamp() FROM policy`, e.WorkspaceID, *e.EndpointID).
		Scan(&p.seal, &p.approvalRevision, &list, &p.verification.Redaction, &p.verification.Policy, &p.verification.RejectInvalid, &token, &p.endpointExpiry, &p.workspaceExpiry, &archivedAt, &paused, &p.verification.At)
	if err != nil {
		return p, err
	}
	if e.CaptureToken != "" && token != e.CaptureToken {
		return p, ErrNotFound
	}
	p.verification.Revision = p.approvalRevision
	switch {
	case p.workspaceExpiry != nil && !p.workspaceExpiry.After(p.verification.At):
		return p, ErrWorkspaceExpired
	case p.endpointExpiry != nil && !p.endpointExpiry.After(p.verification.At):
		return p, ErrEndpointExpired
	case archivedAt != nil:
		return p, ErrEndpointArchived
	case paused:
		return p, ErrEndpointPaused
	}
	if err == nil && !netutil.IPAllowed(list, e.RemoteAddr) {
		err = ErrIPDenied
	}
	return p, err
}
