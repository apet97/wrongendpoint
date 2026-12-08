package store

import (
	"context"
	"time"
)

type DestinationAttestation struct {
	WorkspaceID string    `json:"workspace_id"`
	ID          string    `json:"destination_id"`
	Revision    int64     `json:"destination_revision"`
	Generation  string    `json:"generation"`
	URL         string    `json:"url"`
	Protocol    string    `json:"protocol"`
	Action      string    `json:"action"`
	ExpiresAt   time.Time `json:"expires_at"`
}

func (s *Store) AttestDestination(ctx context.Context, a DestinationAttestation) error {
	if err := s.checkExecution(ctx, s.DB(ctx)); err != nil {
		return err
	}
	return affected(s.DB(ctx).Exec(ctx, `UPDATE destinations d SET verified_at=clock_timestamp(),verification_method='operator_test',
		proof_revision=dispatch_version+1,operator_proof_expires_at=$6,operator_proof_issuer=$7,updated_at=clock_timestamp()
		WHERE d.workspace_id=$1 AND d.id=$2 AND d.dispatch_version=$3 AND d.url=$4 AND d.archived_at IS NULL
		AND EXISTS(SELECT FROM execution_cutover c WHERE $5=CASE c.phase WHEN 'legacy' THEN c.bootstrap_generation WHEN 'active' THEN c.generation END)
		AND clock_timestamp()<$6 AND $6<=clock_timestamp()+interval '720 hours'`, a.WorkspaceID, a.ID, a.Revision, a.URL,
		a.Generation, a.ExpiresAt, s.attestationIssuer))
}

func (s *Store) RevokeDestinationAttestation(ctx context.Context, ws, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `UPDATE destinations SET verified_at=NULL,proof_revision=NULL,operator_proof_expires_at=clock_timestamp(),
		updated_at=clock_timestamp() WHERE workspace_id=$1 AND id=$2 AND verification_method='operator_test' AND verified_at IS NOT NULL`, ws, id))
}
