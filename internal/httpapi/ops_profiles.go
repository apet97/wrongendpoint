package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

type ProfileBinding struct {
	Action         string `json:"action,omitempty" enum:"destination.test,http_client.run,proxy.forward"`
	Name           string `json:"name" minLength:"1" maxLength:"100"`
	EnvironmentID  string `json:"environment_id" format:"uuid"`
	SecretID       string `json:"secret_id" format:"uuid"`
	SecretRevision int64  `json:"secret_revision" minimum:"1"`
	Origin         string `json:"origin" minLength:"1" maxLength:"2048"`
}

func (s *Server) profileInput(b ProfileBinding) (store.AuthProfile, error) {
	u, err := s.outbound.Policy().CheckURL(b.Origin)
	if err != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery {
		return store.AuthProfile{}, errInvalid("origin", "Enter a permitted HTTP or HTTPS origin without a path or query.")
	}
	return store.AuthProfile{Name: strings.TrimSpace(b.Name), EnvironmentID: b.EnvironmentID, SecretID: b.SecretID,
		SecretRevision: b.SecretRevision, Origin: outbound.OriginOf(u.String()), Action: b.Action}, nil
}

func profileAuth(a *api.DestinationAuth) error {
	if _, err := validateAuth(a); err != nil {
		return err
	}
	if a.Type == "none" {
		return errInvalid("auth", "Choose a credential type.")
	}
	return nil
}

func (s *Server) registerProfiles() {
	const tag = "Environments and auth profiles"
	admin := perm(api.RoleAdmin, "workspace:admin")
	reg(s, http.MethodGet, "/environments", "list-environments", tag, "List environments", admin, func(ctx context.Context, _ *struct{}) (*Out[[]store.Environment], error) {
		rows, err := s.store.ListEnvironments(ctx, mustPrincipal(ctx).WorkspaceID)
		return out(rows), s.mapStoreErr(err, "environments")
	})
	type environmentIn struct {
		Body struct {
			Name string `json:"name" minLength:"1" maxLength:"100"`
		}
	}
	regAtomic(s, http.MethodPost, "/environments", "create-environment", tag, "Create an environment", admin, func(ctx context.Context, in *environmentIn) (*Out[store.Environment], error) {
		row, err := s.store.CreateEnvironment(ctx, mustPrincipal(ctx).WorkspaceID, strings.TrimSpace(in.Body.Name))
		if err != nil {
			return nil, s.mapStoreErr(err, "environment")
		}
		if err := s.audit(ctx, "environment.create", "environment", row.ID, nil); err != nil {
			return nil, err
		}
		return out(*row), nil
	}, status(http.StatusCreated))
	reg(s, http.MethodGet, "/environment-secrets", "list-environment-secrets", tag, "List credential references", admin, func(ctx context.Context, _ *struct{}) (*Out[[]store.EnvironmentSecret], error) {
		rows, err := s.store.ListEnvironmentSecrets(ctx, mustPrincipal(ctx).WorkspaceID)
		return out(rows), s.mapStoreErr(err, "environment secrets")
	})
	type clientEnvIn struct {
		IDIn
		Body struct {
			Revision  int64          `json:"revision" minimum:"1"`
			Variables map[string]any `json:"variables"`
		}
	}
	regAtomic(s, http.MethodPut, "/environments/{id}/client-variables", "set-client-environment-variables", tag, "Save non-secret HTTP Client variables", admin,
		func(ctx context.Context, in *clientEnvIn) (*Out[store.Environment], error) {
			if len(in.Body.Variables) > 100 {
				return nil, errInvalid("variables", "Provide at most 100 variables.")
			}
			if _, err := schema.EncodeFormat("json", in.Body.Variables); err != nil {
				return nil, errInvalid("variables", err.Error())
			}
			for name := range in.Body.Variables {
				if len(name) == 0 || len(name) > 128 || delivery.IsSensitiveHeader(name) {
					return nil, errInvalid("variables", "Use bounded variable names and store credentials as secret references.")
				}
			}
			e, err := s.store.UpdateClientEnvironment(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.Body.Revision, in.Body.Variables)
			if err != nil {
				return nil, s.mapStoreErr(err, "environment variables revision")
			}
			if err := s.audit(ctx, "environment.client_variables_save", "environment", e.ID, map[string]any{"revision": e.ClientVariablesRevision}); err != nil {
				return nil, err
			}
			return out(*e), nil
		})
	type secretIn struct {
		Body struct {
			EnvironmentID string              `json:"environment_id" format:"uuid"`
			Name          string              `json:"name" minLength:"1" maxLength:"100"`
			Auth          api.DestinationAuth `json:"auth"`
		}
	}
	regAtomic(s, http.MethodPost, "/environment-secrets", "create-environment-secret", tag, "Create a credential reference", admin, func(ctx context.Context, in *secretIn) (*Out[store.EnvironmentSecret], error) {
		if err := profileAuth(&in.Body.Auth); err != nil {
			return nil, err
		}
		row, err := s.store.CreateEnvironmentSecret(ctx, mustPrincipal(ctx).WorkspaceID, in.Body.EnvironmentID, strings.TrimSpace(in.Body.Name), in.Body.Auth)
		if err != nil {
			return nil, s.mapStoreErr(err, "environment secret")
		}
		if err := s.audit(ctx, "environment_secret.create", "environment_secret", row.ID, nil); err != nil {
			return nil, err
		}
		return out(*row), nil
	}, status(http.StatusCreated))
	type rotateSecretIn struct {
		IDIn
		Body struct {
			Revision int64               `json:"revision" minimum:"1"`
			Auth     api.DestinationAuth `json:"auth"`
		}
	}
	regAtomic(s, http.MethodPost, "/environment-secrets/{id}/rotate", "rotate-environment-secret", tag, "Replace the credential and invalidate prior profile references", admin, func(ctx context.Context, in *rotateSecretIn) (*Out[store.EnvironmentSecret], error) {
		if err := profileAuth(&in.Body.Auth); err != nil {
			return nil, err
		}
		row, err := s.store.RotateEnvironmentSecret(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.Body.Revision, in.Body.Auth)
		if err != nil {
			return nil, s.mapStoreErr(err, "current environment secret revision")
		}
		if err := s.audit(ctx, "environment_secret.rotate", "environment_secret", row.ID, map[string]any{"revision": row.Revision}); err != nil {
			return nil, err
		}
		return out(*row), nil
	})
	type revisionIn struct {
		IDIn
		Body struct {
			Revision int64 `json:"revision" minimum:"1"`
		}
	}
	regAtomic(s, http.MethodPost, "/environment-secrets/{id}/revoke", "revoke-environment-secret", tag, "Revoke a credential reference", admin, func(ctx context.Context, in *revisionIn) (*Out[store.EnvironmentSecret], error) {
		row, err := s.store.RevokeEnvironmentSecret(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.Body.Revision)
		if err != nil {
			return nil, s.mapStoreErr(err, "current environment secret revision")
		}
		if err := s.audit(ctx, "environment_secret.revoke", "environment_secret", row.ID, nil); err != nil {
			return nil, err
		}
		return out(*row), nil
	})
	reg(s, http.MethodGet, "/auth-profiles", "list-auth-profiles", tag, "List auth profiles", admin, func(ctx context.Context, _ *struct{}) (*Out[[]store.AuthProfile], error) {
		rows, err := s.store.ListAuthProfiles(ctx, mustPrincipal(ctx).WorkspaceID)
		return out(rows), s.mapStoreErr(err, "auth profiles")
	})
	type profileIn struct{ Body ProfileBinding }
	regAtomic(s, http.MethodPost, "/auth-profiles", "create-auth-profile", tag, "Create an auth profile", admin, func(ctx context.Context, in *profileIn) (*Out[store.AuthProfile], error) {
		p, err := s.profileInput(in.Body)
		if err != nil {
			return nil, err
		}
		row, err := s.store.CreateAuthProfile(ctx, mustPrincipal(ctx).WorkspaceID, p)
		if err != nil {
			return nil, s.mapStoreErr(err, "auth profile or credential reference")
		}
		if err := s.audit(ctx, "auth_profile.create", "auth_profile", row.ID, nil); err != nil {
			return nil, err
		}
		return out(*row), nil
	}, status(http.StatusCreated))
	type updateProfileIn struct {
		IDIn
		Body struct {
			ProfileBinding
			Revision int64 `json:"revision" minimum:"1"`
		}
	}
	regAtomic(s, http.MethodPatch, "/auth-profiles/{id}", "update-auth-profile", tag, "Update an auth profile", admin, func(ctx context.Context, in *updateProfileIn) (*Out[store.AuthProfile], error) {
		p, err := s.profileInput(in.Body.ProfileBinding)
		if err != nil {
			return nil, err
		}
		p.ID, p.Revision = in.ID, in.Body.Revision
		row, err := s.store.UpdateAuthProfile(ctx, mustPrincipal(ctx).WorkspaceID, p)
		if err != nil {
			return nil, s.mapStoreErr(err, "auth profile or credential reference")
		}
		if err := s.audit(ctx, "auth_profile.update", "auth_profile", row.ID, map[string]any{"revision": row.Revision}); err != nil {
			return nil, err
		}
		return out(*row), nil
	})
	regAtomic(s, http.MethodPost, "/auth-profiles/{id}/revoke", "revoke-auth-profile", tag, "Revoke an auth profile", admin, func(ctx context.Context, in *revisionIn) (*Out[store.AuthProfile], error) {
		row, err := s.store.RevokeAuthProfile(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.Body.Revision)
		if err != nil {
			return nil, s.mapStoreErr(err, "current auth profile revision")
		}
		if err := s.audit(ctx, "auth_profile.revoke", "auth_profile", row.ID, nil); err != nil {
			return nil, err
		}
		return out(*row), nil
	})
	type testProfileIn struct {
		IDIn
		Key  string `header:"Idempotency-Key" required:"true" minLength:"16" maxLength:"200"`
		Body struct {
			Revision      int64  `json:"revision" minimum:"1"`
			DestinationID string `json:"destination_id" format:"uuid"`
		}
	}
	reg(s, http.MethodPost, "/auth-profiles/{id}/test-destination", "test-auth-profile", tag, "Test a verified destination with an auth profile", perm(api.RoleMember, "auth-profiles:use"),
		func(ctx context.Context, in *testProfileIn) (*Out[store.EffectOperation], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("destinations:write") {
				return nil, errForbidden("Destination test permission is required.")
			}
			binding, err := json.Marshal(in.Body)
			if err != nil {
				return nil, err
			}
			hash := sha256.Sum256(append([]byte("profile-test/"+in.ID+"\x00"), binding...))
			start := store.StartIdentity{WorkspaceID: p.WorkspaceID, Actor: string(p.Kind) + ":" + p.ActorID(), Key: hex.EncodeToString(ids.Hash(in.Key)), RequestHash: hash[:]}
			op, err := s.store.GetProfileEffect(ctx, start)
			if err != nil {
				return nil, s.mapStoreErr(err, "profile test")
			}
			if op != nil && op.Outcome != "pending" {
				return out(*op), nil
			}
			d, err := s.store.GetDestination(ctx, p.WorkspaceID, in.Body.DestinationID, true)
			if err != nil {
				return nil, s.mapStoreErr(err, "destination")
			}
			if op == nil {
				if _, bound := approvalBudget(ctx); p.ApprovalRequired && !bound {
					return nil, newError(http.StatusForbidden, "approval_required", "A matching independent approval is required.")
				}
				err = s.atomic(ctx, func(ctx context.Context) error {
					if _, err := s.store.AuthProfileForDispatch(ctx, p.WorkspaceID, in.ID, in.Body.Revision, d, originOf(d.URL)); err != nil {
						return err
					}
					var created bool
					op, created, err = s.store.CreateProfileEffect(ctx, start, d, in.ID, in.Body.Revision)
					if err != nil || !created {
						return err
					}
					return s.audit(ctx, "auth_profile.test", "destination", d.ID, map[string]any{"profile_id": in.ID, "effect_id": op.ID,
						"revision": in.Body.Revision, "destination_revision": d.DispatchVersion})
				})
				if err != nil {
					return nil, err
				}
			}
			if recheck, ok := ctx.Value(recheckKey).(func(context.Context) error); ok {
				if err := recheck(ctx); err != nil {
					return nil, err
				}
			}
			worker := ids.New()
			claim, err := s.store.ClaimProfileEffect(ctx, p.WorkspaceID, start.Actor, op.ID, d, in.ID, in.Body.Revision, worker)
			if err != nil {
				return nil, s.mapStoreErr(err, "current profile binding")
			}
			if claim == nil {
				current, err := s.store.GetProfileEffect(ctx, start)
				if err != nil || current == nil {
					return nil, s.mapStoreErr(err, "profile test")
				}
				return out(*current), nil
			}
			result, err := delivery.ExecuteProfileEffect(ctx, s.store, s.outbound, claim, worker)
			if errors.Is(err, delivery.ErrEffectSettlement) {
				return nil, newError(http.StatusServiceUnavailable, "", "The effect settlement could not be confirmed. Retry with the same key.")
			}
			if err != nil {
				return nil, s.mapStoreErr(err, "current profile binding")
			}
			return out(result), nil
		})
	regAtomic(s, http.MethodGet, "/effects/{id}/diagnostic", "diagnose-auth-profile-effect", tag, "Read a protected profile test result",
		perm(api.RoleAdmin, "receiver-results:reveal"), func(ctx context.Context, in *IDIn) (*Out[store.EffectDiagnostic], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("destinations:read") {
				return nil, errForbidden("Destination read permission is required.")
			}
			result, err := s.store.ProfileEffectDiagnostic(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "profile test diagnostic")
			}
			if err = s.audit(ctx, "auth_profile.receiver_diagnose", "effect", in.ID, nil); err != nil {
				return nil, err
			}
			return out(*result), nil
		}, describe("Returns the last profile test HTTP status and classification after committing a disclosure audit. Evidence expires after 24 hours."))
	reg(s, http.MethodGet, "/effects/{id}", "get-receiver-operation", tag, "Read a synchronous receiver operation",
		perm(api.RoleAdmin, "effects:reconcile"), func(ctx context.Context, in *IDIn) (*Out[api.ReceiverOperation], error) {
			op, err := s.store.SynchronousOperation(ctx, mustPrincipal(ctx).WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "receiver operation")
			}
			return out(*op), nil
		}, describe("Returns the operation and transmission identifiers for independent reconciliation."))
	reg(s, http.MethodGet, "/effects/held", "list-held-receiver-operations", tag, "List held synchronous receiver operations",
		perm(api.RoleAdmin, "effects:reconcile"), func(ctx context.Context, in *PageIn) (*Out[api.Page[api.ReceiverOperation]], error) {
			ops, err := s.store.HeldSynchronousOperations(ctx, mustPrincipal(ctx).WorkspaceID, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "receiver operations")
			}
			return out(ops), nil
		}, describe("Find reconciliation identifiers for destination tests, saved destination tests, and alert firings when the initiating response is unavailable."))
	type reconcileIn struct {
		IDIn
		Body struct {
			Evidence string `json:"evidence" maxLength:"16384" doc:"Signed JSON receipt envelope with base64 payload and signature."`
		}
	}
	regAtomic(s, http.MethodPost, "/effects/{id}/reconcile", "reconcile-effect", tag, "Resolve a held effect with independent receiver evidence", perm(api.RoleAdmin, "effects:reconcile"),
		func(ctx context.Context, in *reconcileIn) (*Out[store.EffectOperation], error) {
			p := mustPrincipal(ctx)
			if err := s.store.RequireEffect(ctx, p.WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "effect")
			}
			var r store.EffectReceipt
			err := db.VerifySignedDocument([]byte(in.Body.Evidence), s.cfg.EffectReceiptKey, &r)
			if err != nil || r.WorkspaceID != p.WorkspaceID || r.EffectID != in.ID || !ids.Valid(r.TransmissionID) ||
				!ids.Valid(r.Generation) || (r.Action != "destination.test" && r.Action != "delivery.upgrade" && r.Action != "alert.send" && r.Action != "proxy.forward" && r.Action != "proxy.mirror") {
				return nil, errInvalid("evidence", "An independent receipt for this exact effect is required.")
			}
			result, err := s.store.ReconcileProfileEffect(ctx, r)
			if err != nil {
				return nil, s.mapStoreErr(err, "held effect")
			}
			if err := s.audit(ctx, "effect.reconcile", "effect", r.EffectID, map[string]any{"transmission_id": r.TransmissionID, "decision": r.Disposition}); err != nil {
				return nil, err
			}
			return out(*result), nil
		}, describe("Settle an effect or a held upgrade delivery using `applied` or `no_effect`, or authorize one retry with `authorize_retry` and a signed deduplication binding. The receiver deduplicates the original and retry by the server-issued effect ID. Repeat the original operation with the same idempotency key to consume a retry authorization."))

}
