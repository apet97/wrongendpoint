package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const approvalHeader = "X-WrongEndpoint-Approval"

type approvalKey struct{}
type approvalUse struct {
	nonce, operation, path, bodyHash     string
	budget                               int
	revision                             int64
	expiresAt                            time.Time
	approverID, replaySet, clientBinding string
}

func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func bodyFingerprint(b []byte) (string, error) {
	var compact bytes.Buffer
	if len(b) > 0 {
		if err := json.Compact(&compact, b); err != nil {
			return "", err
		}
	}
	return digest(compact.Bytes()), nil
}

// Only concrete agent actions can carry an approval. Match UUID path segments
// independently of the caller and reject query overrides.
func approvedPath(template, path string) bool {
	a, b := strings.Split(template, "/"), strings.Split(path, "/")
	if len(a) != len(b) {
		return false
	}
	for i, v := range a {
		if v == "{id}" {
			if !ids.Valid(b[i]) {
				return false
			}
		} else if v != b[i] {
			return false
		}
	}
	return true
}
func approvable(id string) bool {
	switch id {
	case "create-endpoint", "send-to-endpoint", "retry-delivery", "create-replay", "create-mock", "create-mock-rule", "run-test-suite", "create-destination", "update-destination", "create-route", "update-route", "create-test-case", "test-auth-profile", "run-client-request", "apply-configuration", "read-git-configuration":
		return true
	}
	return false
}
func (s *Server) registerApprovals() {
	type revisionIn struct {
		ClientRequestID       string `query:"client_request_id" format:"uuid" doc:"Saved request to bind when reviewing an HTTP Client run."`
		ClientRequestRevision int64  `query:"client_request_revision" minimum:"1" doc:"Saved request revision being reviewed."`
	}
	type revision struct {
		Revision      int64  `json:"revision"`
		ClientBinding string `json:"client_binding,omitempty" doc:"Binding for the reviewed HTTP Client request and its dependencies."`
	}
	reg(s, http.MethodGet, "/agent-approvals/revision", "get-approval-revision", "Administration", "Read the workspace revision and optional HTTP Client binding for independent approval", perm(api.RoleAdmin, "workspace:admin"), func(ctx context.Context, in *revisionIn) (*Out[revision], error) {
		p := mustPrincipal(ctx)
		var v revision
		switch {
		case in.ClientRequestID == "" && in.ClientRequestRevision == 0:
			if err := s.store.DB(ctx).QueryRow(ctx, `select approval_revision from workspaces where id=$1`, p.WorkspaceID).Scan(&v.Revision); err != nil {
				return nil, s.mapStoreErr(err, "revision")
			}
		case in.ClientRequestID == "" || in.ClientRequestRevision < 1:
			return nil, errInvalid("client_request_revision", "Supply both a saved request ID and its reviewed revision.")
		default:
			if !p.HasScope("http-client:read") || !p.HasScope("destinations:read") {
				return nil, errForbidden("Reviewing an HTTP Client binding requires request and destination access.")
			}
			binding, revision, err := s.store.ClientApprovalBinding(ctx, p.WorkspaceID, in.ClientRequestID, in.ClientRequestRevision)
			if err != nil {
				return nil, s.mapStoreErr(err, "reviewed HTTP client request")
			}
			v.Revision, v.ClientBinding = revision, digest([]byte(binding))
		}
		return out(v), nil
	})
	type input struct {
		Body struct {
			Revision      int64  `json:"revision" minimum:"1" doc:"Workspace configuration revision reviewed by the approver."`
			ClientBinding string `json:"client_binding,omitempty" pattern:"^[a-f0-9]{64}$" doc:"Binding returned with the reviewed HTTP Client request revision. Required for run-client-request."`
			ReplaySet     string `json:"replay_set,omitempty" pattern:"^[a-f0-9]{64}$" doc:"Complete set digest from the reviewed replay preview. Required for event replays through routes."`
			ActorKind     string `json:"actor_kind" enum:"user,token"`
			ActorID       string `json:"actor_id" format:"uuid"`
			Operation     string `json:"operation" maxLength:"80"`
			Path          string `json:"path" maxLength:"256" doc:"Exact workspace API path, without /api/v1."`
			RequestBody   string `json:"request_body,omitempty" maxLength:"1048576" doc:"Exact JSON request, preserving field order. Whitespace between JSON tokens is ignored. Omit for an empty body."`
			Budget        int    `json:"budget" minimum:"1" maximum:"5000" doc:"Maximum logical starts. Each replay delivery or test case counts as one."`
		}
	}
	type issued struct {
		Nonce string `json:"nonce"`
	}
	regAtomic(s, http.MethodPost, "/agent-approvals", "approve-agent-action", "Administration", "Approve one exact action for a different principal", sessionPerm(api.RoleAdmin, "workspace:admin"), func(ctx context.Context, in *input) (*Out[issued], error) {
		p := mustPrincipal(ctx)
		b := in.Body
		if p.IsDemo {
			return nil, errForbidden("Approval requires an administrator session.")
		}
		var valid bool
		for _, op := range s.ops {
			if op.ID == b.Operation && approvable(op.ID) && approvedPath(op.Path, b.Path) && p.Allows(op.Perm) {
				valid = true
				break
			}
		}
		if !valid {
			return nil, errInvalid("operation", "Choose a supported operation and its exact path.")
		}
		hash, err := bodyFingerprint([]byte(b.RequestBody))
		if err != nil {
			return nil, errInvalid("request_body", "Provide a JSON request.")
		}
		actorID, parseErr := uuid.Parse(b.ActorID)
		if parseErr != nil {
			return nil, errInvalid("actor_id", "Provide a valid principal ID.")
		}
		b.ActorID = actorID.String()
		target := b.ActorID
		if b.ActorKind == "token" {
			t, err := s.store.GetToken(ctx, p.WorkspaceID, target)
			if err != nil {
				return nil, s.mapStoreErr(err, "The token")
			}
			target = t.UserID
		}
		if target == p.UserID {
			return nil, errForbidden("A different user must approve the action.")
		}
		if _, err = s.store.WorkspaceForUser(ctx, p.WorkspaceID, target); err != nil {
			return nil, s.mapStoreErr(err, "The member")
		}
		if b.Operation == "create-replay" {
			var replay api.ReplayInput
			if json.Unmarshal([]byte(b.RequestBody), &replay) != nil {
				return nil, errInvalid("request_body", "Provide the reviewed replay request.")
			}
			if (replay.Sequence != nil || len(replay.EventIDs) > 0 && (replay.Target == "routes" || (replay.Target == "" && replay.DestinationID == ""))) && b.ReplaySet == "" {
				return nil, errInvalid("replay_set", "Supply the set digest from the replay preview.")
			}
		}
		var clientBinding *string
		if b.Operation == "run-client-request" {
			var input api.ClientRunInput
			if err := json.Unmarshal([]byte(b.RequestBody), &input); err != nil || input.Revision < 1 {
				return nil, errInvalid("request_body", "Supply the reviewed saved request revision.")
			}
			id := strings.Split(b.Path, "/")[3]
			binding, revision, err := s.store.ClientApprovalBinding(ctx, p.WorkspaceID, id, input.Revision)
			if err != nil {
				return nil, s.mapStoreErr(err, "reviewed HTTP client request")
			}
			if b.ClientBinding == "" {
				return nil, errInvalid("client_binding", "Supply the binding from the reviewed HTTP Client snapshot.")
			}
			if revision != b.Revision || b.ClientBinding != digest([]byte(binding)) {
				return nil, errConflict("precondition_failed", "The reviewed HTTP Client binding changed.")
			}
			clientBinding = &b.ClientBinding
		}
		nonce := ids.Token(32)
		tag, err := s.store.DB(ctx).Exec(ctx, `INSERT INTO action_approvals(nonce_hash,workspace_id,approver_id,actor_kind,actor_id,operation,path,body_hash,revision,budget,expires_at,replay_set,client_binding)
 SELECT $1,id,$3,$4,$5,$6,$7,$8,approval_revision,$9,clock_timestamp()+interval '5 minutes',$11,$12 FROM workspaces WHERE id=$2 AND approval_revision=$10 FOR SHARE`, digest([]byte(nonce)), p.WorkspaceID, p.UserID, b.ActorKind, b.ActorID, b.Operation, b.Path, hash, b.Budget, b.Revision, b.ReplaySet, clientBinding)
		if err != nil {
			return nil, s.mapStoreErr(err, "approval")
		}
		if tag.RowsAffected() != 1 {
			return nil, errConflict("precondition_failed", "The reviewed configuration changed.")
		}
		if err := s.audit(ctx, "approval.issue", "principal", b.ActorID, map[string]any{"operation": b.Operation, "path": b.Path, "budget": b.Budget}); err != nil {
			return nil, err
		}
		return out(issued{nonce}), nil
	}, maxBody(2<<20))
}

func bindApproval(r *http.Request, op string) (*approvalUse, *Error) {
	nonce := r.Header.Get(approvalHeader)
	if len(nonce) != 52 || !approvable(op) || r.URL.RawQuery != "" {
		return nil, newError(403, "approval_required", "A matching independent approval is required.")
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	if err != nil || len(b) > 1<<20 {
		return nil, newError(422, "invalid_approval_body", "Approved requests are limited to 1 MiB.")
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	hash, err := bodyFingerprint(b)
	if err != nil {
		return nil, newError(422, "invalid_approval_body", "Provide a JSON request.")
	}
	return &approvalUse{nonce: digest([]byte(nonce)), operation: op, path: strings.TrimPrefix(r.URL.Path, "/api/v1"), bodyHash: hash}, nil
}

// Called in the local mutation transaction, or in a committed transaction
// before starting an operation which can send. A failed mutation restores the nonce.
func (s *Server) consumeApproval(ctx context.Context) error {
	a, _ := ctx.Value(approvalKey{}).(*approvalUse)
	if a == nil {
		return nil
	}
	p := mustPrincipal(ctx)
	db := s.store.DB(ctx)
	var rev int64
	// Serialize with revision changes while allowing foreign-key key-share
	// locks from synchronous starts and audit records.
	if err := db.QueryRow(ctx, `SELECT approval_revision FROM workspaces WHERE id=$1 FOR NO KEY UPDATE`, p.WorkspaceID).Scan(&rev); err != nil {
		return err
	}
	err := db.QueryRow(ctx, `DELETE FROM action_approvals a USING memberships m,users u
 WHERE a.nonce_hash=$1 AND a.workspace_id=$2 AND a.actor_kind=$3 AND a.actor_id=$4 AND a.operation=$5 AND a.path=$6 AND a.body_hash=$7 AND a.revision=$8
 AND a.approver_id<>$9::uuid AND a.expires_at>clock_timestamp() AND m.workspace_id=a.workspace_id AND m.user_id=a.approver_id AND m.role IN ('admin','owner') AND u.id=m.user_id AND u.disabled_at IS NULL
 RETURNING a.budget,a.approver_id,a.revision,a.expires_at,a.replay_set,coalesce(a.client_binding,'')`, a.nonce, p.WorkspaceID, p.Kind, p.ActorID(), a.operation, a.path, a.bodyHash, rev, p.UserID).Scan(&a.budget, &a.approverID, &a.revision, &a.expiresAt, &a.replaySet, &a.clientBinding)
	if errors.Is(err, pgx.ErrNoRows) {
		return errForbidden("The approval is absent, expired, used, or does not match this request and revision.")
	}
	if err != nil {
		return err
	}
	switch a.operation {
	case "create-replay", "send-to-endpoint", "test-auth-profile", "run-test-suite", "run-client-request":
		if err := s.store.RecordExecutionApproval(ctx, p.WorkspaceID, a.nonce, a.approverID, a.revision, a.expiresAt, a.budget); err != nil {
			return err
		}
	}
	if err := s.store.InsertAudit(ctx, db, store.AuditRecord{WorkspaceID: p.WorkspaceID, ActorID: p.ActorID(), ActorType: string(p.Kind), Action: "approval.use", TargetType: "operation", TargetID: a.operation, RequestID: infoFrom(ctx).ID, Detail: map[string]any{"approver_id": a.approverID, "budget": a.budget, "revision": rev}}); err != nil {
		return newError(503, "audit_unavailable", "The required approval audit could not be saved.")
	}
	return nil
}
func approvedDispatchContext(ctx context.Context) context.Context {
	if a, _ := ctx.Value(approvalKey{}).(*approvalUse); a != nil && a.approverID != "" {
		return store.WithExecutionApproval(ctx, a.nonce)
	}
	return ctx
}

func approvalBudget(ctx context.Context) (int, bool) {
	a, ok := ctx.Value(approvalKey{}).(*approvalUse)
	if !ok {
		return 0, false
	}
	return a.budget, true
}

// After nonce consumption, each approved dispatch still belongs to the
// reviewed revision. The last check follows all configuration and credential
// reads, so only a request prepared at that revision can be dispatched.
func (s *Server) checkDispatchAuthority(ctx context.Context) error {
	a, _ := ctx.Value(approvalKey{}).(*approvalUse)

	if recheck, ok := ctx.Value(recheckKey).(func(context.Context) error); ok {
		if err := recheck(ctx); err != nil {
			return err
		}
	}
	if a == nil {
		return nil
	}
	var current int
	err := s.store.DB(ctx).QueryRow(ctx, `SELECT 1 FROM workspaces w
		JOIN memberships m ON m.workspace_id=w.id JOIN users u ON u.id=m.user_id
		WHERE w.id=$1 AND w.approval_revision=$2 AND clock_timestamp()<$3
		AND u.id=$4 AND u.disabled_at IS NULL AND m.role IN ('admin','owner') FOR SHARE OF w,u,m`,
		mustPrincipal(ctx).WorkspaceID, a.revision, a.expiresAt, a.approverID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return errForbidden("The approval expired or its reviewed configuration changed.")
	}
	return s.mapStoreErr(err, "approval")
}
