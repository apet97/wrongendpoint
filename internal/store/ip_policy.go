package store

import (
	"context"
	"errors"
	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/jackc/pgx/v5"
)

var ErrIPDenied = errors.New("client address is outside the endpoint allowlist")

func (s *Store) CheckEndpointIP(ctx context.Context, ws, id, token, ip string) error {
	var list []string
	err := s.Pool.QueryRow(ctx, `select ip_allowlist from endpoints where workspace_id=$1 and id=$2 and token=$3`, ws, id, token).Scan(&list)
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
func eventWritePolicy(ctx context.Context, tx pgx.Tx, e *EventRow) (bool, error) {
	var seal bool
	if e.EndpointID == nil {
		err := tx.QueryRow(ctx, `select encrypt_events from workspaces where id=$1 for share`, e.WorkspaceID).Scan(&seal)
		return seal, err
	}
	var list []string
	err := tx.QueryRow(ctx, `select w.encrypt_events,p.ip_allowlist from workspaces w join endpoints p on p.workspace_id=w.id where w.id=$1 and p.id=$2 for share of w,p`, e.WorkspaceID, *e.EndpointID).Scan(&seal, &list)
	if err == nil && !netutil.IPAllowed(list, e.RemoteAddr) {
		err = ErrIPDenied
	}
	return seal, err
}
