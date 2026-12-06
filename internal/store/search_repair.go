package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/redact"
)

// This installation-owned idempotent operation stores only its next exclusive
// UUID cursor and initial rebuild status. HTTP actors cannot address the system namespace.
// The completion record lives with the workspace across restarts and retention.
const searchRepairActor = "system:search-repair"
const searchRepairKey = "public-projection-v1"
const searchRepairBatch = 32

type searchRepairStep int

const (
	startRebuild searchRepairStep = iota
	continueRebuild
	checkLateWrites
)

// The initial upgrade drains unfinished work. Previously completed workspaces
// are cheap to reopen, including when the events table is busy.
func (s *Store) RebuildPublicSearch(ctx context.Context) error {
	var ws string
	for {
		var err error
		ws, err = s.nextRepairWorkspace(ctx, ws)
		if err == pgx.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		for step := startRebuild; ; step = continueRebuild {
			done, err := s.repairSearchBatch(ctx, ws, step, 0)
			if err != nil {
				return err
			}
			if done {
				break
			}
		}
	}
}

func (s *Store) nextRepairWorkspace(ctx context.Context, after string) (string, error) {
	var ws string
	err := s.Pool.QueryRow(ctx, `SELECT id FROM workspaces WHERE id > coalesce($1::uuid,'00000000-0000-0000-0000-000000000000') ORDER BY id LIMIT 1`, nullable(after)).Scan(&ws)
	return ws, err
}

// Older writers need not publish a notification or know the active policy.
// Revisit one bounded page at a time even after the initial rebuild. The
// exclusive cursor commits with the updates and wraps at the end, so a late
// commit on either side of it is eventually seen. A completed page renews
// the workspace owner's lease, including when no rows need to change.
func (s *Store) MonitorPublicSearch(ctx context.Context) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var previous string
	var reclaimAfter time.Duration
	sweepStart := time.Now()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		ws, err := s.nextRepairWorkspace(ctx, previous)
		if err == pgx.ErrNoRows {
			// Measure a whole pass before reclaiming. On installations with
			// many workspaces, a healthy owner visits each less frequently.
			reclaimAfter = max(10*time.Second, 3*time.Since(sweepStart))
			sweepStart = time.Now()
			previous = ""
			continue
		}
		if err != nil {
			return err
		}
		if _, err := s.repairSearchBatch(ctx, ws, checkLateWrites, reclaimAfter); err != nil {
			return err
		}
		previous = ws
	}
}

func (s *Store) repairSearchBatch(ctx context.Context, ws string, step searchRepairStep, reclaimAfter time.Duration) (done bool, err error) {
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		// Startup may supersede the previous credential policy. A monitor
		// may reclaim a foreign cursor only after its progress lease expires.
		// The row lock fences every page and its checkpoint in this transaction.
		if step != continueRebuild {
			if _, err := tx.Exec(ctx, `INSERT INTO idempotency_keys (workspace_id, actor, key, request_hash)
			SELECT id,$2,$3,$4 FROM workspaces WHERE id=$1 ON CONFLICT (workspace_id, actor, key) DO UPDATE
			SET request_hash=excluded.request_hash,status=NULL,response=NULL
			WHERE idempotency_keys.request_hash<>excluded.request_hash AND
				($5 OR ($6::float8 > 0 AND idempotency_keys.created_at < clock_timestamp() - make_interval(secs => $6)))`,
				ws, searchRepairActor, searchRepairKey, ids.Hash(s.searchVersion), step == startRebuild, reclaimAfter.Seconds()); err != nil {
				return err
			}
		}
		var status *int
		var cursor []byte
		var recentlyChecked bool
		err := tx.QueryRow(ctx, `SELECT status,response,created_at > clock_timestamp() - interval '1 second' FROM idempotency_keys
			WHERE workspace_id=$1 AND actor=$2 AND key=$3 AND request_hash=$4 FOR UPDATE`, ws, searchRepairActor, searchRepairKey, ids.Hash(s.searchVersion)).Scan(&status, &cursor, &recentlyChecked)
		if err == pgx.ErrNoRows || (err == nil && status != nil && (step != checkLateWrites || recentlyChecked)) {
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
			box, err := s.openEventMetadata(ws, row)
			if err != nil {
				return err
			}
			b.Queue("UPDATE events SET search_text=$3 WHERE workspace_id=$1 AND id=$2", ws, row.ID, s.eventSearchText(row, box != nil))
		}
		done = len(page) < searchRepairBatch
		var next []byte
		if !done {
			next = []byte(page[len(page)-1])
		}
		b.Queue(`UPDATE idempotency_keys SET status=CASE WHEN $4 THEN 200 ELSE status END,response=$5,created_at=clock_timestamp()
			WHERE workspace_id=$1 AND actor=$2 AND key=$3`, ws, searchRepairActor, searchRepairKey, done, next)
		return tx.SendBatch(ctx, b).Close()
	})
	return done, err
}
