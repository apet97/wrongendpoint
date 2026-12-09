package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
)

const (
	sessionCookie = config.SessionCookie
	sessionTTL    = 30 * 24 * time.Hour
)

func (s *Server) authenticate(r *http.Request, needWorkspace, recordUse bool) (*auth.Principal, *Error) {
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
		tp, err := s.store.TokenByHash(ctx, ids.Hash(secret), recordUse)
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
		return &auth.Principal{Kind: auth.TokenPrincipal, ApprovalRequired: tp.ApprovalRequired, UserID: tp.UserID, TokenID: tp.TokenID, TokenName: tp.Name,
			WorkspaceID: tp.WorkspaceID, Role: tp.Role, Scopes: tp.Scopes, IsDemo: tp.IsDemo}, nil
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil, newError(http.StatusUnauthorized, "", "Authentication is required.")
	}
	su, err := s.store.SessionByHash(ctx, ids.Hash(c.Value), recordUse)
	if errors.Is(err, store.ErrNotFound) {
		return nil, newError(http.StatusUnauthorized, "session_expired", "The session has expired. Sign in again.")
	}
	if err != nil {
		s.log.Error("session lookup", "error", err)
		return nil, newError(http.StatusServiceUnavailable, "", "Authentication is temporarily unavailable.")
	}
	p := &auth.Principal{Kind: "user", UserID: su.UserID, Email: su.Email, Name: su.Name, SessionID: su.SessionID, IsDemo: su.IsDemo, MFAVerified: su.MFAVerified, IsInstanceAdmin: su.IsInstanceAdmin}
	if !needWorkspace {
		return p, nil
	}
	if !ids.Valid(wsParam) {
		return nil, newError(http.StatusBadRequest, "workspace_required", "Select a workspace with the X-WrongEndpoint-Workspace header.")
	}
	ws, err := s.store.WorkspaceForUser(ctx, wsParam, su.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, newError(http.StatusNotFound, "workspace_not_found", "The workspace was not found.")
	}
	if err != nil {
		s.log.Error("workspace lookup", "error", err)
		return nil, newError(http.StatusServiceUnavailable, "", "Authentication is temporarily unavailable.")
	}
	if ws.RequireMFA && !p.MFAVerified {
		return nil, newError(403, "mfa_required", "This workspace requires a verified second factor.")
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

func (s *Server) authorize(ctx huma.Context, next func(huma.Context)) {
	perm, ok := ctx.Operation().Metadata["perm"].(auth.Permission)
	if !ok {
		s.log.Error("operation without permission declaration", "operation", ctx.Operation().OperationID)
		s.writeHumaError(ctx, newError(http.StatusInternalServerError, "", "An internal error occurred."))
		return
	}
	if perm.Public || perm.Capability != "" {
		next(ctx)
		return
	}
	r, _ := humago.Unwrap(ctx)
	readOnly := readOnlyComputation(ctx.Operation())
	// Older servers reject this authorization scheme before any mutation.
	boundToken, bound := strings.CutPrefix(r.Header.Get("Authorization"), "WE-Approved ")
	if bound {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+boundToken)
	}
	p, apiErr := s.authenticate(r, !perm.Account, !readOnly && !dryRequested(ctx))
	if apiErr != nil {
		s.writeHumaError(ctx, apiErr)
		return
	}
	if !p.Allows(perm) {
		msg := "Your role does not permit this operation."
		code := "insufficient_role"
		if (perm.Account || perm.Principal == auth.UserPrincipal) && p.Kind != auth.UserPrincipal {
			msg, code = "This operation requires a user session, not an API token.", "session_required"
		} else if perm.InstanceAdmin {
			msg = "Only the setup account can manage reset links."
		} else if auth.RoleAtLeast(p.Role, perm.Role) {
			msg, code = "The API token lacks the `"+perm.Scope+"` scope.", "insufficient_scope"
		}
		s.writeHumaError(ctx, newError(http.StatusForbidden, code, msg))
		return
	}
	write := approvalWrite(r.Method, readOnly)
	deferApproval := r.Header.Get("Idempotency-Key") != "" && durableIdempotencyOperation(ctx.Operation().OperationID)
	if bound || r.Header.Get(approvalHeader) != "" || (p.ApprovalRequired && write && !deferApproval) {
		original, _ := humago.Unwrap(ctx)
		use, e := bindApproval(original, ctx.Operation().OperationID)
		if e != nil {
			s.writeHumaError(ctx, e)
			return
		}
		ctx = huma.WithValue(ctx, approvalKey{}, use)
	}
	if r.URL.Query().Get("wait") != "" || ctx.Operation().OperationID == "run-client-request" || ctx.Operation().OperationID == "run-test-suite" || ctx.Operation().OperationID == "run-test-case" || ctx.Operation().OperationID == "test-auth-profile" || ctx.Operation().OperationID == "send-to-endpoint" || ctx.Operation().OperationID == "create-replay" || ctx.Operation().OperationID == "apply-configuration" || ctx.Operation().OperationID == "read-git-configuration" {
		recheck := func(ctx context.Context) error {
			live, err := s.authenticate(r.WithContext(ctx), !perm.Account, false)
			if err != nil {
				return err
			}
			if live.WorkspaceID != p.WorkspaceID || live.Kind != p.Kind || live.ActorID() != p.ActorID() || live.Role != p.Role || !slices.Equal(live.Scopes, p.Scopes) || live.ApprovalRequired != p.ApprovalRequired || !live.Allows(perm) {
				return errForbidden("Access to this resource has changed.")
			}
			return nil
		}
		ctx = huma.WithValue(ctx, recheckKey, recheck)
	}
	next(huma.WithValue(ctx, principalKey, p))
}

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

type replayStartKey struct{}

func durableIdempotencyOperation(op string) bool {
	return op == "create-replay" || op == "send-to-endpoint" || op == "test-auth-profile" || op == "run-client-request" || op == "apply-configuration"
}

func (s *Server) idempotency(ctx huma.Context, next func(huma.Context)) {
	isReplay := ctx.Operation().OperationID == "create-replay"
	durable := durableIdempotencyOperation(ctx.Operation().OperationID)
	if _, bound := approvalBudget(ctx.Context()); bound && !durable {
		next(ctx)
		return
	}
	key := ctx.Header("Idempotency-Key")
	if _, enabled := ctx.Operation().Metadata["idempotent"]; !enabled || key == "" || dryRequested(ctx) {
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
	if query := r.URL.Query().Encode(); query != "" {
		h.Write([]byte("\x00" + query + "\x00"))
	}
	h.Write(body)
	hash := h.Sum(nil)

	c := ctx.Context()
	start := store.StartIdentity{WorkspaceID: p.WorkspaceID, Actor: p.ActorID(), Key: key, RequestHash: hash}
	legacyStart := start
	if durable {
		start.Key = "sha256:" + digest([]byte(key))
	}
	var (
		stored     *store.IdempotentRequest
		generation string
	)
	if durable {
		stored, err = s.store.LookupStart(c, start)
		// Existing installations may still have a response bound to a raw
		// pre-upgrade key. Honor it through its normal retention window.
		if err == nil && stored == nil {
			stored, err = s.store.LookupStart(c, legacyStart)
		}
	} else {
		generation, stored, err = s.store.BeginIdempotent(c, start)
	}
	switch {
	case errors.Is(err, store.ErrStartInProgress):
		s.writeHumaError(ctx, newError(http.StatusConflict, "idempotency_in_progress", "A request with this Idempotency-Key is still in progress."))
		return
	case err != nil:
		s.log.Error("idempotency lookup", "error", err)
		s.writeHumaError(ctx, newError(http.StatusServiceUnavailable, "", "The request could not be processed. Retry."))
		return
	case stored != nil && !bytes.Equal(stored.RequestHash, hash):
		s.writeHumaError(ctx, newError(http.StatusConflict, "idempotency_key_reused", "This Idempotency-Key was already used with a different request."))
		return
	case isReplay && stored != nil && stored.AwaitingApproval:
		next(huma.WithValue(ctx, replayStartKey{}, start))
		return
	case stored != nil && stored.Status == nil:
		ctx.SetHeader("Retry-After", "1")
		s.writeHumaError(ctx, newError(http.StatusConflict, "idempotency_in_progress", "A request with this Idempotency-Key is still in progress."))
		return
	case stored != nil && len(stored.Response) == 0:
		s.writeHumaError(ctx, newError(http.StatusConflict, "idempotency_response_unavailable", "The original response is unavailable and this key still identifies the previous request."))
		return
	case stored != nil:
		if recheck, ok := c.Value(recheckKey).(func(context.Context) error); ok {
			if err := recheck(c); err != nil {
				var problem *Error
				if !errors.As(err, &problem) {
					problem = newError(http.StatusForbidden, "", "Access to the operation has changed.")
				}
				s.writeHumaError(ctx, problem)
				return
			}
		}
		if ctx.Operation().OperationID == "send-to-endpoint" {
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/endpoints/"), "/send")
			if _, err := s.store.GetEndpoint(c, p.WorkspaceID, id); err != nil {
				problem, ok := s.mapStoreErr(err, "endpoint").(*Error)
				if !ok {
					problem = newError(http.StatusServiceUnavailable, "", "The endpoint could not be checked.")
				}
				s.writeHumaError(ctx, problem)
				return
			}
		}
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
	if durable {
		next(huma.WithValue(ctx, replayStartKey{}, start))
		return
	}
	cc := &captureContext{humaContext: ctx}
	next(cc)
	st := cc.status
	if st == 0 {
		st = http.StatusOK
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(c), 5*time.Second)
	defer cancel()
	if err := s.store.FinishIdempotent(wctx, start, generation, st, cc.buf.Bytes(), ""); err != nil {
		s.log.Error("store idempotent response", "error", err)
	}
}
