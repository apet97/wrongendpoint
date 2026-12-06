package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/redact"
)

// This installation-owned idempotent operation stores only its next exclusive
// UUID cursor and final status. HTTP actors cannot address the system namespace.
// The completion record lives with the workspace across restarts and retention.
const searchRepairActor = "system:search-repair"
const searchRepairKey = "public-projection-v1"
const searchRepairBatch = 32

func (s *Store) RebuildPublicSearch(ctx context.Context) error {
	var previous string
	for {
		var ws string
		err := s.Pool.QueryRow(ctx, `SELECT id FROM workspaces WHERE id > coalesce($1::uuid,'00000000-0000-0000-0000-000000000000') ORDER BY id LIMIT 1`, nullable(previous)).Scan(&ws)
		if err == pgx.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		for first := true; ; first = false {
			done, err := s.repairSearchBatch(ctx, ws, first)
			if err != nil {
				return err
			}
			if done {
				break
			}
		}
		previous = ws
	}
}

func (s *Store) repairSearchBatch(ctx context.Context, ws string, first bool) (done bool, err error) {
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		// A different credential generation may supersede this job. Only
		// start it once, so concurrent upgrades cannot reset each other's cursors.
		if first {
			if _, err := tx.Exec(ctx, `INSERT INTO idempotency_keys (workspace_id, actor, key, request_hash)
			SELECT id,$2,$3,$4 FROM workspaces WHERE id=$1 ON CONFLICT (workspace_id, actor, key) DO UPDATE
			SET request_hash=excluded.request_hash,status=NULL,response=NULL
			WHERE idempotency_keys.request_hash<>excluded.request_hash`, ws, searchRepairActor, searchRepairKey, ids.Hash(s.searchVersion)); err != nil {
				return err
			}
		}
		var status *int
		var cursor []byte
		err := tx.QueryRow(ctx, `SELECT status,response FROM idempotency_keys
			WHERE workspace_id=$1 AND actor=$2 AND key=$3 AND request_hash=$4 FOR UPDATE`, ws, searchRepairActor, searchRepairKey, ids.Hash(s.searchVersion)).Scan(&status, &cursor)
		if err == pgx.ErrNoRows || (err == nil && status != nil) {
			done = true
			return nil
		}
		if err != nil {
			return err
		}
		// Bound examined rows as well as writes. Walk backwards so fresh
		// captures cannot keep an upgrade running indefinitely.
		rows, err := tx.Query(ctx, `SELECT id FROM events WHERE workspace_id=$1
			AND id < coalesce($2::uuid,'ffffffff-ffff-ffff-ffff-ffffffffffff') ORDER BY id DESC LIMIT $3`, ws, nullable(string(cursor)), searchRepairBatch)
		if err != nil {
			return err
		}
		page, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		// An empty workspace has no retained history or progress to remember.
		if len(page) == 0 && len(cursor) == 0 {
			done = true
			_, err := tx.Exec(ctx, `DELETE FROM idempotency_keys WHERE workspace_id=$1 AND actor=$2 AND key=$3`, ws, searchRepairActor, searchRepairKey)
			return err
		}
		pending, err := queryAll[EventRow](ctx, tx, `SELECT id,origin,path,query,headers,sealed_meta,sealed_details,
			CASE WHEN sealed_meta IS NULL THEN substring(body from 1 for $3) END AS body FROM events ev
			WHERE workspace_id=$1 AND id=ANY($2::uuid[]) AND NOT coalesce(`+searchableProjection("$4")+`,false) ORDER BY id FOR UPDATE`, ws, page, redact.SearchBodyLimit+1, s.searchVersion)
		if err != nil {
			return err
		}
		b := &pgx.Batch{}
		for i := range pending {
			row := &pending[i]
			sealed := row.SealedMeta != nil
			if sealed {
				box, err := s.Box.EventWorkspace(ws)
				if err != nil {
					return err
				}
				if err := openEventMeta(box, ws, &row.Event, row.SealedMeta); err != nil {
					return err
				}
				details, err := openEventDetails(box, ws, row.ID, row.SealedDetails)
				if err != nil {
					return err
				}
				row.Headers = details.Headers
			}
			b.Queue("UPDATE events SET search_text=$3 WHERE workspace_id=$1 AND id=$2", ws, row.ID, s.eventSearchText(row, sealed))
		}
		done = len(page) < searchRepairBatch
		var next []byte
		if !done {
			next = []byte(page[len(page)-1])
		}
		b.Queue(`UPDATE idempotency_keys SET status=CASE WHEN $4 THEN 200 END,response=$5
			WHERE workspace_id=$1 AND actor=$2 AND key=$3`, ws, searchRepairActor, searchRepairKey, done, next)
		return tx.SendBatch(ctx, b).Close()
	})
	return done, err
}
