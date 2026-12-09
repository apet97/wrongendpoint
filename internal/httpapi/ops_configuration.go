package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/configuration"
	"github.com/apet97/wrongendpoint/internal/configuration/gitsync"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/danielgtaylor/huma/v2"
)

type ConfigurationInput struct {
	Document            string `json:"document,omitempty" maxLength:"65536" doc:"A version 1 JSON or YAML document."`
	SourceEnvironmentID string `json:"source_environment_id,omitempty" format:"uuid" doc:"Promote the currently applied version from this environment."`
	SourceVersion       int64  `json:"source_version,omitempty" minimum:"1" doc:"Version to promote or restore. With no source environment, rolls back this environment."`
}

type configurationPlanned struct {
	store.ConfigurationPreview
	Approval string `json:"approval" doc:"Short-lived approval binding for this actor, document and exact plan."`
}

func (s *Server) configurationMAC(ws, env, actor, hash, expiry string) string {
	h := hmac.New(sha256.New, s.cfg.SecretKey)
	h.Write([]byte("wrongendpoint.configuration.plan.v1\x00" + ws + "\x00" + env + "\x00" + actor + "\x00" + hash + "\x00" + expiry))
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Server) checkPortableDocument(doc configuration.Document) error {
	if !doc.CheckLiterals(s.cfg.DataCredentials().ContainsOutputCredential) {
		return errInvalid("document", "The configuration contains installation credential material.")
	}
	return nil
}

func checkConfigurationMocks(ctx context.Context, required, write bool) error {
	p := mustPrincipal(ctx)
	if required && (!p.HasScope("mocks:read") || (write && !p.HasScope("mocks:write"))) {
		return errForbidden("Portable mock configuration requires access to its mock resources.")
	}
	return nil
}

func (s *Server) configurationPlan(ctx context.Context, ws, env string, input ConfigurationInput, write bool) (*store.ConfigurationPlan, error) {
	if err := s.store.CheckConfigurationEnvironment(ctx, ws, env); err != nil {
		return nil, err
	}
	origin := func(raw string) (string, error) {
		u, err := s.outbound.Policy().CheckURL(raw)
		if err != nil {
			return "", err
		}
		return outbound.OriginOf(u.String()), nil
	}
	var document configuration.Document
	var sourceBinding string
	switch {
	case input.Document != "" && input.SourceEnvironmentID == "" && input.SourceVersion == 0:
		if s.cfg.DataCredentials().ContainsOutputCredential(input.Document) {
			return nil, errInvalid("document", "The configuration contains installation credential material.")
		}
		d, err := configuration.Parse(input.Document)
		if err != nil {
			return nil, errInvalid("document", err.Error())
		}
		document = d
	case input.Document == "" && input.SourceVersion > 0 && input.SourceEnvironmentID != env:
		source := env
		if input.SourceEnvironmentID != "" {
			source = input.SourceEnvironmentID
		}
		v, err := s.store.ConfigurationVersion(ctx, ws, source, input.SourceVersion)
		if err != nil {
			return nil, s.mapStoreErr(err, "configuration version")
		}
		document = v.Definition
		if err := checkConfigurationMocks(ctx, len(document.Mocks) > 0, write); err != nil {
			return nil, err
		}
		if err := s.checkPortableDocument(document); err != nil {
			return nil, err
		}
		if source != env {
			current, err := s.store.PlanConfiguration(ctx, ws, source, document, write, origin)
			if err != nil {
				return nil, s.mapConfigurationErr(err)
			}
			if current.Version != v.Version || len(current.Changes) > 0 {
				return nil, newError(409, "source_drift", "The selected source version no longer describes the source environment.")
			}
			sourceBinding = current.Digest
		}
	default:
		return nil, errInvalid("document", "Provide one document, a source environment and version, or a rollback version.")
	}
	if err := checkConfigurationMocks(ctx, len(document.Mocks) > 0, write); err != nil {
		return nil, err
	}
	if err := s.checkPortableDocument(document); err != nil {
		return nil, err
	}
	p, err := s.store.PlanConfiguration(ctx, ws, env, document, write, origin)
	if err != nil {
		return nil, s.mapConfigurationErr(err)
	}
	for _, change := range p.Changes {
		if err := checkConfigurationMocks(ctx, change.Kind == "mock", write); err != nil {
			return nil, err
		}
	}
	p.Digest = configuration.Digest([]any{p.Digest, input.SourceEnvironmentID, input.SourceVersion, sourceBinding})
	return p, nil
}

func (s *Server) mapConfigurationErr(err error) error {
	if errors.Is(err, configuration.ErrDocument) {
		return errInvalid("document", configuration.ErrDocument.Error())
	}
	if errors.Is(err, store.ErrConfigurationReference) {
		return errInvalid("document", "An allocated destination or environment credential reference is missing, ambiguous or denied.")
	}
	return s.mapStoreErr(err, "configuration")
}

func (s *Server) registerConfiguration() {
	const tag = "Configuration"
	admin := perm(api.RoleAdmin, "workspace:admin")
	check := func(ctx context.Context, write bool) error {
		p := mustPrincipal(ctx)
		if p.IsDemo || !p.HasScope("destinations:read") || !p.HasScope("http-client:read") ||
			(write && !p.HasScope("http-client:write")) {
			return errForbidden("Configuration requires access to its destination and HTTP Client resources.")
		}
		return nil
	}
	type planIn struct {
		IDIn
		Body ConfigurationInput
	}
	reg(s, http.MethodPost, "/environments/{id}/configuration/plan", "plan-configuration", tag, "Plan portable configuration changes offline", admin,
		func(ctx context.Context, in *planIn) (*Out[configurationPlanned], error) {
			if err := check(ctx, false); err != nil {
				return nil, err
			}
			p := mustPrincipal(ctx)
			var result configurationPlanned
			err := s.store.ReadConfiguration(ctx, func(c context.Context) error {
				plan, err := s.configurationPlan(c, p.WorkspaceID, in.ID, in.Body, false)
				if err != nil {
					return err
				}
				var now time.Time
				if err := s.store.DB(c).QueryRow(c, "SELECT clock_timestamp()").Scan(&now); err != nil {
					return err
				}
				expires := strconv.FormatInt(now.Add(10*time.Minute).Unix(), 10)
				result = configurationPlanned{plan.ConfigurationPreview, expires + "." + s.configurationMAC(p.WorkspaceID, in.ID, p.ActorID(), plan.Digest, expires)}
				return nil
			})
			if err != nil {
				return nil, s.mapConfigurationErr(err)
			}
			return out(result), nil
		}, func(op *huma.Operation) { op.Metadata["offline"] = true }, maxBody(384<<10))
	type applyIn struct {
		IDIn
		Key  string `header:"Idempotency-Key" required:"true" minLength:"1" maxLength:"200"`
		Body struct {
			ConfigurationInput
			Approval string `json:"approval" maxLength:"96"`
			Digest   string `json:"digest" pattern:"^[0-9a-f]{64}$"`
		}
	}
	reg(s, http.MethodPost, "/environments/{id}/configuration/apply", "apply-configuration", tag, "Apply an approved configuration plan atomically", admin,
		func(ctx context.Context, in *applyIn) (*Out[store.ConfigurationApplied], error) {
			if err := check(ctx, true); err != nil {
				return nil, err
			}
			if strings.TrimSpace(in.Key) == "" {
				return nil, errInvalid("Idempotency-Key", "Provide a retry key.")
			}
			p := mustPrincipal(ctx)
			key, hash := digest([]byte(in.Key)), configuration.Digest(in.Body)
			var result *store.ConfigurationApplied
			err := s.store.Atomic(ctx, func(c context.Context) error {
				if err := s.store.LockConfiguration(c, p.WorkspaceID, in.ID, in.Body.SourceEnvironmentID); err != nil {
					return err
				}
				if recheck, ok := c.Value(recheckKey).(func(context.Context) error); ok {
					if err := recheck(c); err != nil {
						return err
					}
				}
				prior, err := s.store.ConfigurationReceipt(c, p.WorkspaceID, in.ID, p.ActorID(), key, hash)
				if err == nil {
					result = prior
					return nil
				}
				if !errors.Is(err, store.ErrNotFound) {
					return err
				}
				expires, mac, _ := strings.Cut(in.Body.Approval, ".")
				unix, err := strconv.ParseInt(expires, 10, 64)
				if err != nil || !hmac.Equal([]byte(mac), []byte(s.configurationMAC(p.WorkspaceID, in.ID, p.ActorID(), in.Body.Digest, expires))) {
					return errInvalid("approval", "Review a current plan for this actor and environment.")
				}
				var valid bool
				if err := s.store.DB(c).QueryRow(c, `SELECT clock_timestamp()<to_timestamp($1::bigint)`, unix).Scan(&valid); err != nil {
					return err
				}
				if !valid {
					return newError(409, "plan_expired", "The plan approval has expired.")
				}
				if p.ApprovalRequired {
					if _, ok := approvalBudget(c); !ok {
						return errForbidden("This actor requires independent approval.")
					}
				}
				if err := s.consumeApproval(c); err != nil {
					return err
				}
				plan, err := s.configurationPlan(c, p.WorkspaceID, in.ID, in.Body.ConfigurationInput, true)
				if err != nil {
					return err
				}
				if plan.Digest != in.Body.Digest {
					return newError(409, "stale_plan", "Configuration or its dependencies changed. Review a fresh plan.")
				}
				if err := s.store.DB(c).QueryRow(c, `SELECT clock_timestamp()<to_timestamp($1::bigint)`, unix).Scan(&valid); err != nil {
					return err
				}
				if !valid {
					return newError(409, "plan_expired", "The plan approval expired before apply.")
				}
				if recheck, ok := c.Value(recheckKey).(func(context.Context) error); ok {
					if err := recheck(c); err != nil {
						return err
					}
				}
				source := in.Body.SourceEnvironmentID
				if source == "" && in.Body.SourceVersion > 0 {
					source = in.ID
				}
				applied, err := s.store.ApplyConfiguration(c, plan, source, in.Body.SourceVersion, p.ActorID(), key, hash)
				if err != nil {
					return err
				}
				if applied.Changed {
					if err := s.audit(c, "configuration.apply", "environment", in.ID, map[string]any{"version": applied.Version, "plan_digest": plan.Digest}); err != nil {
						return err
					}
				}
				result = &applied
				return nil
			})
			if err != nil {
				return nil, s.mapConfigurationErr(err)
			}
			return out(*result), nil
		}, maxBody(384<<10))
	type historyIn struct {
		IDIn
		Before int64 `query:"before" minimum:"1"`
	}
	reg(s, http.MethodGet, "/environments/{id}/configuration/history", "list-configuration-versions", tag, "List retained portable configuration versions", admin,
		func(ctx context.Context, in *historyIn) (*Out[[]store.ConfigurationVersion], error) {
			if err := check(ctx, false); err != nil {
				return nil, err
			}
			h, err := s.store.ConfigurationHistory(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.Before)
			if err != nil {
				return nil, s.mapConfigurationErr(err)
			}
			for _, version := range h {
				if err := checkConfigurationMocks(ctx, len(version.Definition.Mocks) > 0, false); err != nil {
					return nil, err
				}
				if err := s.checkPortableDocument(version.Definition); err != nil {
					return nil, err
				}
			}
			return out(h), nil
		})
}

func (s *Server) registerConfigurationGit() {
	type gitIn struct {
		Body struct {
			Repository string `json:"repository" maxLength:"2048"`
			Ref        string `json:"ref" maxLength:"160"`
			Commit     string `json:"commit" pattern:"^[a-f0-9]{40}$"`
			Path       string `json:"path" maxLength:"241"`
		}
	}
	reg(s, http.MethodPost, "/configuration/git", "read-git-configuration", "Configuration", "Read portable configuration at a pinned Git commit",
		perm(api.RoleAdmin, "workspace:admin"),
		func(ctx context.Context, in *gitIn) (*Out[configuration.Document], error) {
			p := mustPrincipal(ctx)
			b := in.Body
			repositories := s.cfg.GitRepositories[p.WorkspaceID]
			if p.IsDemo || !p.HasScope("destinations:read") || !p.HasScope("http-client:read") ||
				!slices.Contains(repositories, b.Repository) {
				return nil, errForbidden("This repository is unavailable to the workspace.")
			}
			release, err := s.store.HoldConfigurationGit(ctx)
			if err != nil {
				return nil, s.mapStoreErr(err, "configuration Git fetch")
			}
			defer release()
			err = s.atomic(ctx, func(c context.Context) error {
				if err := s.store.ReserveConfigurationGit(c, p.WorkspaceID); err != nil {
					return err
				}
				return s.audit(c, "configuration.git_read", "workspace", p.WorkspaceID, map[string]any{"commit": b.Commit})
			})
			if err != nil {
				return nil, s.mapStoreErr(err, "configuration Git read")
			}
			if recheck, ok := ctx.Value(recheckKey).(func(context.Context) error); ok {
				if err := recheck(ctx); err != nil {
					return nil, err
				}
			}
			doc, err := gitsync.RemoteGit(ctx, s.outbound, repositories, b.Repository, b.Ref, b.Commit, b.Path)
			if err != nil {
				return nil, errInvalid("repository", "The approved Git ref did not yield the pinned portable document.")
			}
			if err := checkConfigurationMocks(ctx, len(doc.Mocks) > 0, false); err != nil {
				return nil, err
			}
			if err := s.checkPortableDocument(doc); err != nil {
				return nil, err
			}
			return out(doc), nil
		}, maxBody(16<<10))
}
