package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/ingest"
	"github.com/apet97/wrongendpoint/internal/netutil"
	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (s *Server) finishEndpoint(e *api.Endpoint) *api.Endpoint {
	e.URL = s.cfg.IngestBaseURL.String() + "/in/" + e.Token
	if e.ResponseHeaders == nil {
		e.ResponseHeaders = map[string]string{}
	}
	if e.Verification.Provider == "" {
		e.Verification.Provider = signature.None
	}
	return e
}

func validateEndpoint(e *api.Endpoint) error {
	var rangeErr error
	e.IPAllowlist, rangeErr = netutil.NormalizeCIDRs(e.IPAllowlist)
	if rangeErr != nil {
		return errInvalid("ip_allowlist", rangeErr.Error())
	}
	if strings.TrimSpace(e.Name) == "" {
		return errInvalid("name", "The name must not be empty.")
	}
	if len(e.ResponseHeaders) > 30 {
		return errInvalid("response_headers", "At most 30 response headers are allowed.")
	}
	for name, value := range e.ResponseHeaders {
		if !ingest.ResponseHeaderAllowed(name) {
			return errInvalid("response_headers", "The response header "+name+" cannot be configured.")
		}
		if len(value) > 2048 || strings.ContainsAny(value, "\r\n\x00") {
			return errInvalid("response_headers", "The value of response header "+name+" is not valid.")
		}
	}
	if err := e.Verification.Validate(); err != nil {
		return errInvalid("verification", err.Error())
	}
	if e.RequestSchema != nil {
		if _, err := schema.Compile(e.RequestSchema); err != nil {
			return errInvalid("request_schema", err.Error())
		}
	}
	for _, p := range e.Redaction.Patterns {
		if !redact.ValidPattern(p) {
			return errInvalid("redaction.patterns", "Unknown redaction pattern "+p+". Use email, credit_card or bearer_token.")
		}
	}
	return nil
}

func decodeBody(body, encoding string) ([]byte, error) {
	if encoding == "base64" {
		b, err := base64.StdEncoding.DecodeString(body)
		if err != nil {
			return nil, errInvalid("body", "The body is not valid base64.")
		}
		return b, nil
	}
	return []byte(body), nil
}

const displayLimit = 1 << 20

func displayBody(body []byte, redacted bool) api.EventBody {
	out := api.EventBody{Size: len(body), Redacted: redacted}
	b := body
	if len(b) > displayLimit {
		b = b[:displayLimit]
		out.Truncated = true
		for i := 0; i < 3 && len(b) > 0 && !utf8.Valid(b); i++ {
			b = b[:len(b)-1]
		}
	}
	if utf8.Valid(b) && !strings.ContainsRune(string(b), 0) {
		out.Encoding, out.Data = "utf8", string(b)
	} else {
		out.Encoding, out.Data = "base64", base64.StdEncoding.EncodeToString(b)
	}
	return out
}

func (s *Server) registerEndpoints() {
	const tag = "Endpoints"
	read, write := perm(api.RoleViewer, "endpoints:read"), perm(api.RoleMember, "endpoints:write")

	type listIn struct {
		PageIn
		ProjectID       string `query:"project_id" format:"uuid"`
		IncludeArchived bool   `query:"include_archived"`
	}
	reg(s, http.MethodGet, "/endpoints", "list-endpoints", tag, "List webhook endpoints", read,
		func(ctx context.Context, in *listIn) (*Out[api.Page[api.Endpoint]], error) {
			pg, err := s.store.ListEndpoints(ctx, mustPrincipal(ctx).WorkspaceID, storeEndpointFilter(in.ProjectID, in.IncludeArchived), in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "endpoints")
			}
			for i := range pg.Items {
				s.finishEndpoint(&pg.Items[i])
			}
			return out(pg), nil
		})

	type createIn struct {
		DryRun
		Body api.EndpointInput
	}
	regMutation(s, http.MethodPost, "/endpoints", "create-endpoint", tag, "Create a webhook endpoint", write,
		func(ctx context.Context, in *createIn) (*Out[api.Endpoint], error) {
			p := mustPrincipal(ctx)
			b := in.Body
			ws, err := s.store.WorkspaceForUser(ctx, p.WorkspaceID, p.UserID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The workspace")
			}
			n, err := s.store.CountEndpoints(ctx, p.WorkspaceID)
			if err != nil {
				return nil, s.mapStoreErr(err, "endpoints")
			}
			if n >= ws.MaxEndpoints {
				return nil, errLimit("The workspace has reached its limit of endpoints. Archive or delete an endpoint first.")
			}
			if err := s.checkProject(ctx, p.WorkspaceID, b.ProjectID); err != nil {
				return nil, err
			}
			if b.IPAllowlist != nil && !auth.RoleAtLeast(p.Role, api.RoleAdmin) {
				return nil, errForbidden("Only a workspace administrator can set the endpoint IP allowlist.")
			}
			e := &api.Endpoint{
				IPAllowlist: b.IPAllowlist, ProjectID: b.ProjectID, Name: strings.TrimSpace(b.Name), Description: b.Description,
				ResponseStatus: b.ResponseStatus, ResponseHeaders: b.ResponseHeaders, ResponseBody: b.ResponseBody,
				ResponseDelayMs: b.ResponseDelayMs, RejectInvalid: b.RejectInvalid, RequestSchema: b.RequestSchema,
				RetentionDays: b.RetentionDays, MaxBodyBytes: b.MaxBodyBytes, RateLimitPerSec: b.RateLimitPerSec,
				Verification: signature.Policy{Provider: signature.None},
			}
			if b.LifetimeSeconds != nil {
				expires := time.Now().Add(time.Duration(*b.LifetimeSeconds) * time.Second)
				e.ExpiresAt = &expires
			}
			if e.ResponseStatus == 0 {
				e.ResponseStatus = http.StatusOK
			}
			if b.Verification != nil {
				e.Verification = *b.Verification
			}
			if b.Redaction != nil {
				e.Redaction = *b.Redaction
			}
			if b.Secret != "" {
				if err := signature.ValidateVerificationKey(e.Verification.Provider, b.Secret); err != nil {
					return nil, errInvalid("secret", err.Error())
				}
			}
			if err := validateEndpoint(e); err != nil {
				return nil, err
			}
			if in.ValidateOnly {
				return nil, nil
			}
			e.Token = ids.Token(16)
			var created *api.Endpoint
			err = s.store.Tx(ctx, func(tx pgx.Tx) error {
				userID := p.UserID
				if created, err = s.store.CreateEndpoint(ctx, tx, p.WorkspaceID, userID, e); err != nil {
					return err
				}
				if b.Secret != "" {
					useClass := b.SecretUseClass
					if useClass == "" {
						useClass = "verification_only"
					}
					if _, err := s.store.AddEndpointSecret(ctx, tx, p.WorkspaceID, created.ID, "initial", b.Secret, useClass, nil); err != nil {
						return err
					}
					created.SecretCount = 1
				}
				return nil
			})
			if err != nil {
				return nil, s.mapStoreErr(err, "endpoint")
			}
			if err := s.audit(ctx, "endpoint.create", "endpoint", created.ID, map[string]any{"name": created.Name}); err != nil {
				return nil, err
			}
			return out(*s.finishEndpoint(created)), nil
		}, status(http.StatusCreated), idempotent())

	regRead(s, http.MethodGet, "/endpoints/{id}", "get-endpoint", tag, "Get a webhook endpoint", read,
		func(ctx context.Context, in *IDIn) (*Out[api.Endpoint], error) {
			e, err := s.store.GetEndpoint(ctx, mustPrincipal(ctx).WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The endpoint")
			}
			return out(*s.finishEndpoint(e)), nil
		})

	type patchIn struct {
		DryRun
		EditID
		Body api.EndpointPatch
	}
	regMutation(s, http.MethodPatch, "/endpoints/{id}", "update-endpoint", tag, "Update a webhook endpoint", write,
		func(ctx context.Context, in *patchIn) (*Out[api.Endpoint], error) {
			p := mustPrincipal(ctx)
			e, err := s.store.GetEndpoint(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The endpoint")
			}
			b := in.Body
			changed := []string{}
			mark := func(name string) { changed = append(changed, name) }
			if b.Name != nil {
				e.Name = strings.TrimSpace(*b.Name)
				mark("name")
			}
			if b.Description != nil {
				e.Description = *b.Description
			}
			if b.ProjectID != nil {
				if *b.ProjectID == "" {
					e.ProjectID = nil
				} else {
					if err := s.checkProject(ctx, p.WorkspaceID, b.ProjectID); err != nil {
						return nil, err
					}
					e.ProjectID = b.ProjectID
				}
			}
			if b.ResponseStatus != nil {
				e.ResponseStatus = *b.ResponseStatus
				mark("response")
			}
			if b.ResponseHeaders != nil {
				e.ResponseHeaders = *b.ResponseHeaders
				mark("response")
			}
			if b.ResponseBody != nil {
				e.ResponseBody = *b.ResponseBody
				mark("response")
			}
			if b.ResponseDelayMs != nil {
				e.ResponseDelayMs = *b.ResponseDelayMs
				mark("response")
			}
			if b.Verification != nil {
				e.Verification = *b.Verification
				mark("verification")
			}
			if b.IPAllowlist != nil {
				if !auth.RoleAtLeast(p.Role, api.RoleAdmin) {
					return nil, errForbidden("Only a workspace administrator can set the endpoint IP allowlist.")
				}
				e.IPAllowlist = *b.IPAllowlist
				mark("ip_allowlist")
			}
			if b.RejectInvalid != nil {
				e.RejectInvalid = *b.RejectInvalid
				mark("reject_invalid")
			}
			if b.RequestSchema != nil {
				if off, isBool := b.RequestSchema.(bool); isBool && !off {
					e.RequestSchema = nil
				} else {
					e.RequestSchema = b.RequestSchema
				}
				mark("request_schema")
			}
			if b.Redaction != nil {
				e.Redaction = *b.Redaction
				mark("redaction")
			}
			clearable := func(v *int) *int {
				if v != nil && *v == 0 {
					return nil
				}
				return v
			}
			if b.RetentionDays != nil {
				e.RetentionDays = clearable(b.RetentionDays)
				mark("retention_days")
			}
			if b.MaxBodyBytes != nil {
				if *b.MaxBodyBytes != 0 && *b.MaxBodyBytes < 1024 {
					return nil, errInvalid("max_body_bytes", "max_body_bytes must be 0 or at least 1024.")
				}
				e.MaxBodyBytes = clearable(b.MaxBodyBytes)
			}
			if b.RateLimitPerSec != nil {
				e.RateLimitPerSec = clearable(b.RateLimitPerSec)
			}
			if b.Paused != nil {
				e.Paused = *b.Paused
				mark("paused")
			}
			if b.Archived != nil {
				if *b.Archived && e.ArchivedAt == nil {
					now := time.Now()
					e.ArchivedAt = &now
				} else if !*b.Archived {
					e.ArchivedAt = nil
				}
				mark("archived")
			}
			if err := validateEndpoint(e); err != nil {
				return nil, err
			}
			if in.ValidateOnly {
				return nil, nil
			}
			updated, err := s.store.UpdateEndpoint(ctx, p.WorkspaceID, e, b)
			if err != nil {
				return nil, s.mapStoreErr(err, "The endpoint")
			}
			s.editedConfig(ctx, "endpoint:"+e.ID)
			if err := s.audit(ctx, "endpoint.update", "endpoint", e.ID, map[string]any{"changed": changed}); err != nil {
				return nil, err
			}
			return out(*s.finishEndpoint(updated)), nil
		})

	regDelete(s, http.MethodDelete, "/endpoints/{id}", "delete-endpoint", tag, "Delete a webhook endpoint and its events", perm(api.RoleAdmin, "endpoints:write"),
		func(ctx context.Context, in *EditID) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := s.store.DeleteEndpoint(ctx, p.WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The endpoint")
			}
			s.editedConfig(ctx, "endpoint:"+in.ID)
			afterEdit(ctx, func(ctx context.Context) { s.ingest.Usage.Resync(ctx, p.WorkspaceID) })
			if err := s.audit(ctx, "endpoint.delete", "endpoint", in.ID, nil); err != nil {
				return nil, err
			}
			return nil, nil
		}, status(http.StatusNoContent), describe("Irreversible. Events, routes and deliveries of the endpoint are removed, including deliveries that are still pending. Archive the endpoint instead to keep its history."))

	regAtomic(s, http.MethodPost, "/endpoints/{id}/rotate-url", "rotate-endpoint-url", tag, "Replace the ingest URL of an endpoint", write,
		func(ctx context.Context, in *IDIn) (*Out[api.Endpoint], error) {
			e, err := s.store.RotateEndpointToken(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, ids.Token(16))
			if err != nil {
				return nil, s.mapStoreErr(err, "The endpoint")
			}
			s.editedConfig(ctx, "endpoint:"+in.ID)
			if err := s.audit(ctx, "endpoint.rotate_url", "endpoint", in.ID, nil); err != nil {
				return nil, err
			}
			return out(*s.finishEndpoint(e)), nil
		}, describe("The previous URL stops accepting requests immediately."))

	reg(s, http.MethodGet, "/endpoints/{id}/secrets", "list-endpoint-secrets", tag, "List signing secrets (metadata only)", read,
		func(ctx context.Context, in *IDIn) (*Out[[]api.EndpointSecret], error) {
			p := mustPrincipal(ctx)
			if _, err := s.store.GetEndpoint(ctx, p.WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The endpoint")
			}
			list, err := s.store.ListEndpointSecrets(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "secrets")
			}
			return out(list), nil
		})

	type addSecretIn struct {
		IDIn
		Body struct {
			Secret              string `json:"secret" minLength:"1" maxLength:"1024" doc:"Signing secret as issued by the provider. Stored encrypted; never returned."`
			Label               string `json:"label,omitempty" maxLength:"100"`
			UseClass            string `json:"use_class,omitempty" enum:"test_signing,verification_only"`
			ExpireOthersInHours *int   `json:"expire_others_in_hours,omitempty" minimum:"0" maximum:"8760" doc:"Rotation: expire older keys of the same purpose after this many hours. 0 expires them immediately."`
		}
	}
	regAtomic(s, http.MethodPost, "/endpoints/{id}/secrets", "add-endpoint-secret", tag, "Add a signing secret", write,
		func(ctx context.Context, in *addSecretIn) (*Out[api.EndpointSecret], error) {
			p := mustPrincipal(ctx)
			e, err := s.store.GetEndpoint(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The endpoint")
			}
			if err := signature.ValidateVerificationKey(e.Verification.Provider, in.Body.Secret); err != nil {
				return nil, errInvalid("secret", err.Error())
			}
			if e.Verification.Provider == signature.StandardWebhooks {
				if _, err := signature.Sign(e.Verification, in.Body.Secret, signature.SignInput{MessageID: "probe"}); err != nil {
					return nil, errInvalid("secret", "Standard Webhooks secrets must be base64, usually with a whsec_ prefix.")
				}
			}
			useClass := in.Body.UseClass
			if useClass == "" {
				useClass = "verification_only"
			}
			var sec *api.EndpointSecret
			err = s.store.Tx(ctx, func(tx pgx.Tx) error {
				sec, err = s.store.RotateEndpointSecret(ctx, tx, p.WorkspaceID, in.ID, in.Body.Label, in.Body.Secret, useClass, in.Body.ExpireOthersInHours)
				return err
			})
			if err != nil {
				return nil, s.mapStoreErr(err, "The secret")
			}
			s.editedConfig(ctx, "endpoint:"+in.ID)
			if err := s.audit(ctx, "endpoint.secret.add", "endpoint", in.ID, map[string]any{"secret_id": sec.ID, "use_class": useClass, "rotation": in.Body.ExpireOthersInHours != nil}); err != nil {
				return nil, err
			}
			return out(*sec), nil
		}, status(http.StatusCreated), describe("Up to five secrets can verify requests during rotation. At the limit, use zero hours of overlap to retire all earlier keys atomically."))

	type delSecretIn struct {
		IDIn
		SecretID string `path:"secret_id" format:"uuid"`
	}
	regAtomic(s, http.MethodDelete, "/endpoints/{id}/secrets/{secret_id}", "delete-endpoint-secret", tag, "Remove a signing secret", write,
		func(ctx context.Context, in *delSecretIn) (*struct{}, error) {
			if err := s.store.DeleteEndpointSecret(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.SecretID); err != nil {
				return nil, s.mapStoreErr(err, "The secret")
			}
			s.editedConfig(ctx, "endpoint:"+in.ID)
			if err := s.audit(ctx, "endpoint.secret.remove", "endpoint", in.ID, map[string]any{"secret_id": in.SecretID}); err != nil {
				return nil, err
			}
			return nil, nil
		}, status(http.StatusNoContent))

	type sendIn struct {
		IDIn
		Body api.SendInput
	}
	reg(s, http.MethodPost, "/endpoints/{id}/send", "send-to-endpoint", tag, "Submit a request to an endpoint", perm(api.RoleMember, "events:write"),
		func(ctx context.Context, in *sendIn) (*Out[api.SendResult], error) {
			p := mustPrincipal(ctx)
			e, err := s.store.GetEndpoint(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The endpoint")
			}
			req, err := s.buildSend(ctx, p.WorkspaceID, e, in.Body, "api")
			if err != nil {
				return nil, err
			}
			_, bound := approvalBudget(ctx)
			if p.ApprovalRequired && !bound {
				return nil, newError(http.StatusForbidden, "approval_required", "A matching independent approval is required.")
			}
			start, named := ctx.Value(replayStartKey{}).(store.StartIdentity)
			var result api.SendResult
			capture := func(c context.Context) error {
				var generation string
				if named {
					gen, existing, err := s.store.BeginIdempotent(c, start)
					if err != nil {
						return err
					}
					if existing != nil {
						if !bytes.Equal(start.RequestHash, existing.RequestHash) {
							return store.ErrEffectKeyConflict
						}
						return store.ErrStartInProgress
					}
					generation = gen
				}
				var check func() error
				if bound || named {
					req.AfterCommit = func(f func()) { afterEdit(c, func(context.Context) { f() }) }
					check = func() error { return s.checkDispatchAuthority(c) }
				}
				res, err := s.ingest.CaptureAuthorized(c, e.Token, req, check)
				if err != nil {
					return err
				}
				if res.ErrorCode != "" {
					return captureRefusal(res.Status, res.ErrorCode, res.RetryAfter)
				}
				result = api.SendResult{EventID: res.EventID, ResponseStatus: res.Status, VerificationStatus: res.Verification,
					SchemaStatus: res.SchemaStatus, Accepted: res.Accepted, RouteCount: res.RouteCount}
				if named {
					cached, err := json.Marshal(result)
					if err != nil {
						return err
					}
					return s.store.FinishCaptureStart(c, start, generation, res.EventID, cached)
				}
				return nil
			}
			if named || bound {
				err = s.atomic(ctx, capture)
			} else {
				err = capture(ctx)
			}
			if err != nil {
				return nil, err
			}
			return out(result), nil
		}, maxBody(48<<20), idempotent(), describe("Runs the complete ingest pipeline in-process: verification, schema validation, routing and durable storage. The optional signing block attaches a provider signature so that verification can be tested end to end."), func(op *huma.Operation) {
			problem := map[string]*huma.MediaType{
				"application/problem+json": {Schema: &huma.Schema{Ref: "#/components/schemas/Error"}},
			}
			op.Responses = map[string]*huma.Response{
				"default": {Description: "Error", Content: problem},
				"429": {
					Description: "Request rate or gateway admission capacity exceeded. Gateway capacity uses code gateway_capacity.",
					Content:     problem,
					Headers: map[string]*huma.Header{
						"Retry-After": {Description: "Seconds to wait before retrying the request.", Schema: &huma.Schema{Type: "integer"}},
					},
				},
			}
		})
}
