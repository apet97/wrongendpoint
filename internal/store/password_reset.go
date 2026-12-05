package store

import (
	"context"
	"errors"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
)

var ErrInstanceAdmin = errors.New("only the instance administrator can manage password reset links")

func (s *Store) checkInstanceAdmin(ctx context.Context, db DBTX, actor, session string, recent bool) error {
	var admin, fresh bool
	e := db.QueryRow(ctx, `select u.is_instance_admin,s.created_at>now()-interval '10 minutes' from users u join sessions s on s.user_id=u.id where u.id=$1 and s.id=$2 and s.expires_at>now() and u.disabled_at is null and (not u.mfa_enabled or s.mfa_verified)`, actor, session).Scan(&admin, &fresh)
	if errors.Is(e, pgx.ErrNoRows) || !admin && e == nil {
		return ErrInstanceAdmin
	}
	if e == nil && recent && !fresh {
		return ErrMFAFreshSession
	}
	return e
}
func (s *Store) IssueReset(ctx context.Context, actor, session, email, requestID string) (id, secret string, expires time.Time, err error) {
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		if e := s.checkInstanceAdmin(ctx, tx, actor, session, true); e != nil {
			return e
		}
		var user string
		e := tx.QueryRow(ctx, `select id from users where lower(email)=lower($1) and not is_demo and disabled_at is null and password_hash<>'' for update`, email).Scan(&user)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, `update password_reset_links set revoked_at=now(),token_hash=null where user_id=$1 and token_hash is not null`, user); e != nil {
			return e
		}
		id, secret = ids.New(), ids.Token(32)
		return tx.QueryRow(ctx, `insert into password_reset_links(id,user_id,issued_by,token_hash,expires_at,issue_request_id) values($1,$2,$3,$4,now()+interval '1 hour',$5) returning expires_at`, id, user, actor, ids.Hash(secret), requestID).Scan(&expires)
	})
	return
}
func (s *Store) ResetHistory(ctx context.Context, actor, session string) ([]api.ResetAudit, error) {
	if e := s.checkInstanceAdmin(ctx, s.Pool, actor, session, false); e != nil {
		return nil, e
	}
	return queryAll[api.ResetAudit](ctx, s.Pool, `select id,user_id,issued_by,created_at,expires_at,used_at,revoked_at,issue_request_id,use_request_id from password_reset_links order by created_at desc,id desc limit 100`)
}
func (s *Store) ResetTarget(ctx context.Context, secret string) (string, error) {
	var user string
	e := s.Pool.QueryRow(ctx, `select p.user_id from password_reset_links p join users u on u.id=p.user_id where p.token_hash=$1 and p.expires_at>now() and u.disabled_at is null`, ids.Hash(secret)).Scan(&user)
	if errors.Is(e, pgx.ErrNoRows) {
		e = ErrNotFound
	}
	return user, e
}
func (s *Store) UseReset(ctx context.Context, user, secret, hash, requestID string) error {
	return s.Tx(ctx, func(tx pgx.Tx) error {
		if e := affected(tx.Exec(ctx, `update users set password_hash=$2 where id=$1 and disabled_at is null`, user, hash)); e != nil {
			return e
		}
		if e := affected(tx.Exec(ctx, `update password_reset_links set token_hash=null,used_at=clock_timestamp(),use_request_id=$3 where user_id=$1 and token_hash=$2 and expires_at>clock_timestamp()`, user, ids.Hash(secret), requestID)); e != nil {
			return e
		}
		for _, stmt := range []string{`delete from sessions where user_id=$1`, `update user_mfa set challenge_hash=null,challenge_until=null where user_id=$1`, `update api_tokens set revoked_at=now() where user_id=$1 and revoked_at is null`} {
			if _, e := tx.Exec(ctx, stmt, user); e != nil {
				return e
			}
		}
		return nil
	})
}
