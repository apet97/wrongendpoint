package httpapi

import (
	"context"
	"github.com/apet97/wrongendpoint/internal/config"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/store"
)

type ctxKey int

const (
	infoKey ctxKey = iota
	recheckKey
	principalKey
)

type requestInfo struct {
	DataCredentials config.DataCredentials
	OmittedHeaders  int
	ID              string
	IP              string
	UserAgent       string
	Secure          bool
	ReturnEnvelope  []string
}

func infoFrom(ctx context.Context) *requestInfo {
	info, _ := ctx.Value(infoKey).(*requestInfo)
	return info
}

func principalFrom(ctx context.Context) *auth.Principal {
	p, _ := ctx.Value(principalKey).(*auth.Principal)
	return p
}

func mustPrincipal(ctx context.Context) *auth.Principal {
	p := principalFrom(ctx)
	if p == nil {
		panic("httpapi: handler reached without principal")
	}
	return p
}

func (s *Server) audit(ctx context.Context, action, targetType, targetID string, detail map[string]any) error {
	p := mustPrincipal(ctx)
	rec := store.AuditRecord{WorkspaceID: p.WorkspaceID, ActorType: string(p.Kind), ActorID: p.ActorID(), ActorLabel: p.Label(), Action: action, TargetType: targetType, TargetID: targetID, Detail: detail}
	if info := infoFrom(ctx); info != nil {
		rec.IP, rec.RequestID = info.IP, info.ID
	}
	if err := s.store.InsertAudit(ctx, s.store.DB(ctx), rec); err != nil {
		s.log.Error("write audit entry", "action", action, "error", err)
		return newError(503, "audit_unavailable", "The required audit record could not be saved.")
	}
	return nil
}
