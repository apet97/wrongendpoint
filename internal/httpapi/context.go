package httpapi

import (
	"context"

	"github.com/wrongendpoint/wrongendpoint/internal/auth"
	"github.com/wrongendpoint/wrongendpoint/internal/store"
)

type ctxKey int

const (
	infoKey ctxKey = iota
	principalKey
)

// requestInfo is per-request metadata set by the outermost middleware.
type requestInfo struct {
	ID        string
	IP        string
	UserAgent string
	Secure    bool
}

func infoFrom(ctx context.Context) *requestInfo {
	info, _ := ctx.Value(infoKey).(*requestInfo)
	return info
}

func principalFrom(ctx context.Context) *auth.Principal {
	p, _ := ctx.Value(principalKey).(*auth.Principal)
	return p
}

// mustPrincipal returns the authenticated caller. Handlers of non-public operations can
// rely on it because the authorization middleware runs first.
func mustPrincipal(ctx context.Context) *auth.Principal {
	p := principalFrom(ctx)
	if p == nil {
		panic("httpapi: handler reached without principal")
	}
	return p
}

// audit appends an entry to the workspace audit log. Failures are logged, not returned:
// the audited action has already happened.
func (s *Server) audit(ctx context.Context, action, targetType, targetID string, detail map[string]any) {
	p := principalFrom(ctx)
	if p == nil || p.WorkspaceID == "" {
		return
	}
	s.auditFor(ctx, p.WorkspaceID, p, action, targetType, targetID, detail)
}

func (s *Server) auditFor(ctx context.Context, workspaceID string, p *auth.Principal, action, targetType, targetID string, detail map[string]any) {
	rec := store.AuditRecord{WorkspaceID: workspaceID, ActorType: "system", Action: action, TargetType: targetType, TargetID: targetID, Detail: detail}
	if p != nil {
		rec.ActorType, rec.ActorID, rec.ActorLabel = p.Kind, p.ActorID(), p.Label()
	}
	if info := infoFrom(ctx); info != nil {
		rec.IP, rec.RequestID = info.IP, info.ID
	}
	if err := s.store.InsertAudit(context.WithoutCancel(ctx), s.store.Pool, rec); err != nil {
		s.log.Error("write audit entry", "error", err, "action", action)
	}
}
