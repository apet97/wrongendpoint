package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (s *Server) resetError(e error) error {
	switch {
	case errors.Is(e, store.ErrInstanceAdmin):
		return errForbidden("Only the setup account can manage reset links.")
	case errors.Is(e, store.ErrMFAFreshSession):
		return newError(403, "fresh_session_required", "Sign in again before issuing a reset link.")
	default:
		return s.mapStoreErr(e, "password reset")
	}
}
func (s *Server) registerReset() {
	admin := auth.Permission{Account: true, InstanceAdmin: true}
	type issue struct {
		Body struct {
			Email string `json:"email" maxLength:"254"`
		}
	}
	reg(s, http.MethodPost, "/admin/password-reset-links", "create-password-reset-link", "Authentication", "Issue a one-hour password reset link as the setup account", admin, func(ctx context.Context, in *issue) (*Out[api.ResetLink], error) {
		p := mustPrincipal(ctx)
		email, e := normalizeEmail(in.Body.Email)
		if e != nil {
			return nil, e
		}
		id, secret, expires, e := s.store.IssueReset(ctx, p.UserID, p.SessionID, email, infoFrom(ctx).ID)
		if e != nil {
			return nil, s.resetError(e)
		}
		return out(api.ResetLink{ID: id, URL: strings.TrimRight(s.cfg.BaseURL.String(), "/") + "/reset-password#" + secret, ExpiresAt: expires}), nil
	}, status(201))
	reg(s, http.MethodGet, "/admin/password-reset-links", "list-password-reset-links", "Authentication", "Read the last 100 link audit records without their secrets", admin, func(ctx context.Context, _ *struct{}) (*Out[[]api.ResetAudit], error) {
		p := mustPrincipal(ctx)
		rows, e := s.store.ResetHistory(ctx, p.UserID, p.SessionID)
		if e != nil {
			return nil, s.resetError(e)
		}
		return out(rows), nil
	})
	type use struct {
		Body struct {
			Token    string `json:"token" minLength:"1" maxLength:"128"`
			Password string `json:"password" minLength:"10" maxLength:"256"`
		}
	}
	reg(s, http.MethodPost, "/auth/reset-password", "reset-password", "Authentication", "Redeem a one-time link and revoke old sessions and API tokens", permPublic, func(ctx context.Context, in *use) (*struct{}, error) {
		info := infoFrom(ctx)
		if !s.loginLimiter.Allow("pwreset:" + info.IP) {
			return nil, newError(429, "rate_limited", "Too many password reset attempts.")
		}
		invalid := func() error {
			return newError(400, "invalid_reset_link", "The password reset link is invalid, expired, superseded or already used.")
		}
		user, e := s.store.ResetTarget(ctx, in.Body.Token)
		if errors.Is(e, store.ErrNotFound) {
			return nil, invalid()
		}
		if e != nil {
			return nil, s.resetError(e)
		}
		if e = auth.ValidatePassword(in.Body.Password); e != nil {
			return nil, errInvalid("password", e.Error())
		}
		hash, e := auth.HashPassword(in.Body.Password)
		if e != nil {
			return nil, s.resetError(e)
		}
		e = s.store.UseReset(ctx, user, in.Body.Token, hash, info.ID)
		if errors.Is(e, store.ErrNotFound) {
			return nil, invalid()
		}
		if e != nil {
			return nil, s.resetError(e)
		}
		return &struct{}{}, nil
	}, status(204))
}
