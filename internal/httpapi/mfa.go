package httpapi

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/jackc/pgx/v5"
	qrcode "github.com/skip2/go-qrcode"
)

type enrollment struct {
	Secret string `json:"secret"`
	QR     string `json:"qr_png_base64"`
}
type recovery struct {
	Codes []string `json:"recovery_codes"`
}

func (s *Server) factorError(e error) error {
	switch {
	case errors.Is(e, store.ErrMFALimited):
		return newError(429, "rate_limited", "Too many incorrect codes. Wait five minutes before trying again.")
	case errors.Is(e, store.ErrMFAInvalid):
		return newError(401, "invalid_mfa", "The code or challenge is invalid, expired or already used.")
	case errors.Is(e, store.ErrMFAFreshSession):
		return newError(403, "fresh_session_required", "Recent sign-in is required for enrollment.")
	default:
		return s.mapStoreErr(e, "authenticator")
	}
}
func (s *Server) registerMFA() {
	reg(s, http.MethodPost, "/me/mfa/enroll", "enroll-mfa", "Authentication", "Start authenticator enrollment in a recent session", permAccount, func(ctx context.Context, _ *struct{}) (*Out[enrollment], error) {
		p := mustPrincipal(ctx)
		if p.IsDemo {
			return nil, errForbidden("Demo accounts cannot enroll an authenticator.")
		}
		key, e := s.store.BeginEnrollment(ctx, p.UserID, p.SessionID)
		if e != nil {
			return nil, s.factorError(e)
		}
		v := url.Values{"secret": {key}, "issuer": {"WrongEndpoint"}, "algorithm": {"SHA1"}, "digits": {"6"}, "period": {"30"}}
		uri := "otpauth://totp/" + url.PathEscape("WrongEndpoint:"+p.Email) + "?" + v.Encode()
		png, e := qrcode.Encode(uri, qrcode.Medium, 256)
		if e != nil {
			return nil, s.mapStoreErr(e, "QR image")
		}
		return out(enrollment{key, base64.StdEncoding.EncodeToString(png)}), nil
	})
	type confirm struct {
		Body struct {
			Code string `json:"code" minLength:"6" maxLength:"6"`
		}
	}
	reg(s, http.MethodPost, "/me/mfa/confirm", "confirm-mfa", "Authentication", "Verify an authenticator and receive ten recovery codes once", permAccount, func(ctx context.Context, in *confirm) (*Out[recovery], error) {
		p := mustPrincipal(ctx)
		res, e := s.store.ProveFactor(ctx, store.FactorProof{User: p.UserID, Session: p.SessionID, Code: in.Body.Code})
		if e != nil {
			return nil, s.factorError(e)
		}
		return out(recovery{res.Recovery}), nil
	})
	type complete struct {
		Body struct {
			Challenge string `json:"challenge" minLength:"1" maxLength:"128"`
			Code      string `json:"code" minLength:"1" maxLength:"128"`
		}
	}
	reg(s, http.MethodPost, "/auth/mfa/complete", "complete-mfa-login", "Authentication", "Finish sign-in with a one-time or recovery code", permPublic, func(ctx context.Context, in *complete) (*sessionOut, error) {
		info := infoFrom(ctx)
		if !s.loginLimiter.Allow("mfa:" + info.IP) {
			return nil, newError(429, "rate_limited", "Too many sign-in attempts.")
		}
		secret := ids.Token(32)
		res, e := s.store.ProveFactor(ctx, store.FactorProof{Challenge: in.Body.Challenge, Code: in.Body.Code, SessionSecret: secret, IP: info.IP, UserAgent: info.UserAgent, TTL: sessionTTL})
		if e != nil {
			return nil, s.factorError(e)
		}
		return s.sessionResponse(ctx, res.User, secret, sessionTTL)
	})
	type targetMember struct {
		ID string `path:"user_id" format:"uuid"`
	}
	reg(s, http.MethodPost, "/workspace/members/{user_id}/reset-mfa", "reset-member-mfa", "Workspace", "Reset a member's authenticator and revoke their sessions", perm(api.RoleAdmin, "workspace:admin"), func(ctx context.Context, in *targetMember) (*struct{}, error) {
		p := mustPrincipal(ctx)
		if p.Kind != "user" || !p.MFAVerified || p.IsDemo || p.UserID == in.ID {
			return nil, errForbidden("A different administrator signed in with MFA must reset the authenticator.")
		}
		err := s.store.Tx(ctx, func(tx pgx.Tx) error {
			var instanceAdmin, targetAdmin, otherMembership bool
			var role string
			if e := tx.QueryRow(ctx, `select actor.is_instance_admin,target.is_instance_admin,m.role,exists(select 1 from memberships where user_id=target.id and workspace_id<>m.workspace_id) from users target join memberships m on m.user_id=target.id and m.workspace_id=$1 join users actor on actor.id=$2 where target.id=$3 for update of target,m`, p.WorkspaceID, p.UserID, in.ID).Scan(&instanceAdmin, &targetAdmin, &role, &otherMembership); e != nil {
				if errors.Is(e, pgx.ErrNoRows) {
					return errNotFound("The member")
				}
				return e
			}
			if targetAdmin || (!instanceAdmin && (otherMembership || role == api.RoleOwner || (role == api.RoleAdmin && p.Role != api.RoleOwner))) {
				return errForbidden("This account is outside your reset authority.")
			}
			if tag, e := tx.Exec(ctx, `delete from user_mfa using users where user_mfa.user_id=users.id and users.mfa_enabled and users.id=$1`, in.ID); e != nil {
				return e
			} else if tag.RowsAffected() == 0 {
				return errConflict("conflict", "This member has no enrolled authenticator.")
			}
			if _, e := tx.Exec(ctx, `update users set mfa_enabled=false where id=$1`, in.ID); e != nil {
				return e
			}
			if _, e := tx.Exec(ctx, `delete from sessions where user_id=$1`, in.ID); e != nil {
				return e
			}
			info := infoFrom(ctx)
			return s.store.InsertAudit(ctx, tx, store.AuditRecord{WorkspaceID: p.WorkspaceID, ActorType: "user", ActorID: p.UserID, ActorLabel: p.Label(), TargetType: "user", TargetID: in.ID, Action: "member.mfa_reset", IP: info.IP, RequestID: info.ID})
		})
		if err != nil {
			return nil, s.mapStoreErr(err, "member")
		}
		return &struct{}{}, nil
	}, status(204))
}
