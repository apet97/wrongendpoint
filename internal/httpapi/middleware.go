package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/wrongendpoint/wrongendpoint/internal/auth"
	"github.com/wrongendpoint/wrongendpoint/internal/ids"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
)

const (
	sessionCookie = "we_session"
	sessionTTL    = 30 * 24 * time.Hour
)

// authenticate resolves the caller of a request.
//
//   - "Authorization: Bearer we_..." selects an API token. The token fixes the workspace.
//   - Otherwise the session cookie selects a user; the workspace comes from the
//     X-WrongEndpoint-Workspace header (or the workspace_id query parameter, for
//     EventSource and download links that cannot set headers) and membership is checked
//     against the database on every request.
func (s *Server) authenticate(r *http.Request, needWorkspace bool) (*auth.Principal, *Error) {
	ctx := r.Context()
	wsParam := r.Header.Get(workspaceHeader)
	if wsParam == "" {
		wsParam = r.URL.Query().Get("workspace_id")
	}
	if h := r.Header.Get("Authorization"); h != "" {
		secret, ok := strings.CutPrefix(h, "Bearer ")
		if !ok || !strings.HasPrefix(secret, "we_") || len(secret) > 128 {
			return nil, newError(http.StatusUnauthorized, "invalid_token", "The Authorization header must be `Bearer <API token>`.")
		}
		tp, err := s.store.TokenByHash(ctx, ids.Hash(secret))
		if errors.Is(err, store.ErrNotFound) {
			return nil, newError(http.StatusUnauthorized, "invalid_token", "The API token is invalid, expired or revoked.")
		}
		if err != nil {
			s.log.Error("token lookup", "error", err)
			return nil, newError(http.StatusServiceUnavailable, "", "Authentication is temporarily unavailable.")
		}
		if wsParam != "" && wsParam != tp.WorkspaceID {
			return nil, newError(http.StatusForbidden, "", "This API token belongs to a different workspace.")
		}
		return &auth.Principal{Kind: "token", UserID: tp.UserID, TokenID: tp.TokenID, TokenName: tp.Name,
			WorkspaceID: tp.WorkspaceID, Role: tp.Role, Scopes: tp.Scopes, IsDemo: tp.IsDemo}, nil
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil, newError(http.StatusUnauthorized, "", "Authentication is required.")
	}
	su, err := s.store.SessionByHash(ctx, ids.Hash(c.Value))
	if errors.Is(err, store.ErrNotFound) {
		return nil, newError(http.StatusUnauthorized, "session_expired", "The session has expired. Sign in again.")
	}
	if err != nil {
		s.log.Error("session lookup", "error", err)
		return nil, newError(http.StatusServiceUnavailable, "", "Authentication is temporarily unavailable.")
	}
	p := &auth.Principal{Kind: "user", UserID: su.UserID, Email: su.Email, Name: su.Name, SessionID: su.SessionID, IsDemo: su.IsDemo}
	if !needWorkspace {
		return p, nil
	}
	if !ids.Valid(wsParam) {
		return nil, newError(http.StatusBadRequest, "workspace_required", "Select a workspace with the X-WrongEndpoint-Workspace header.")
	}
	ws, err := s.store.WorkspaceForUser(ctx, wsParam, su.UserID)
	if errors.Is(err, store.ErrNotFound) {
		// Not a member and "does not exist" are indistinguishable on purpose.
		return nil, newError(http.StatusNotFound, "workspace_not_found", "The workspace was not found.")
	}
	if err != nil {
		s.log.Error("workspace lookup", "error", err)
		return nil, newError(http.StatusServiceUnavailable, "", "Authentication is temporarily unavailable.")
	}
	p.WorkspaceID, p.Role = ws.ID, ws.Role
	return p, nil
}

func (s *Server) writeHumaError(ctx huma.Context, e *Error) {
	if info := infoFrom(ctx.Context()); info != nil {
		e.RequestID = info.ID
	}
	ctx.SetHeader("Content-Type", "application/problem+json")
	if e.Status == http.StatusUnauthorized {
		ctx.SetHeader("WWW-Authenticate", `Bearer realm="wrongendpoint"`)
	}
	ctx.SetStatus(e.Status)
	json.NewEncoder(ctx.BodyWriter()).Encode(e) //nolint:errcheck
}

// authorize is the single enforcement point for authentication and permissions.
func (s *Server) authorize(ctx huma.Context, next func(huma.Context)) {
	perm, ok := ctx.Operation().Metadata["perm"].(auth.Permission)
	if !ok {
		s.log.Error("operation without permission declaration", "operation", ctx.Operation().OperationID)
		s.writeHumaError(ctx, newError(http.StatusInternalServerError, "", "An internal error occurred."))
		return
	}
	if perm.Public {
		next(ctx)
		return
	}
	r, _ := humago.Unwrap(ctx)
	p, apiErr := s.authenticate(r, !perm.Account)
	if apiErr != nil {
		s.writeHumaError(ctx, apiErr)
		return
	}
	if !p.Allows(perm) {
		msg := "Your role does not permit this operation."
		code := "insufficient_role"
		if perm.Account {
			msg, code = "This operation requires a user session, not an API token.", "session_required"
		} else if auth.RoleAtLeast(p.Role, perm.Role) {
			msg, code = "The API token lacks the `"+perm.Scope+"` scope.", "insufficient_scope"
		}
		s.writeHumaError(ctx, newError(http.StatusForbidden, code, msg))
		return
	}
	next(huma.WithValue(ctx, principalKey, p))
}

// ---------------------------------------------------------------- idempotency

type humaContext = huma.Context

type captureContext struct {
	humaContext
	status int
	buf    bytes.Buffer
}

func (c *captureContext) SetStatus(code int) {
	c.status = code
	c.humaContext.SetStatus(code)
}

func (c *captureContext) BodyWriter() io.Writer {
	return io.MultiWriter(c.humaContext.BodyWriter(), &c.buf)
}

func (c *captureContext) Unwrap() huma.Context { return c.humaContext }

// idempotency implements the Idempotency-Key contract for operations that opt in.
// It runs after authorize, so keys are scoped to the caller's workspace.
func (s *Server) idempotency(ctx huma.Context, next func(huma.Context)) {
	key := ctx.Header("Idempotency-Key")
	if _, enabled := ctx.Operation().Metadata["idempotent"]; !enabled || key == "" {
		next(ctx)
		return
	}
	p := principalFrom(ctx.Context())
	if p == nil || p.WorkspaceID == "" {
		next(ctx)
		return
	}
	if len(key) > 200 {
		s.writeHumaError(ctx, newError(http.StatusBadRequest, "", "The Idempotency-Key header is longer than 200 characters."))
		return
	}
	r, _ := humago.Unwrap(ctx)
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		s.writeHumaError(ctx, newError(http.StatusBadRequest, "", "The request body could not be read."))
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	h := sha256.New()
	h.Write([]byte(ctx.Operation().OperationID + "\x00" + r.URL.Path + "\x00"))
	h.Write(body)
	hash := h.Sum(nil)

	c := ctx.Context()
	stored, err := s.store.BeginIdempotent(c, p.WorkspaceID, key, hash)
	switch {
	case err != nil:
		s.log.Error("idempotency lookup", "error", err)
		s.writeHumaError(ctx, newError(http.StatusServiceUnavailable, "", "The request could not be processed. Retry."))
		return
	case stored != nil && !bytes.Equal(stored.RequestHash, hash):
		s.writeHumaError(ctx, newError(http.StatusConflict, "idempotency_key_reused", "This Idempotency-Key was already used with a different request."))
		return
	case stored != nil && stored.Status == nil:
		ctx.SetHeader("Retry-After", "1")
		s.writeHumaError(ctx, newError(http.StatusConflict, "idempotency_in_progress", "A request with this Idempotency-Key is still in progress."))
		return
	case stored != nil:
		if *stored.Status >= 400 {
			ctx.SetHeader("Content-Type", "application/problem+json")
		} else {
			ctx.SetHeader("Content-Type", "application/json")
		}
		ctx.SetHeader("Idempotent-Replayed", "true")
		ctx.SetStatus(*stored.Status)
		ctx.BodyWriter().Write(stored.Response) //nolint:errcheck
		return
	}
	cc := &captureContext{humaContext: ctx}
	next(cc)
	st := cc.status
	if st == 0 {
		st = http.StatusOK
	}
	wctx := context.WithoutCancel(c)
	if st >= 500 {
		// Do not pin a server failure to the key: let the client retry for real.
		_ = s.store.DeleteIdempotent(wctx, p.WorkspaceID, key)
		return
	}
	if err := s.store.FinishIdempotent(wctx, p.WorkspaceID, key, st, cc.buf.Bytes()); err != nil {
		s.log.Error("store idempotent response", "error", err)
	}
}
