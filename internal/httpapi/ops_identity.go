package httpapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func normalizeEmail(s string) (string, error) {
	s = strings.TrimSpace(s)
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Address != s || len(s) > 254 || !strings.Contains(s, "@") {
		return "", errInvalid("email", "The email address is not valid.")
	}
	return strings.ToLower(s), nil
}

func (s *Server) workspaceDefaults() store.WorkspaceDefaults {
	return store.WorkspaceDefaults{
		RetentionDays: s.cfg.DefaultRetention, MaxEvents: s.cfg.DefaultMaxEvents, MaxStorageBytes: s.cfg.DefaultMaxStorage,
		MaxBodyBytes: s.cfg.MaxBodyBytes, IngestRatePerSec: s.cfg.DefaultIngestRate,
	}
}

type sessionOut struct {
	SetCookie http.Cookie `header:"Set-Cookie"`
	Body      api.Me
}

func (s *Server) cookie(value string, ttl time.Duration) http.Cookie {
	c := http.Cookie{Name: sessionCookie, Value: value, Path: "/", HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode}
	if value == "" {
		c.MaxAge = -1
	} else {
		c.MaxAge = int(ttl.Seconds())
	}
	return c
}

func (s *Server) startSession(ctx context.Context, userID string, ttl time.Duration) (*sessionOut, error) {
	return s.loginSession(ctx, userID, "", ttl)
}
func (s *Server) loginSession(ctx context.Context, userID, expectedHash string, ttl time.Duration) (*sessionOut, error) {
	secret := ids.Token(32)
	info := infoFrom(ctx)
	challenge, err := s.store.StartLogin(ctx, userID, expectedHash, secret, info.IP, info.UserAgent, ttl)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, newError(401, "invalid_credentials", "Sign in again.")
	}
	if err != nil {
		return nil, s.mapStoreErr(err, "session")
	}
	if challenge != "" {
		e := newError(401, "mfa_challenge_required", "Complete the second sign-in step.")
		e.Challenge = challenge
		return nil, e
	}
	return s.sessionResponse(ctx, userID, secret, ttl)
}
func (s *Server) sessionResponse(ctx context.Context, userID, secret string, ttl time.Duration) (*sessionOut, error) {
	me, err := s.me(ctx, userID)
	if err != nil {
		return nil, err
	}
	return &sessionOut{SetCookie: s.cookie(secret, ttl), Body: *me}, nil
}

func (s *Server) me(ctx context.Context, userID string) (*api.Me, error) {
	u, err := s.store.UserByID(ctx, userID)
	if err != nil {
		return nil, s.mapStoreErr(err, "user")
	}
	ws, err := s.store.WorkspacesForUser(ctx, userID)
	if err != nil {
		return nil, s.mapStoreErr(err, "workspaces")
	}
	return &api.Me{User: u.User, Workspaces: ws}, nil
}

func (s *Server) registerIdentity() {
	s.registerApprovals()
	s.registerMFA()
	s.registerOIDC()
	s.registerReset()
	const setupLockKey = 871263541
	const tagAuth, tagWs = "Authentication", "Workspace"

	reg(s, http.MethodGet, "/instance", "get-instance", tagAuth, "Describe this installation", permPublic,
		func(ctx context.Context, _ *struct{}) (*Out[api.Instance], error) {
			complete, err := store.SetupComplete(ctx, s.store.Pool)
			if err != nil {
				return nil, s.mapStoreErr(err, "instance")
			}
			return out(api.Instance{
				Version: config.Version, OIDCEnabled: s.cfg.OIDC.Issuer != "", SetupRequired: !complete, SingleUser: s.cfg.SingleUser, Registration: s.cfg.Registration,
				Demo: s.cfg.Demo, BaseURL: s.cfg.BaseURL.String(), IngestBaseURL: s.cfg.IngestBaseURL.String(),
				OutboundMode: s.cfg.Outbound.Mode, DestinationVerification: s.cfg.DestinationVerification, MaxBodyBytes: s.cfg.MaxBodyBytes,
			}), nil
		})

	type setupIn struct {
		Body struct {
			SetupToken    string `json:"setup_token" maxLength:"200" doc:"Operator-provided WE_SETUP_TOKEN. wrongendpoint-server init writes it to the private .env file."`
			Email         string `json:"email" maxLength:"254"`
			Name          string `json:"name" maxLength:"100"`
			Password      string `json:"password" minLength:"10" maxLength:"256"`
			WorkspaceName string `json:"workspace_name,omitempty" maxLength:"100"`
		}
	}
	reg(s, http.MethodPost, "/auth/setup", "setup-instance", tagAuth, "Create the first instance administrator", permPublic,
		func(ctx context.Context, in *setupIn) (*sessionOut, error) {
			if !s.loginLimiter.Allow("setup:" + infoFrom(ctx).IP) {
				return nil, newError(http.StatusTooManyRequests, "", "Too many attempts. Wait and try again.")
			}
			if subtle.ConstantTimeCompare([]byte(in.Body.SetupToken), []byte(s.cfg.SetupToken)) != 1 || s.cfg.SetupToken == "" {
				return nil, errForbidden("The setup token is not correct.")
			}
			email, err := normalizeEmail(in.Body.Email)
			if err != nil {
				return nil, err
			}
			if err := auth.ValidatePassword(in.Body.Password); err != nil {
				return nil, errInvalid("password", err.Error())
			}
			hash, err := auth.HashPassword(in.Body.Password)
			if err != nil {
				return nil, s.mapStoreErr(err, "password")
			}
			wsName := strings.TrimSpace(in.Body.WorkspaceName)
			if wsName == "" {
				wsName = "Default"
			}
			var user *api.User
			err = s.store.Tx(ctx, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, setupLockKey); err != nil {
					return err
				}
				complete, err := store.SetupComplete(ctx, tx)
				if err != nil {
					return err
				}
				if complete {
					return errConflict("already_set_up", "This installation is already set up. Sign in instead.")
				}
				if user, err = s.store.CreateUser(ctx, tx, email, strings.TrimSpace(in.Body.Name), hash, true, false); err != nil {
					return err
				}
				ws, err := s.store.CreateWorkspace(ctx, tx, wsName, user.ID, s.workspaceDefaults())
				if err != nil {
					return err
				}
				return s.store.InsertAudit(ctx, tx, store.AuditRecord{WorkspaceID: ws.ID, ActorType: "user", ActorID: user.ID, ActorLabel: email,
					Action: "workspace.create", TargetType: "workspace", TargetID: ws.ID, IP: infoFrom(ctx).IP, RequestID: infoFrom(ctx).ID})
			})
			if err != nil {
				return nil, s.mapStoreErr(err, "account")
			}
			s.log.Info("instance set up", "user_id", user.ID)
			return s.startSession(ctx, user.ID, sessionTTL)
		})

	type registerIn struct {
		Body struct {
			Email           string `json:"email" maxLength:"254"`
			Name            string `json:"name" maxLength:"100"`
			Password        string `json:"password" minLength:"10" maxLength:"256"`
			InvitationToken string `json:"invitation_token,omitempty" maxLength:"200" doc:"Required unless registration is open."`
		}
	}
	reg(s, http.MethodPost, "/auth/register", "register-account", tagAuth, "Create an account", permPublic,
		func(ctx context.Context, in *registerIn) (*sessionOut, error) {
			if !s.loginLimiter.Allow("register:" + infoFrom(ctx).IP) {
				return nil, newError(http.StatusTooManyRequests, "", "Too many attempts. Wait and try again.")
			}
			email, err := normalizeEmail(in.Body.Email)
			if err != nil {
				return nil, err
			}
			if err := auth.ValidatePassword(in.Body.Password); err != nil {
				return nil, errInvalid("password", err.Error())
			}
			invited := in.Body.InvitationToken != ""
			if !invited && s.cfg.Registration != "open" {
				return nil, errForbidden("Registration is by invitation only.")
			}
			if invited && s.cfg.Registration == "closed" && s.cfg.SingleUser {
				return nil, errForbidden("This installation runs in single-user mode.")
			}
			hash, err := auth.HashPassword(in.Body.Password)
			if err != nil {
				return nil, s.mapStoreErr(err, "password")
			}
			var user *api.User
			err = s.store.Tx(ctx, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, setupLockKey); err != nil {
					return err
				}
				complete, err := store.SetupComplete(ctx, tx)
				if err != nil {
					return err
				}
				if !complete {
					return errForbidden("Complete instance setup before registering an account.")
				}
				var inv *store.PendingInvitation
				if invited {
					if inv, err = s.store.InvitationByHash(ctx, tx, ids.Hash(in.Body.InvitationToken), true); err != nil {
						if errors.Is(err, store.ErrNotFound) {
							return errForbidden("The invitation is invalid or has expired.")
						}
						return err
					}
					if !strings.EqualFold(inv.Email, email) {
						return errForbidden("The invitation was issued for a different email address.")
					}
				}
				if user, err = s.store.CreateUser(ctx, tx, email, strings.TrimSpace(in.Body.Name), hash, false, false); err != nil {
					if errors.Is(mapConflict(err), store.ErrConflict) {
						return errConflict("email_taken", "An account with this email address already exists. Sign in instead.")
					}
					return err
				}
				if inv != nil {
					if err := s.store.AddMember(ctx, tx, inv.WorkspaceID, user.ID, inv.Role); err != nil {
						return err
					}
					if err := s.store.MarkInvitationAccepted(ctx, tx, inv.ID); err != nil {
						return err
					}
					return s.store.InsertAudit(ctx, tx, store.AuditRecord{WorkspaceID: inv.WorkspaceID, ActorType: "user", ActorID: user.ID, ActorLabel: email,
						Action: "invitation.accept", TargetType: "invitation", TargetID: inv.ID, Detail: map[string]any{"role": inv.Role}, IP: infoFrom(ctx).IP, RequestID: infoFrom(ctx).ID})
				}
				_, err = s.store.CreateWorkspace(ctx, tx, "Personal", user.ID, s.workspaceDefaults())
				return err
			})
			if err != nil {
				return nil, s.mapStoreErr(err, "account")
			}
			return s.startSession(ctx, user.ID, sessionTTL)
		})

	type loginIn struct {
		Body struct {
			Email    string `json:"email" maxLength:"254"`
			Password string `json:"password" maxLength:"256"`
		}
	}
	reg(s, http.MethodPost, "/auth/login", "log-in", tagAuth, "Sign in", permPublic,
		func(ctx context.Context, in *loginIn) (*sessionOut, error) {
			email := strings.ToLower(strings.TrimSpace(in.Body.Email))
			if !s.loginLimiter.Allow("ip:"+infoFrom(ctx).IP) || !s.loginLimiter.Allow("email:"+email) {
				return nil, newError(http.StatusTooManyRequests, "", "Too many sign-in attempts. Wait and try again.")
			}
			u, err := s.store.UserByEmail(ctx, email)
			hash := ""
			if err == nil && u.DisabledAt == nil && !u.IsDemo {
				hash = u.PasswordHash
			} else if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, s.mapStoreErr(err, "user")
			}
			if !auth.VerifyPassword(hash, in.Body.Password) {
				return nil, newError(http.StatusUnauthorized, "invalid_credentials", "The email address or password is not correct.")
			}
			return s.loginSession(ctx, u.ID, hash, sessionTTL)
		})

	type logoutOut struct {
		SetCookie http.Cookie `header:"Set-Cookie"`
	}
	reg(s, http.MethodPost, "/auth/logout", "log-out", tagAuth, "Sign out", permAccount,
		func(ctx context.Context, _ *struct{}) (*logoutOut, error) {
			p := mustPrincipal(ctx)
			if err := s.store.DeleteSession(ctx, p.UserID, p.SessionID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, s.mapStoreErr(err, "session")
			}
			return &logoutOut{SetCookie: s.cookie("", 0)}, nil
		}, status(http.StatusNoContent))

	reg(s, http.MethodGet, "/auth/me", "get-me", tagAuth, "Get the signed-in user and their workspaces", permAccount,
		func(ctx context.Context, _ *struct{}) (*Out[api.Me], error) {
			me, err := s.me(ctx, mustPrincipal(ctx).UserID)
			if err != nil {
				return nil, err
			}
			return out(*me), nil
		})

	type updateMeIn struct {
		Body struct {
			Name            *string `json:"name,omitempty" maxLength:"100"`
			CurrentPassword string  `json:"current_password,omitempty" maxLength:"256"`
			NewPassword     string  `json:"new_password,omitempty" maxLength:"256" doc:"Changing the password signs out every other session."`
		}
	}
	reg(s, http.MethodPatch, "/auth/me", "update-me", tagAuth, "Update profile or password", permAccount,
		func(ctx context.Context, in *updateMeIn) (*Out[api.Me], error) {
			p := mustPrincipal(ctx)
			if p.IsDemo {
				return nil, errForbidden("Demo accounts cannot be changed.")
			}
			var hash *string
			if in.Body.NewPassword != "" {
				u, err := s.store.UserByID(ctx, p.UserID)
				if err != nil {
					return nil, s.mapStoreErr(err, "user")
				}
				if !s.loginLimiter.Allow("pw:"+p.UserID) || !auth.VerifyPassword(u.PasswordHash, in.Body.CurrentPassword) {
					return nil, errForbidden("The current password is not correct.")
				}
				if err := auth.ValidatePassword(in.Body.NewPassword); err != nil {
					return nil, errInvalid("new_password", err.Error())
				}
				h, err := auth.HashPassword(in.Body.NewPassword)
				if err != nil {
					return nil, s.mapStoreErr(err, "password")
				}
				hash = &h
			}
			if err := s.store.UpdateUser(ctx, p.UserID, in.Body.Name, hash); err != nil {
				return nil, s.mapStoreErr(err, "user")
			}
			if hash != nil {
				if err := s.store.DeleteOtherSessions(ctx, p.UserID, p.SessionID); err != nil {
					return nil, s.mapStoreErr(err, "sessions")
				}
			}
			me, err := s.me(ctx, p.UserID)
			if err != nil {
				return nil, err
			}
			return out(*me), nil
		})

	reg(s, http.MethodGet, "/auth/sessions", "list-sessions", tagAuth, "List active sessions", permAccount,
		func(ctx context.Context, _ *struct{}) (*Out[[]api.Session], error) {
			p := mustPrincipal(ctx)
			list, err := s.store.ListSessions(ctx, p.UserID)
			if err != nil {
				return nil, s.mapStoreErr(err, "sessions")
			}
			for i := range list {
				list[i].Current = list[i].ID == p.SessionID
			}
			return out(list), nil
		})

	reg(s, http.MethodDelete, "/auth/sessions/{id}", "revoke-session", tagAuth, "Revoke a session", permAccount,
		func(ctx context.Context, in *IDIn) (*struct{}, error) {
			return nil, s.mapStoreErr(s.store.DeleteSession(ctx, mustPrincipal(ctx).UserID, in.ID), "The session")
		}, status(http.StatusNoContent))

	if s.cfg.Demo {
		reg(s, http.MethodPost, "/auth/demo", "start-demo", tagAuth, "Start an isolated demo session", permPublic,
			func(ctx context.Context, _ *struct{}) (*sessionOut, error) {
				if !s.demoLimiter.Allow(infoFrom(ctx).IP) {
					return nil, newError(http.StatusTooManyRequests, "", "Too many demo sessions were started from this address. Try again later.")
				}
				userID, err := s.createDemo(ctx)
				if err != nil {
					return nil, s.mapStoreErr(err, "demo")
				}
				return s.startSession(ctx, userID, s.cfg.DemoTTL)
			}, describe("Creates a temporary workspace with synthetic data, strict quotas and forwarding restricted to the built-in sink. Available only on demo installations."))
	}

	type invTokenIn struct {
		Token string `path:"token" maxLength:"200"`
	}
	reg(s, http.MethodGet, "/invitations/{token}", "preview-invitation", tagAuth, "Look up an invitation", permPublic,
		func(ctx context.Context, in *invTokenIn) (*Out[api.InvitationPreview], error) {
			inv, err := s.store.InvitationByHash(ctx, s.store.Pool, ids.Hash(in.Token), false)
			if err != nil {
				return nil, s.mapStoreErr(err, "The invitation")
			}
			return out(api.InvitationPreview{WorkspaceName: inv.WorkspaceName, Email: inv.Email, Role: inv.Role, ExpiresAt: inv.ExpiresAt}), nil
		})

	reg(s, http.MethodPost, "/invitations/{token}/accept", "accept-invitation", tagAuth, "Accept an invitation as the signed-in user", permAccount,
		func(ctx context.Context, in *invTokenIn) (*Out[api.Me], error) {
			p := mustPrincipal(ctx)
			err := s.store.Tx(ctx, func(tx pgx.Tx) error {
				inv, err := s.store.InvitationByHash(ctx, tx, ids.Hash(in.Token), true)
				if err != nil {
					return err
				}
				if !strings.EqualFold(inv.Email, p.Email) {
					return errForbidden("The invitation was issued for a different email address.")
				}
				if err := s.store.AddMember(ctx, tx, inv.WorkspaceID, p.UserID, inv.Role); err != nil {
					return err
				}
				if err := s.store.MarkInvitationAccepted(ctx, tx, inv.ID); err != nil {
					return err
				}
				return s.store.InsertAudit(ctx, tx, store.AuditRecord{WorkspaceID: inv.WorkspaceID, ActorType: "user", ActorID: p.UserID, ActorLabel: p.Email,
					Action: "invitation.accept", TargetType: "invitation", TargetID: inv.ID, Detail: map[string]any{"role": inv.Role}, IP: infoFrom(ctx).IP, RequestID: infoFrom(ctx).ID})
			})
			if err != nil {
				return nil, s.mapStoreErr(err, "The invitation")
			}
			me, err := s.me(ctx, p.UserID)
			if err != nil {
				return nil, err
			}
			return out(*me), nil
		})

	reg(s, http.MethodGet, "/workspaces", "list-workspaces", tagWs, "List the workspaces of the signed-in user", permAccount,
		func(ctx context.Context, _ *struct{}) (*Out[[]api.Workspace], error) {
			list, err := s.store.WorkspacesForUser(ctx, mustPrincipal(ctx).UserID)
			if err != nil {
				return nil, s.mapStoreErr(err, "workspaces")
			}
			return out(list), nil
		})

	type createWsIn struct {
		Body struct {
			Name string `json:"name" minLength:"1" maxLength:"100"`
		}
	}
	reg(s, http.MethodPost, "/workspaces", "create-workspace", tagWs, "Create a workspace", permAccount,
		func(ctx context.Context, in *createWsIn) (*Out[api.Workspace], error) {
			p := mustPrincipal(ctx)
			u, err := s.store.UserByID(ctx, p.UserID)
			if err != nil {
				return nil, s.mapStoreErr(err, "user")
			}
			if p.IsDemo || ((s.cfg.Registration != "open" || u.OIDCProvisioned) && !u.IsInstanceAdmin) {
				return nil, errForbidden("Only an instance administrator can create workspaces on this installation.")
			}
			existing, err := s.store.WorkspacesForUser(ctx, p.UserID)
			if err != nil {
				return nil, s.mapStoreErr(err, "workspaces")
			}
			if len(existing) >= 50 {
				return nil, errLimit("You are a member of the maximum number of workspaces (50).")
			}
			var ws *api.Workspace
			err = s.store.Tx(ctx, func(tx pgx.Tx) error {
				if ws, err = s.store.CreateWorkspace(ctx, tx, strings.TrimSpace(in.Body.Name), p.UserID, s.workspaceDefaults()); err != nil {
					return err
				}
				return s.store.InsertAudit(ctx, tx, store.AuditRecord{WorkspaceID: ws.ID, ActorType: "user", ActorID: p.UserID, ActorLabel: p.Email,
					Action: "workspace.create", TargetType: "workspace", TargetID: ws.ID, IP: infoFrom(ctx).IP, RequestID: infoFrom(ctx).ID})
			})
			if err != nil {
				return nil, s.mapStoreErr(err, "workspace")
			}
			return out(*ws), nil
		}, status(http.StatusCreated))

	regRead(s, http.MethodGet, "/workspace", "get-workspace", tagWs, "Get the current workspace", perm(api.RoleViewer, ""),
		func(ctx context.Context, _ *struct{}) (*Out[api.Workspace], error) {
			p := mustPrincipal(ctx)
			ws, err := s.store.WorkspaceForUser(ctx, p.WorkspaceID, p.UserID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The workspace")
			}
			return out(*ws), nil
		})

	type patchWsIn struct {
		Match
		Body struct {
			Name             *string `json:"name,omitempty" minLength:"1" maxLength:"100"`
			EncryptEvents    *bool   `json:"encrypt_events,omitempty" doc:"Owner session only. Seal headers, query and body of new events; only their paths remain searchable."`
			RequireMFA       *bool   `json:"require_mfa,omitempty" doc:"Only an owner with a verified MFA session can change this setting."`
			RetentionDays    *int    `json:"retention_days,omitempty" minimum:"1" maximum:"3650" doc:"Events older than this are deleted."`
			MaxEvents        *int64  `json:"max_events,omitempty" minimum:"0" doc:"Instance administrators only."`
			MaxStorageBytes  *int64  `json:"max_storage_bytes,omitempty" minimum:"0" doc:"Instance administrators only."`
			MaxBodyBytes     *int    `json:"max_body_bytes,omitempty" minimum:"1024" maximum:"33554432" doc:"Instance administrators only."`
			IngestRatePerSec *int    `json:"ingest_rate_per_sec,omitempty" minimum:"1" maximum:"100000" doc:"Instance administrators only."`
			MaxEndpoints     *int    `json:"max_endpoints,omitempty" minimum:"0" maximum:"100000" doc:"Instance administrators only."`
			MaxDestinations  *int    `json:"max_destinations,omitempty" minimum:"0" maximum:"100000" doc:"Instance administrators only."`
			MaxMocks         *int    `json:"max_mocks,omitempty" minimum:"0" maximum:"100000" doc:"Instance administrators only."`
		}
	}
	regPatch(s, http.MethodPatch, "/workspace", "update-workspace", tagWs, "Update workspace settings", perm(api.RoleAdmin, "workspace:admin"),
		func(ctx context.Context, in *patchWsIn) (*Out[api.Workspace], error) {
			p := mustPrincipal(ctx)
			if p.IsDemo {
				return nil, errForbidden("Demo workspaces have fixed settings.")
			}
			ws, err := s.store.WorkspaceForUser(ctx, p.WorkspaceID, p.UserID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The workspace")
			}
			b := in.Body
			quota := b.MaxEvents != nil || b.MaxStorageBytes != nil || b.MaxBodyBytes != nil || b.IngestRatePerSec != nil ||
				b.MaxEndpoints != nil || b.MaxDestinations != nil || b.MaxMocks != nil
			if quota {
				u, err := s.store.UserByID(ctx, p.UserID)
				if err != nil {
					return nil, s.mapStoreErr(err, "user")
				}
				if !u.IsInstanceAdmin || p.Kind != "user" {
					return nil, errForbidden("Only an instance administrator can change workspace quotas.")
				}
			}
			detail := map[string]any{}
			set := func(name string, apply func()) { apply(); detail[name] = true }
			if b.Name != nil {
				set("name", func() { ws.Name = strings.TrimSpace(*b.Name) })
			}
			if b.EncryptEvents != nil {
				if p.Role != api.RoleOwner || p.Kind != "user" {
					return nil, errForbidden("Only an owner session can change event encryption.")
				}
				set("encrypt_events", func() { ws.EncryptEvents = *b.EncryptEvents })
			}
			if b.RequireMFA != nil {
				if p.Kind != "user" || p.Role != api.RoleOwner || !p.MFAVerified {
					return nil, errForbidden("Only an owner signed in with MFA can change this policy.")
				}
				set("require_mfa", func() { ws.RequireMFA = *b.RequireMFA })
			}
			if b.RetentionDays != nil {
				set("retention_days", func() { ws.RetentionDays = *b.RetentionDays })
			}
			if b.MaxEvents != nil {
				set("max_events", func() { ws.MaxEvents = *b.MaxEvents })
			}
			if b.MaxStorageBytes != nil {
				set("max_storage_bytes", func() { ws.MaxStorageBytes = *b.MaxStorageBytes })
			}
			if b.MaxBodyBytes != nil {
				set("max_body_bytes", func() { ws.MaxBodyBytes = *b.MaxBodyBytes })
			}
			if b.IngestRatePerSec != nil {
				set("ingest_rate_per_sec", func() { ws.IngestRatePerSec = *b.IngestRatePerSec })
			}
			if b.MaxEndpoints != nil {
				set("max_endpoints", func() { ws.MaxEndpoints = *b.MaxEndpoints })
			}
			if b.MaxDestinations != nil {
				set("max_destinations", func() { ws.MaxDestinations = *b.MaxDestinations })
			}
			if b.MaxMocks != nil {
				set("max_mocks", func() { ws.MaxMocks = *b.MaxMocks })
			}
			if err := s.store.PatchWorkspace(ctx, ws, detail); err != nil {
				return nil, s.mapStoreErr(err, "The workspace")
			}
			s.editedConfig(ctx, "workspace:"+ws.ID)
			if err := s.audit(ctx, "workspace.update", "workspace", ws.ID, detail); err != nil {
				return nil, err
			}
			ws, err = s.store.WorkspaceForUser(ctx, p.WorkspaceID, p.UserID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The workspace")
			}
			return out(*ws), nil
		})

	reg(s, http.MethodGet, "/admin/installation-audit", "list-installation-audit", "Administration", "Read installation deletion records", auth.Permission{Account: true, InstanceAdmin: true}, func(ctx context.Context, in *PageIn) (*Out[api.Page[api.InstallationAuditEntry]], error) {
		pg, err := s.store.InstallationAudit(ctx, in.params())
		if err != nil {
			return nil, s.mapStoreErr(err, "installation audit")
		}
		return out(pg), nil
	})
	type deleteWsIn struct {
		Match
		Confirm string `query:"confirm" doc:"Must equal the workspace name."`
	}
	regDelete(s, http.MethodDelete, "/workspace", "delete-workspace", tagWs, "Delete the workspace and all of its data", sessionPerm(api.RoleOwner, "workspace:admin"),
		func(ctx context.Context, in *deleteWsIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			ws, err := s.store.WorkspaceForUser(ctx, p.WorkspaceID, p.UserID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The workspace")
			}
			if in.Confirm != ws.Name {
				return nil, errInvalid("", "Pass confirm=<workspace name> to delete the workspace.")
			}
			if err := s.store.DeleteWorkspace(ctx, ws.ID, p.UserID, infoFrom(ctx).ID); err != nil {
				return nil, s.mapStoreErr(err, "The workspace")
			}
			s.editedConfig(ctx, "workspace:"+ws.ID)
			return nil, nil
		}, status(http.StatusNoContent), describe("This operation is irreversible. It removes endpoints, events, deliveries, mocks and tests."))

	reg(s, http.MethodGet, "/workspace/usage", "get-workspace-usage", tagWs, "Get storage usage and quotas", perm(api.RoleViewer, "workspace:read"),
		func(ctx context.Context, _ *struct{}) (*Out[api.WorkspaceUsage], error) {
			p := mustPrincipal(ctx)
			s.ingest.Usage.Flush(ctx)
			u, err := s.store.WorkspaceUsage(ctx, p.WorkspaceID)
			if err != nil {
				return nil, s.mapStoreErr(err, "usage")
			}
			return out(*u), nil
		})

	reg(s, http.MethodGet, "/workspace/members", "list-members", tagWs, "List members", perm(api.RoleViewer, "workspace:read"),
		func(ctx context.Context, _ *struct{}) (*Out[[]api.Member], error) {
			list, err := s.store.ListMembers(ctx, mustPrincipal(ctx).WorkspaceID)
			if err != nil {
				return nil, s.mapStoreErr(err, "members")
			}
			return out(list), nil
		})

	type memberIn struct {
		UserID string `path:"user_id" format:"uuid"`
	}
	type patchMemberIn struct {
		UserID string `path:"user_id" format:"uuid"`
		Body   struct {
			Role string `json:"role" enum:"owner,admin,member,viewer"`
		}
	}
	changeMember := func(ctx context.Context, targetID, newRole string) error {
		p := mustPrincipal(ctx)
		if p.IsDemo {
			return errForbidden("Demo workspaces have fixed members.")
		}
		return s.store.Tx(ctx, func(tx pgx.Tx) error {
			current, err := s.store.MemberRole(ctx, tx, p.WorkspaceID, targetID)
			if err != nil {
				return err
			}
			self := targetID == p.UserID && p.Kind == "user"
			privileged := func(role string) bool { return role == api.RoleOwner || role == api.RoleAdmin }
			if p.Role != api.RoleOwner && !(self && newRole == "") {
				if privileged(current) || privileged(newRole) {
					return errForbidden("Only an owner can manage owners and administrators.")
				}
			}
			if current == api.RoleOwner && newRole != api.RoleOwner {
				owners, err := s.store.CountOwners(ctx, tx, p.WorkspaceID)
				if err != nil {
					return err
				}
				if owners <= 1 {
					return errConflict("last_owner", "A workspace must keep at least one owner.")
				}
			}
			action := "member.remove"
			detail := map[string]any{"previous_role": current}
			if newRole == "" {
				err = s.store.RemoveMember(ctx, tx, p.WorkspaceID, targetID)
			} else {
				action, detail["role"] = "member.update", newRole
				err = s.store.SetMemberRole(ctx, tx, p.WorkspaceID, targetID, newRole)
			}
			if err != nil {
				return err
			}
			return s.store.InsertAudit(ctx, tx, store.AuditRecord{WorkspaceID: p.WorkspaceID, ActorType: string(p.Kind), ActorID: p.ActorID(), ActorLabel: p.Label(),
				Action: action, TargetType: "user", TargetID: targetID, Detail: detail, IP: infoFrom(ctx).IP, RequestID: infoFrom(ctx).ID})
		})
	}
	reg(s, http.MethodPatch, "/workspace/members/{user_id}", "update-member", tagWs, "Change the role of a member", sessionPerm(api.RoleAdmin, "workspace:admin"),
		func(ctx context.Context, in *patchMemberIn) (*struct{}, error) {
			return nil, s.mapStoreErr(changeMember(ctx, in.UserID, in.Body.Role), "The member")
		}, status(http.StatusNoContent))

	reg(s, http.MethodDelete, "/workspace/members/{user_id}", "remove-member", tagWs, "Remove a member (or leave the workspace)", sessionPerm(api.RoleViewer, "workspace:admin"),
		func(ctx context.Context, in *memberIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if in.UserID != p.UserID && !auth.RoleAtLeast(p.Role, api.RoleAdmin) {
				return nil, errForbidden("Your role does not permit this operation.")
			}
			return nil, s.mapStoreErr(changeMember(ctx, in.UserID, ""), "The member")
		}, status(http.StatusNoContent), describe("Any member can remove themselves. Removing someone else requires the admin role. API tokens created by the removed user stop working."))

	reg(s, http.MethodGet, "/workspace/invitations", "list-invitations", tagWs, "List pending invitations", perm(api.RoleAdmin, "workspace:admin"),
		func(ctx context.Context, _ *struct{}) (*Out[[]api.Invitation], error) {
			list, err := s.store.ListInvitations(ctx, mustPrincipal(ctx).WorkspaceID)
			if err != nil {
				return nil, s.mapStoreErr(err, "invitations")
			}
			return out(list), nil
		})

	type inviteIn struct {
		Body struct {
			Email string `json:"email" maxLength:"254"`
			Role  string `json:"role" enum:"admin,member,viewer"`
		}
	}
	regAtomic(s, http.MethodPost, "/workspace/invitations", "create-invitation", tagWs, "Invite a person to the workspace", sessionPerm(api.RoleAdmin, "workspace:admin"),
		func(ctx context.Context, in *inviteIn) (*Out[api.Invitation], error) {
			p := mustPrincipal(ctx)
			if s.cfg.SingleUser || p.IsDemo {
				return nil, errForbidden("Invitations are disabled on this installation.")
			}
			email, err := normalizeEmail(in.Body.Email)
			if err != nil {
				return nil, err
			}
			if in.Body.Role == api.RoleAdmin && p.Role != api.RoleOwner {
				return nil, errForbidden("Only an owner can invite administrators.")
			}
			pending, err := s.store.ListInvitations(ctx, p.WorkspaceID)
			if err != nil {
				return nil, s.mapStoreErr(err, "invitations")
			}
			if len(pending) >= 100 {
				return nil, errLimit("The workspace has the maximum number of pending invitations (100).")
			}
			secret := ids.Token(24)
			inv, err := s.store.CreateInvitation(ctx, p.WorkspaceID, email, in.Body.Role, ids.Hash(secret), p.UserID, 7*24*time.Hour)
			if err != nil {
				return nil, s.mapStoreErr(err, "invitation")
			}
			inv.Token = secret
			inv.AcceptURL = s.cfg.BaseURL.String() + "/invite/" + secret
			if err := s.audit(ctx, "invitation.create", "invitation", inv.ID, map[string]any{"email": email, "role": in.Body.Role}); err != nil {
				return nil, err
			}
			return out(*inv), nil
		}, status(http.StatusCreated), describe("WrongEndpoint does not send email. Share the returned accept_url with the invitee. The link is valid for 7 days."))

	regAtomic(s, http.MethodDelete, "/workspace/invitations/{id}", "revoke-invitation", tagWs, "Revoke a pending invitation", perm(api.RoleAdmin, "workspace:admin"),
		func(ctx context.Context, in *IDIn) (*struct{}, error) {
			if err := s.store.RevokeInvitation(ctx, mustPrincipal(ctx).WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The invitation")
			}
			if err := s.audit(ctx, "invitation.revoke", "invitation", in.ID, nil); err != nil {
				return nil, err
			}
			return nil, nil
		}, status(http.StatusNoContent))

	const tagTokens = "API tokens"
	visibleTokens := func(p *auth.Principal, list []api.APIToken) []api.APIToken {
		if auth.RoleAtLeast(p.Role, api.RoleAdmin) {
			return list
		}
		own := []api.APIToken{}
		for _, t := range list {
			if t.UserID == p.UserID {
				own = append(own, t)
			}
		}
		return own
	}
	ownToken := func(ctx context.Context, id string) (*api.APIToken, error) {
		p := mustPrincipal(ctx)
		t, err := s.store.GetToken(ctx, p.WorkspaceID, id)
		if err != nil {
			return nil, s.mapStoreErr(err, "The token")
		}
		if t.UserID != p.UserID && !auth.RoleAtLeast(p.Role, api.RoleAdmin) {
			return nil, errNotFound("The token")
		}
		return t, nil
	}
	reg(s, http.MethodGet, "/tokens", "list-tokens", tagTokens, "List API tokens", perm(api.RoleViewer, "workspace:admin"),
		func(ctx context.Context, _ *struct{}) (*Out[[]api.APIToken], error) {
			p := mustPrincipal(ctx)
			list, err := s.store.ListTokens(ctx, p.WorkspaceID)
			if err != nil {
				return nil, s.mapStoreErr(err, "tokens")
			}
			return out(visibleTokens(p, list)), nil
		}, describe("Administrators see every token of the workspace; other members see their own."))

	type createTokenIn struct {
		Body struct {
			Name             string   `json:"name" minLength:"1" maxLength:"100"`
			ApprovalRequired bool     `json:"approval_required,omitempty" doc:"Require independently approved writes across the REST API, CLI, SDK and MCP."`
			Scopes           []string `json:"scopes" minItems:"1" maxItems:"30" doc:"Scopes such as events:read, or * for every scope your role allows."`
			ExpiresInDays    *int     `json:"expires_in_days,omitempty" minimum:"1" maximum:"3650"`
		}
	}
	regAtomic(s, http.MethodPost, "/tokens", "create-token", tagTokens, "Create an API token", sessionPerm(api.RoleViewer, "workspace:admin"),
		func(ctx context.Context, in *createTokenIn) (*Out[api.APIToken], error) {
			p := mustPrincipal(ctx)
			if _, err := s.store.MemberRole(ctx, s.store.DB(ctx), p.WorkspaceID, p.UserID); err != nil {
				return nil, s.mapStoreErr(err, "membership")
			}
			for _, sc := range in.Body.Scopes {
				if !auth.ValidScope(sc) {
					return nil, errInvalid("scopes", "Unknown scope "+sc+".")
				}
			}
			list, err := s.store.ListTokens(ctx, p.WorkspaceID)
			if err != nil {
				return nil, s.mapStoreErr(err, "tokens")
			}
			if len(list) >= 200 {
				return nil, errLimit("The workspace has the maximum number of API tokens (200).")
			}
			var expires *time.Time
			if in.Body.ExpiresInDays != nil {
				t := time.Now().Add(time.Duration(*in.Body.ExpiresInDays) * 24 * time.Hour)
				expires = &t
			}
			secret := ids.APIToken()
			t, err := s.store.CreateToken(ctx, p.WorkspaceID, p.UserID, strings.TrimSpace(in.Body.Name), secret, in.Body.Scopes, expires, in.Body.ApprovalRequired)
			if err != nil {
				return nil, s.mapStoreErr(err, "token")
			}
			t.Secret = secret
			if err := s.audit(ctx, "token.create", "token", t.ID, map[string]any{"name": t.Name, "scopes": t.Scopes}); err != nil {
				return nil, err
			}
			return out(*t), nil
		}, status(http.StatusCreated), describe("The secret is returned only in this response. Only its SHA-256 digest is stored."))

	regAtomic(s, http.MethodDelete, "/tokens/{id}", "revoke-token", tagTokens, "Revoke an API token", perm(api.RoleViewer, "workspace:admin"),
		func(ctx context.Context, in *IDIn) (*struct{}, error) {
			if _, err := ownToken(ctx, in.ID); err != nil {
				return nil, err
			}
			if err := s.store.RevokeToken(ctx, mustPrincipal(ctx).WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The token")
			}
			if err := s.audit(ctx, "token.revoke", "token", in.ID, nil); err != nil {
				return nil, err
			}
			return nil, nil
		}, status(http.StatusNoContent))

	regAtomic(s, http.MethodPost, "/tokens/{id}/rotate", "rotate-token", tagTokens, "Replace the secret of an API token", sessionPerm(api.RoleViewer, "workspace:admin"),
		func(ctx context.Context, in *IDIn) (*Out[api.APIToken], error) {
			p := mustPrincipal(ctx)
			cur, err := ownToken(ctx, in.ID)
			if err != nil {
				return nil, err
			}
			if cur.UserID != p.UserID {
				return nil, errNotFound("The token")
			}
			secret := ids.APIToken()
			t, err := s.store.RotateToken(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, secret)
			if err != nil {
				return nil, s.mapStoreErr(err, "The token")
			}
			t.Secret = secret
			if err := s.audit(ctx, "token.rotate", "token", t.ID, nil); err != nil {
				return nil, err
			}
			return out(*t), nil
		}, describe("The previous secret stops working immediately. Only the user who owns a token can rotate it. Rotation requires a user session."))

	type auditIn struct {
		PageIn
		Action string `query:"action" maxLength:"100" doc:"Filter by action prefix, for example token. or endpoint.delete."`
	}
	reg(s, http.MethodGet, "/audit-log", "list-audit-log", tagWs, "List administrative audit entries", perm(api.RoleAdmin, "workspace:admin"),
		func(ctx context.Context, in *auditIn) (*Out[api.Page[api.AuditEntry]], error) {
			pg, err := s.store.ListAudit(ctx, mustPrincipal(ctx).WorkspaceID, in.Action, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "audit log")
			}
			return out(pg), nil
		})

	const tagProjects = "Projects"
	reg(s, http.MethodGet, "/projects", "list-projects", tagProjects, "List projects", perm(api.RoleViewer, "workspace:read"),
		func(ctx context.Context, _ *struct{}) (*Out[[]api.Project], error) {
			list, err := s.store.ListProjects(ctx, mustPrincipal(ctx).WorkspaceID)
			if err != nil {
				return nil, s.mapStoreErr(err, "projects")
			}
			return out(list), nil
		})

	type projectIn struct {
		Body struct {
			Name        string `json:"name" minLength:"1" maxLength:"100"`
			Description string `json:"description,omitempty" maxLength:"1000"`
		}
	}
	regAtomic(s, http.MethodPost, "/projects", "create-project", tagProjects, "Create a project", perm(api.RoleMember, "workspace:admin"),
		func(ctx context.Context, in *projectIn) (*Out[api.Project], error) {
			p := mustPrincipal(ctx)
			count, err := s.store.CountProjectsForCreate(ctx, p.WorkspaceID)
			if err != nil {
				return nil, s.mapStoreErr(err, "projects")
			}
			if count >= 200 {
				return nil, errLimit("The workspace has the maximum number of projects (200).")
			}
			pr, err := s.store.CreateProject(ctx, p.WorkspaceID, strings.TrimSpace(in.Body.Name), in.Body.Description)
			if err != nil {
				return nil, s.mapStoreErr(err, "A project with this name")
			}
			if err := s.audit(ctx, "project.create", "project", pr.ID, map[string]any{"name": pr.Name}); err != nil {
				return nil, err
			}
			return out(*pr), nil
		}, status(http.StatusCreated))

	regRead(s, http.MethodGet, "/projects/{id}", "get-project", tagProjects, "Get a project", perm(api.RoleViewer, "workspace:read"), func(ctx context.Context, in *IDIn) (*Out[api.Project], error) {
		v, err := s.store.GetProject(ctx, mustPrincipal(ctx).WorkspaceID, in.ID)
		if err != nil {
			return nil, s.mapStoreErr(err, "The project")
		}
		return out(*v), nil
	})
	type patchProjectIn struct {
		EditID
		Body struct {
			Name        *string `json:"name,omitempty" minLength:"1" maxLength:"100"`
			Description *string `json:"description,omitempty" maxLength:"1000"`
		}
	}
	regPatch(s, http.MethodPatch, "/projects/{id}", "update-project", tagProjects, "Update a project", perm(api.RoleMember, "workspace:admin"),
		func(ctx context.Context, in *patchProjectIn) (*Out[api.Project], error) {
			pr, err := s.store.UpdateProject(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.Body.Name, in.Body.Description)
			if err != nil {
				return nil, s.mapStoreErr(err, "The project")
			}
			return out(*pr), nil
		})

	regDelete(s, http.MethodDelete, "/projects/{id}", "delete-project", tagProjects, "Delete a project", perm(api.RoleMember, "workspace:admin"),
		func(ctx context.Context, in *EditID) (*struct{}, error) {
			if err := s.store.DeleteProject(ctx, mustPrincipal(ctx).WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The project")
			}
			if err := s.audit(ctx, "project.delete", "project", in.ID, nil); err != nil {
				return nil, err
			}
			return nil, nil
		}, status(http.StatusNoContent), describe("Resources of the project are kept and become unassigned."))
}

func mapConflict(err error) error {
	if errors.Is(err, store.ErrConflict) {
		return store.ErrConflict
	}
	return err
}

func (s *Server) checkProject(ctx context.Context, ws string, projectID *string) error {
	if projectID == nil || *projectID == "" {
		return nil
	}
	if !ids.Valid(*projectID) {
		return errInvalid("project_id", "project_id is not a valid identifier.")
	}
	ok, err := s.store.ProjectExists(ctx, ws, *projectID)
	if err != nil {
		return s.mapStoreErr(err, "project")
	}
	if !ok {
		return errInvalid("project_id", "The project does not exist in this workspace.")
	}
	return nil
}

func (s *Server) editedConfig(ctx context.Context, key string) {
	afterEdit(ctx, func(context.Context) { s.configChanged(key) })
}

func (s *Server) configChanged(key string) {
	s.ingest.Invalidate(key)
	s.mocks.Invalidate(key)
	s.notifier.ConfigChanged(key)
}
