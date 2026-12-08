package store

import "context"

type PortableReview struct {
	Kind, ResourceID, ParentID, Fingerprint string
}

func (s *Store) ListPortableReviews(ctx context.Context, ws string) ([]PortableReview, error) {
	return queryAll[PortableReview](ctx, s.DB(ctx), `SELECT kind,resource_id,coalesce(parent_id::text,'') AS parent_id,fingerprint
		FROM portable_reviews WHERE workspace_id=$1 ORDER BY kind,resource_id`, ws)
}

func (s *Store) RecordPortableReview(ctx context.Context, ws string, r PortableReview) error {
	_, err := s.DB(ctx).Exec(ctx, `INSERT INTO portable_reviews(workspace_id,kind,resource_id,parent_id,fingerprint)
		VALUES($1,$2,$3,$4,$5) ON CONFLICT (workspace_id,kind,resource_id) DO UPDATE SET parent_id=EXCLUDED.parent_id,fingerprint=EXCLUDED.fingerprint`,
		ws, r.Kind, r.ResourceID, nullable(r.ParentID), r.Fingerprint)
	return err
}

func (s *Store) RevokePortableReview(ctx context.Context, ws, kind, id string) error {
	return affected(s.DB(ctx).Exec(ctx, `DELETE FROM portable_reviews WHERE workspace_id=$1 AND kind=$2 AND resource_id=$3`, ws, kind, id))
}
