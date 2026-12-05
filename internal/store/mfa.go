package store

import (
	"context"
	"encoding/base32"
	"errors"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/jackc/pgx/v5"
)

var ErrMFAInvalid = errors.New("invalid factor or expired challenge")
var ErrMFALimited = errors.New("too many factor attempts")
var ErrMFAFreshSession = errors.New("recent sign-in required")

func (s *Store) BeginEnrollment(ctx context.Context, user, session string) (string, error) {
	key := strings.ToUpper(ids.Token(20))
	cipher, err := s.Box.Seal([]byte(key), "mfa:"+user)
	if err != nil {
		return "", err
	}
	err = s.Tx(ctx, func(tx pgx.Tx) error {
		var enabled, fresh bool
		if e := tx.QueryRow(ctx, `select mfa_enabled,exists(select 1 from sessions where id=$2 and user_id=$1 and created_at>now()-interval '10 minutes') from users where id=$1 for update`, user, session).Scan(&enabled, &fresh); e != nil {
			return e
		}
		if enabled {
			return ErrConflict
		}
		if !fresh {
			return ErrMFAFreshSession
		}
		_, e := tx.Exec(ctx, `insert into user_mfa(user_id,secret,enrollment_session,enrollment_until) values($1,$2,$3,now()+interval '10 minutes') on conflict(user_id) do update set secret=excluded.secret,enrollment_session=excluded.enrollment_session,enrollment_until=excluded.enrollment_until`, user, cipher, session)
		return e
	})
	return key, err
}

func (s *Store) StartLogin(ctx context.Context, user, expectedHash, sessionSecret, ip, ua string, ttl time.Duration) (string, error) {
	challenge := ""
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		var enabled bool
		if e := tx.QueryRow(ctx, `select mfa_enabled from users where id=$1 and disabled_at is null and ($2='' or password_hash=$2) for update`, user, expectedHash).Scan(&enabled); e != nil {
			return e
		}
		if !enabled {
			_, e := s.CreateSession(ctx, tx, user, ids.Hash(sessionSecret), ip, ua, ttl)
			return e
		}
		challenge = ids.Token(32)
		return affected(tx.Exec(ctx, `update user_mfa set challenge_hash=$2,challenge_until=now()+interval '5 minutes' where user_id=$1`, user, ids.Hash(challenge)))
	})
	return challenge, err
}

type FactorProof struct {
	User, Session, Challenge, Code, SessionSecret, IP, UserAgent string
	TTL                                                          time.Duration
}
type FactorResult struct {
	User     string
	Recovery []string
}

func (s *Store) ProveFactor(ctx context.Context, p FactorProof) (FactorResult, error) {
	var result FactorResult
	var denial error
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		user := p.User
		enroll := p.Session != ""
		if !enroll {
			e := tx.QueryRow(ctx, `select user_id from user_mfa where challenge_hash=$1 and challenge_until>now()`, ids.Hash(p.Challenge)).Scan(&user)
			if errors.Is(e, pgx.ErrNoRows) {
				return ErrMFAInvalid
			}
			if e != nil {
				return e
			}
		}
		var enabled bool
		if e := tx.QueryRow(ctx, `select mfa_enabled from users where id=$1 and disabled_at is null for update`, user).Scan(&enabled); e != nil {
			return e
		}
		if enabled == enroll {
			return ErrMFAInvalid
		}
		var secret []byte
		var last int64
		var failures int
		var now time.Time
		e := tx.QueryRow(ctx, `select secret,last_step,case when window_start>now()-interval '5 minutes' then failures else 0 end,now() from user_mfa where user_id=$1 and ((enrollment_session::text=$2 and enrollment_until>now()) or (challenge_hash=$3 and challenge_until>now() and $2='')) for update`, user, p.Session, ids.Hash(p.Challenge)).Scan(&secret, &last, &failures, &now)
		if errors.Is(e, pgx.ErrNoRows) {
			return ErrMFAInvalid
		}
		if e != nil {
			return e
		}
		if failures >= 5 {
			return ErrMFALimited
		}
		plain, e := s.Box.Open(secret, "mfa:"+user)
		if e != nil {
			return e
		}
		key, e := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(string(plain))
		if e != nil {
			return e
		}
		step, ok := auth.VerifyTOTP(key, p.Code, now, last)
		if !ok && !enroll {
			tag, e := tx.Exec(ctx, `delete from mfa_recovery_codes where user_id=$1 and code_hash=$2`, user, ids.Hash(p.Code))
			if e != nil {
				return e
			}
			ok = tag.RowsAffected() == 1
			step = last
		}
		if !ok {
			denial = ErrMFAInvalid
			_, e := tx.Exec(ctx, `update user_mfa set failures=$2+1,window_start=case when $2=0 then now() else window_start end where user_id=$1`, user, failures)
			return e
		}
		if _, e := tx.Exec(ctx, `update user_mfa set last_step=$2,failures=0,challenge_hash=null,challenge_until=null,enrollment_session=null,enrollment_until=null where user_id=$1`, user, step); e != nil {
			return e
		}
		sid := p.Session
		if enroll {
			if _, e := tx.Exec(ctx, `update users set mfa_enabled=true where id=$1`, user); e != nil {
				return e
			}
			if _, e := tx.Exec(ctx, `delete from sessions where user_id=$1 and id<>$2`, user, sid); e != nil {
				return e
			}
			for range 10 {
				code := "rc-" + ids.Token(16)
				if _, e := tx.Exec(ctx, `insert into mfa_recovery_codes(user_id,code_hash) values($1,$2)`, user, ids.Hash(code)); e != nil {
					return e
				}
				result.Recovery = append(result.Recovery, code)
			}
		} else {
			var e error
			sid, e = s.CreateSession(ctx, tx, user, ids.Hash(p.SessionSecret), p.IP, p.UserAgent, p.TTL)
			if e != nil {
				return e
			}
		}
		result.User = user
		return affected(tx.Exec(ctx, `update sessions set mfa_verified=true where id=$1 and user_id=$2`, sid, user))
	})
	if err != nil {
		return FactorResult{}, err
	}
	return result, denial
}
