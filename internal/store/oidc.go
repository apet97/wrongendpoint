package store

import (
	"context"
	"encoding/hex"
	"errors"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/secrets"
	"github.com/jackc/pgx/v5"
)

func (s *Store) SaveOIDCLogin(ctx context.Context, state, browser, nonce, verifier string) error {
	stateHash := ids.Hash(state)
	sealed, err := s.Box.Seal([]byte(verifier), oidcVerifierContext(state, stateHash, s.Box.ActiveKey()))
	if err != nil {
		return err
	}
	return s.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `delete from oidc_logins where expires_at<=now() or browser_hash=$1`, ids.Hash(browser)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `insert into oidc_logins(state_hash,browser_hash,nonce,verifier_secret,expires_at) values($1,$2,$3,$4,now()+interval '5 minutes')`, stateHash, ids.Hash(browser), nonce, sealed)
		return err
	})
}
func (s *Store) TakeOIDCLogin(ctx context.Context, state, browser string) (nonce, verifier string, err error) {
	var sealed []byte
	err = s.Pool.QueryRow(ctx, `delete from oidc_logins where state_hash=$1 and browser_hash=$2 and expires_at>now() returning nonce,verifier_secret`, ids.Hash(state), ids.Hash(browser)).Scan(&nonce, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return
	}
	id, err := secrets.KeyID(sealed)
	if err != nil {
		return "", "", err
	}
	b, err := s.Box.Open(sealed, oidcVerifierContext(state, ids.Hash(state), id))
	return nonce, string(b), err
}
func oidcVerifierContext(state string, hash []byte, id uint32) string {
	if id == 0 {
		return "oidc:" + state
	}
	return "oidc-hash:" + hex.EncodeToString(hash)
}

func (s *Store) LinkOIDC(ctx context.Context, issuer, subject, email, name string, signup bool) (string, error) {
	var user string
	err := s.Tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1,127101))`, email); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `select u.id from oidc_identities i join users u on u.id=i.user_id where i.issuer=$1 and i.subject=$2 and not u.is_demo and u.disabled_at is null for update of u`, issuer, subject).Scan(&user)
		if err == nil {
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var blocked bool
		err = tx.QueryRow(ctx, `select id,(is_demo or disabled_at is not null) from users where lower(email)=lower($1) for update`, email).Scan(&user, &blocked)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if !signup {
				return ErrNotFound
			}
			u, e := s.CreateUser(ctx, tx, email, name, "", false, false)
			if e != nil {
				return e
			}
			user = u.ID
			if _, e = tx.Exec(ctx, `update users set oidc_provisioned=true where id=$1`, user); e != nil {
				return e
			}
		case err != nil:
			return err
		case blocked:
			return ErrNotFound
		}
		_, err = tx.Exec(ctx, `insert into oidc_identities(issuer,subject,user_id) values($1,$2,$3)`, issuer, subject, user)
		return mapErr(err)
	})
	return user, err
}
