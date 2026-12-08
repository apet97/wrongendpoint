package store

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

func renderedTransformContext(ws, id string) string {
	return "rendered_transform:" + ws + ":" + id
}

// Pin the rendered mapping before any upgraded attempt can send it. The
// source's current redaction and receiver version must still match on retry.
func (s *Store) PinRenderedTransform(ctx context.Context, c *ClaimedDelivery, worker string,
	policy api.Redaction, render func() (*rules.OutRequest, error)) (*rules.OutRequest, error) {
	var result *rules.OutRequest
	var held bool
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var cipher []byte
		var compatible bool
		var observedPriorBytes bool
		if err := tx.QueryRow(ctx, `SELECT rendered_transform,
			coalesce(rendered_destination_version=$5 AND rendered_redaction=$6::jsonb,false),
			EXISTS(SELECT FROM delivery_attempts a WHERE a.delivery_id=d.id AND a.attempt<d.attempt_count
				AND (a.transmission_reserved_at IS NOT NULL OR a.request_method<>'' OR a.error_kind='lost'))
			FROM deliveries d WHERE workspace_id=$1 AND id=$2 AND attempt_count=$3
			AND lease_owner=$4 AND status='running' AND lease_expires_at>clock_timestamp()
			FOR NO KEY UPDATE`, c.WorkspaceID, c.ID, c.Attempt, worker, c.Dest.DispatchVersion, policy).
			Scan(&cipher, &compatible, &observedPriorBytes); err != nil {
			return mapErr(err)
		}
		if cipher != nil && !compatible || cipher == nil && observedPriorBytes {
			tag, err := tx.Exec(ctx, `INSERT INTO delivery_upgrade_holds(workspace_id,delivery_id,generation)
				SELECT $1,$2,coalesce(generation,bootstrap_generation) FROM execution_cutover
				WHERE coalesce(generation,bootstrap_generation) IS NOT NULL ON CONFLICT DO NOTHING`, c.WorkspaceID, c.ID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrUpgradeDeliveryHeld
			}
			held = true
			return nil
		}
		if cipher != nil {
			raw, err := s.Box.Open(cipher, renderedTransformContext(c.WorkspaceID, c.ID))
			if err != nil {
				return err
			}
			defer clear(raw)
			return json.Unmarshal(raw, &result)
		}
		var err error
		result, err = render()
		if err != nil {
			return err
		}
		if result == nil {
			return errors.New("the transform returned no request")
		}
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		defer clear(raw)
		cipher, err = s.Box.Seal(raw, renderedTransformContext(c.WorkspaceID, c.ID))
		if err != nil {
			return err
		}
		return affected(tx.Exec(ctx, `UPDATE deliveries SET rendered_transform=$3,rendered_destination_version=$4,rendered_redaction=$5
			WHERE workspace_id=$1 AND id=$2`, c.WorkspaceID, c.ID, cipher, c.Dest.DispatchVersion, policy))
	})
	if held {
		return nil, ErrUpgradeDeliveryHeld
	}
	return result, err
}
