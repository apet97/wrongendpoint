package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

type executionApprovalKey struct{}

var ErrExecutionApproval = errors.New("the dispatch approval expired, was revoked, or has no remaining allowance")

func (s *Store) RecordExecutionApproval(ctx context.Context, ws, id, approver string, revision int64, until time.Time, budget int) error {
	return affected(s.DB(ctx).Exec(ctx, `INSERT INTO execution_approvals(workspace_id,id,approver_id,revision,expires_at,remaining)
		VALUES($1,$2,$3,$4,$5,$6)`, ws, id, approver, revision, until, budget))
}

func WithExecutionApproval(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, executionApprovalKey{}, id)
}

func executionApproval(ctx context.Context) *string {
	id, _ := ctx.Value(executionApprovalKey{}).(string)
	return nullable(id)
}

func chargeExecutionApproval(ctx context.Context, tx pgx.Tx, c *ClaimedDelivery, approval *string) error {
	if approval == nil {
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE execution_approvals a SET remaining=a.remaining-1
		WHERE a.workspace_id=$1 AND a.id=$2 AND a.remaining>0 AND a.expires_at>clock_timestamp()
		AND EXISTS(SELECT FROM workspaces w JOIN memberships m ON m.workspace_id=w.id JOIN users u ON u.id=m.user_id
		  WHERE w.id=a.workspace_id AND w.approval_revision=a.revision AND u.id=a.approver_id
		  AND u.disabled_at IS NULL AND m.role IN ('owner','admin') FOR SHARE OF w,m,u)`, c.WorkspaceID, *approval)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrExecutionApproval
	}
	return err
}
