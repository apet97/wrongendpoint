package httpapi

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	wauth "github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/secrets"
	"github.com/apet97/wrongendpoint/internal/signature"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func (s *Server) requireVerified() bool { return s.cfg.DestinationVerification == "required" }

func validateBreaker(b *api.CircuitBreaker) error {
	if b != nil && ((b.ConsecutiveFailures == 0) != (b.CooldownSeconds == 0)) {
		return errInvalid("circuit_breaker", "Set both values to positive numbers, or both to zero to disable.")
	}
	return nil
}

func validateAuth(a *api.DestinationAuth) (hint string, err error) {
	if a == nil {
		return "", nil
	}
	switch a.Type {
	case "", "none":
		a.Type = "none"
		return "", nil
	case "bearer":
		if a.Token == "" || !rules.ValidHeaderValue(a.Token) {
			return "", errInvalid("auth.token", "A bearer token is required.")
		}
		return "Bearer " + secrets.Hint(a.Token), nil
	case "basic":
		if a.Username == "" || strings.Contains(a.Username, ":") {
			return "", errInvalid("auth.username", "A user name without a colon is required.")
		}
		return "Basic " + a.Username, nil
	case "header":
		canon := http.CanonicalHeaderKey(a.Header)
		if !rules.ValidHeaderName(a.Header) || outbound.IsHopHeader(canon) || strings.HasPrefix(canon, "X-Wrongendpoint-") {
			return "", errInvalid("auth.header", "The header name is not valid.")
		}
		if a.Value == "" || !rules.ValidHeaderValue(a.Value) {
			return "", errInvalid("auth.value", "A header value is required.")
		}
		return canon + ": " + secrets.Hint(a.Value), nil
	case "hmac":
		if _, err := signature.Sign(signature.Policy{Provider: signature.StandardWebhooks}, a.Secret, signature.SignInput{MessageID: "probe"}); err != nil {
			return "", errInvalid("auth.secret", "The signing secret must be a Standard Webhooks secret (whsec_<base64>).")
		}
		return "Standard Webhooks signature " + secrets.Hint(a.Secret), nil
	}
	return "", errInvalid("auth.type", "Unknown authentication type.")
}

func (s *Server) checkDestinationURL(ctx context.Context, raw string) error {
	if _, err := s.outbound.Policy().CheckURL(raw); err != nil {
		return newError(http.StatusUnprocessableEntity, "destination_not_allowed", err.Error())
	}
	if err := s.outbound.Resolve(ctx, raw); err != nil && outbound.IsBlocked(err) {
		return newError(http.StatusUnprocessableEntity, "destination_not_allowed", err.Error())
	}
	return nil
}

// Classify the prepared request before dispatch. The receiver can echo any
// credential through its status, headers, body, or transport diagnostics.
func (s *Server) protectedDestinationTest(rawURL string, headers [][2]string, auth *api.DestinationAuth) bool {
	return auth.Type != "none" || maskURL(rawURL) != rawURL || s.store.ProtectedDispatch(rawURL, headers)
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

func (s *Server) invalidateRoutesOf(ctx context.Context, ws, destinationID string) {
	endpoints, err := s.store.RouteEndpointIDs(ctx, ws, destinationID)
	if err != nil {
		s.editedConfig(ctx, "workspace:"+ws)
		return
	}
	for _, id := range endpoints {
		s.editedConfig(ctx, "endpoint:"+id)
	}
}

func (s *Server) renderPreview(ctx context.Context, ws string, ev *store.EventRow, t *rules.Transform, ov *store.RequestOverride, bodyOv []byte, dest *api.Destination) (*api.RequestPreview, error) {
	cfg, err := s.store.CapturedTestRedaction(ctx, ws, ev.ID)
	if err != nil {
		return nil, err
	}
	return s.renderProjectedPreview(ctx, ev, t, ov, bodyOv, dest, cfg)
}

func (s *Server) renderProjectedPreview(ctx context.Context, ev *store.EventRow, t *rules.Transform, ov *store.RequestOverride, bodyOv []byte, dest *api.Destination, cfg api.Redaction) (*api.RequestPreview, error) {
	if ov != nil {
		ev = delivery.ProjectRequest(ev, ov, bodyOv, cfg)
	}
	if t != nil && t.Mapping != nil && !mustPrincipal(ctx).HasScope("routes:read") {
		return nil, errForbidden("Previewing a mapping profile requires routes:read.")
	}
	req, err := delivery.BuildRequestWithMapping(ctx, s.store, ev, t, nil, nil, dest.URL, false)
	if err != nil {
		return nil, err
	}
	// Construct display headers from the public authentication description.
	// Preview never opens or signs with the destination credential.
	header := func(name string) string { v, _ := ev.Input().Header(name); return v }
	_, display, err := delivery.Finalize(req, delivery.DeliveryIdentity{EventID: "(source event)", DeliveryID: "(assigned when sent)", Attempt: 1, Hops: delivery.Hops(header)}, nil, time.Time{})
	if err != nil {
		return nil, err
	}
	set := func(name, value string) {
		for i := range display {
			if strings.EqualFold(display[i].Name, name) {
				display[i].Value = value
				return
			}
		}
		display = append(display, api.Header{Name: name, Value: value})
	}
	switch dest.AuthType {
	case "bearer":
		set("Authorization", "Bearer "+deliveryMask)
	case "basic":
		set("Authorization", "Basic "+deliveryMask)
	case "header":
		name, _, ok := strings.Cut(dest.AuthHint, ": ")
		if !ok || !rules.ValidHeaderName(name) {
			return nil, errInvalid("destination", "The authentication header cannot be previewed.")
		}
		set(name, deliveryMask)
	case "hmac":
		for _, name := range []string{"webhook-id", "webhook-timestamp", "webhook-signature"} {
			set(name, "(computed when sent)")
		}
	}
	preview := &api.RequestPreview{Method: req.Method, URL: req.URL, Headers: display, BodyModified: req.BodyModified}
	if ov != nil && ov.HasBody {
		preview.BodyModified = true
	}
	maskPreview(preview, req.Body, cfg)
	return preview, nil
}

func (s *Server) registerRouting() {
	const tag = "Destinations"
	read, write := perm(api.RoleViewer, "destinations:read"), perm(api.RoleMember, "destinations:write")

	type listIn struct {
		PageIn
		FieldSet
		ProjectID       string `query:"project_id" format:"uuid"`
		IncludeArchived bool   `query:"include_archived"`
	}
	regFieldList(s, http.MethodGet, "/destinations", "list-destinations", tag, "List destinations", read,
		func(ctx context.Context, in *listIn) (*Out[api.Page[api.Destination]], error) {
			pg, err := s.store.ListDestinations(ctx, mustPrincipal(ctx).WorkspaceID,
				store.DestinationFilter{ProjectID: in.ProjectID, IncludeArchived: in.IncludeArchived}, s.requireVerified(), in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "destinations")
			}
			return out(pg), nil
		})

	type createIn struct {
		DryRun
		Body api.DestinationInput
	}
	regMutation(s, http.MethodPost, "/destinations", "create-destination", tag, "Create a destination", write,
		func(ctx context.Context, in *createIn) (*Out[api.Destination], error) {
			p := mustPrincipal(ctx)
			b := in.Body
			ws, err := s.store.WorkspaceForUser(ctx, p.WorkspaceID, p.UserID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The workspace")
			}
			n, err := s.store.CountDestinations(ctx, p.WorkspaceID)
			if err != nil {
				return nil, s.mapStoreErr(err, "destinations")
			}
			if n >= ws.MaxDestinations {
				return nil, errLimit("The workspace has reached its limit of destinations.")
			}
			if err := s.checkProject(ctx, p.WorkspaceID, b.ProjectID); err != nil {
				return nil, err
			}
			if err := in.validateDestination(ctx, s, b.URL); err != nil {
				return nil, err
			}
			if err := validateBreaker(b.CircuitBreaker); err != nil {
				return nil, err
			}
			policy, err := delivery.NormalizePolicy(b.RetryPolicy, delivery.DefaultRetryPolicy())
			if err != nil {
				return nil, errInvalid("retry_policy", err.Error())
			}
			hint, err := validateAuth(b.Auth)
			if err != nil {
				return nil, err
			}
			d := &api.Destination{ProjectID: b.ProjectID, Name: strings.TrimSpace(b.Name), Description: b.Description, URL: b.URL,
				AuthType: "none", AuthHint: hint, TimeoutMs: b.TimeoutMs, MaxConcurrency: b.MaxConcurrency,
				RateLimitPerSec: b.RateLimitPerSec, RetryPolicy: policy, CircuitBreaker: b.CircuitBreaker}
			if b.Auth != nil {
				d.AuthType = b.Auth.Type
			}
			if d.TimeoutMs == 0 {
				d.TimeoutMs = 15000
			}
			if d.MaxConcurrency == 0 {
				d.MaxConcurrency = 5
			}
			method := ""
			if !s.requireVerified() {
				method = "not_required"
			}
			if in.ValidateOnly {
				return nil, in.checkURL(s, d.URL)
			}
			d.VerificationCode = "we-verify-" + ids.Token(16)
			id, err := s.store.CreateDestination(ctx, p.WorkspaceID, d, b.Auth, !s.requireVerified(), method)
			if err != nil {
				return nil, s.mapStoreErr(err, "destination")
			}
			created, err := s.store.GetDestination(ctx, p.WorkspaceID, id, s.requireVerified())
			if err != nil {
				return nil, s.mapStoreErr(err, "The destination")
			}
			if err := s.audit(ctx, "destination.create", "destination", id, map[string]any{"name": d.Name, "host": hostOf(d.URL)}); err != nil {
				return nil, err
			}
			return out(*created), nil
		}, status(http.StatusCreated), idempotent(), describe("The URL must satisfy the outbound network policy of the installation. Credentials are stored encrypted and are never returned."))

	regRead(s, http.MethodGet, "/destinations/{id}", "get-destination", tag, "Get a destination with its health", read,
		func(ctx context.Context, in *IDIn) (*Out[api.Destination], error) {
			d, err := s.store.GetDestination(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, s.requireVerified())
			if err != nil {
				return nil, s.mapStoreErr(err, "The destination")
			}
			return out(*d), nil
		})

	type patchIn struct {
		DryRun
		EditID
		Body api.DestinationPatch
	}
	regMutation(s, http.MethodPatch, "/destinations/{id}", "update-destination", tag, "Update, pause, resume or archive a destination", write,
		func(ctx context.Context, in *patchIn) (*Out[api.Destination], error) {
			p := mustPrincipal(ctx)
			d, err := s.store.GetDestination(ctx, p.WorkspaceID, in.ID, s.requireVerified())
			if err != nil {
				return nil, s.mapStoreErr(err, "The destination")
			}
			b := in.Body
			changed := []string{}
			if b.Name != nil {
				d.Name = strings.TrimSpace(*b.Name)
			}
			if b.Description != nil {
				d.Description = *b.Description
			}
			if b.ProjectID != nil {
				if *b.ProjectID == "" {
					d.ProjectID = nil
				} else {
					if err := s.checkProject(ctx, p.WorkspaceID, b.ProjectID); err != nil {
						return nil, err
					}
					d.ProjectID = b.ProjectID
				}
			}
			oldHost := hostOf(d.URL)
			keptAuth := false
			if b.URL != nil && *b.URL != d.URL {
				if err := in.validateDestination(ctx, s, *b.URL); err != nil {
					return nil, err
				}
				if originOf(*b.URL) != originOf(d.URL) && b.Auth == nil {
					if !b.KeepAuth {
						return nil, newError(http.StatusUnprocessableEntity, "auth_required_for_new_origin",
							"The new URL is on a different origin. Send auth for the new origin, {\"type\": \"none\"} to clear the credentials, or keep_auth (administrator only) to keep them.")
					}
					if !wauth.RoleAtLeast(p.Role, api.RoleAdmin) {
						return nil, errForbidden("Only an administrator can keep the stored credentials for a new origin.")
					}
					keptAuth = true
					changed = append(changed, "keep_auth")
				}
				if s.requireVerified() && hostOf(*b.URL) != hostOf(d.URL) {
					d.VerifiedAt, d.VerificationMethod = nil, ""
				}
				d.URL = *b.URL
				changed = append(changed, "url")
			}
			if b.TimeoutMs != nil {
				d.TimeoutMs = *b.TimeoutMs
			}
			if err := validateBreaker(b.CircuitBreaker); err != nil {
				return nil, err
			}
			if b.CircuitBreaker != nil {
				d.CircuitBreaker = b.CircuitBreaker
			}
			if b.MaxConcurrency != nil {
				d.MaxConcurrency = *b.MaxConcurrency
			}
			if b.RateLimitPerSec != nil {
				d.RateLimitPerSec = *b.RateLimitPerSec
			}
			if b.RetryPolicy != nil {
				policy, err := delivery.NormalizePolicy(b.RetryPolicy, d.RetryPolicy)
				if err != nil {
					return nil, errInvalid("retry_policy", err.Error())
				}
				d.RetryPolicy = policy
				changed = append(changed, "retry_policy")
			}
			if b.Paused != nil && *b.Paused != d.Paused {
				d.Paused = *b.Paused
				changed = append(changed, "paused")
			}
			cancelled := int64(0)
			if b.Archived != nil {
				if *b.Archived && d.ArchivedAt == nil {
					now := time.Now()
					d.ArchivedAt = &now
					changed = append(changed, "archived")
				} else if !*b.Archived && d.ArchivedAt != nil {
					d.ArchivedAt = nil
					changed = append(changed, "unarchived")
				}
			}
			if b.Auth != nil {
				hint, err := validateAuth(b.Auth)
				if err != nil {
					return nil, err
				}
				d.AuthType, d.AuthHint = b.Auth.Type, hint
				changed = append(changed, "auth")
			}
			if in.ValidateOnly {
				return nil, in.checkURL(s, d.URL)
			}
			if err := s.store.UpdateDestination(ctx, p.WorkspaceID, d, b, s.requireVerified() && oldHost != hostOf(d.URL)); err != nil {
				return nil, s.mapStoreErr(err, "The destination")
			}
			if d.ArchivedAt != nil {
				if cancelled, err = s.store.CancelPendingForDestination(ctx, p.WorkspaceID, d.ID, "the destination was archived"); err != nil {
					return nil, s.mapStoreErr(err, "deliveries")
				}
			}
			s.invalidateRoutesOf(ctx, p.WorkspaceID, d.ID)
			if b.Paused != nil && !*b.Paused {
				afterEdit(ctx, func(context.Context) { s.notifier.JobsQueued() })
			}
			details := map[string]any{"changed": changed, "cancelled_deliveries": cancelled}
			if keptAuth {
				details["kept_auth_old_host"], details["kept_auth_new_host"] = oldHost, hostOf(d.URL)
			}
			if err := s.audit(ctx, "destination.update", "destination", d.ID, details); err != nil {
				return nil, err
			}
			updated, err := s.store.GetDestination(ctx, p.WorkspaceID, d.ID, s.requireVerified())
			if err != nil {
				return nil, s.mapStoreErr(err, "The destination")
			}
			return out(*updated), nil
		}, describe("Pausing keeps deliveries queued until the destination is resumed. Archiving cancels queued deliveries and removes the destination from routing."))

	regDelete(s, http.MethodDelete, "/destinations/{id}", "delete-destination", tag, "Delete a destination and its delivery history", perm(api.RoleAdmin, "destinations:write"),
		func(ctx context.Context, in *EditID) (*struct{}, error) {
			p := mustPrincipal(ctx)
			s.invalidateRoutesOf(ctx, p.WorkspaceID, in.ID)
			if err := s.store.DeleteDestination(ctx, p.WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The destination")
			}
			if err := s.audit(ctx, "destination.delete", "destination", in.ID, nil); err != nil {
				return nil, err
			}
			return nil, nil
		}, status(http.StatusNoContent))

	reg(s, http.MethodPost, "/destinations/{id}/verify", "verify-destination", tag, "Verify ownership of a destination", perm(api.RoleMember, "destinations:verify"),
		func(ctx context.Context, in *IDIn) (*Out[api.DestinationVerification], error) {
			p := mustPrincipal(ctx)
			d, err := s.store.GetDestination(ctx, p.WorkspaceID, in.ID, s.requireVerified())
			if err != nil {
				return nil, s.mapStoreErr(err, "The destination")
			}
			if endpoint := s.cfg.SelfReturnEndpoint(d.URL); endpoint != "" {
				if !wauth.RoleAtLeast(p.Role, api.RoleAdmin) || !p.HasScope("routes:write") || !p.HasScope("endpoints:read") {
					return nil, errForbidden("Local enrollment requires an administrator with route write and endpoint read access.")
				}
				err := s.atomic(ctx, func(ctx context.Context) error {
					if err := s.store.EnrollReturnDestination(ctx, p.WorkspaceID, d); err != nil {
						return s.mapStoreErr(err, "local endpoint binding")
					}
					return s.audit(ctx, "destination.verify", "destination", d.ID, map[string]any{"method": "local_enrollment", "endpoint_id": endpoint})
				})
				if err != nil {
					return nil, err
				}
				s.invalidateRoutesOf(ctx, p.WorkspaceID, d.ID)
				return out(api.DestinationVerification{Verified: true, Method: "local_enrollment", Detail: "Enrolled this workspace endpoint for authenticated route returns."}), nil
			}
			if err := s.audit(ctx, "destination.verify", "destination", d.ID, nil); err != nil {
				return nil, err
			}
			res, err := s.verifyOwnership(ctx, p.WorkspaceID, d)
			if err != nil {
				return nil, s.mapStoreErr(err, "destination verification")
			}
			if res.Verified {
				ok, err := s.store.MarkDestinationVerified(ctx, p.WorkspaceID, d.ID, d.URL, res.Method, d.DispatchVersion)
				if err != nil {
					return nil, s.mapStoreErr(err, "The destination")
				}
				if !ok {
					return nil, errConflict("destination_changed", "The destination binding changed during verification. Verify again.")
				}
				s.invalidateRoutesOf(ctx, p.WorkspaceID, d.ID)
			}
			return out(res), nil
		}, describe("Proves that you control the destination. WrongEndpoint sends `POST <url>` with the header `X-WrongEndpoint-Verification-Request: 1`. The destination must answer 2xx and return its verification code in the `X-WrongEndpoint-Verification` response header or body. Alternatively, serve the code at `/.well-known/wrongendpoint-verification`. For a configured self-return origin, a workspace administrator can enroll the exact return URL of an endpoint in the same workspace. That enrollment authorizes route returns."))

	type testOut struct {
		ReceiverOperation *api.ReceiverOperation `json:"receiver_operation,omitempty"`
		Status            int                    `json:"status" doc:"HTTP status of the destination, or 0 for a failed request or protected receiver response."`
		DurationMs        int                    `json:"duration_ms"`
		ErrorKind         string                 `json:"error_kind,omitempty"`
		Error             string                 `json:"error,omitempty"`
		Body              api.EventBody          `json:"body"`
	}
	type testDestinationIn struct {
		IDIn
		Key    string `header:"Idempotency-Key" maxLength:"200" doc:"Recovery key. Reuse it to recover the operation after response loss."`
		Reveal bool   `query:"reveal" doc:"Reveal the receiver response. Requires an administrator with receiver-results:reveal and destinations:read. Audited before dispatch."`
	}
	reg(s, http.MethodPost, "/destinations/{id}/test", "test-destination", tag, "Send a test request to a destination", write,
		func(ctx context.Context, in *testDestinationIn) (*Out[testOut], error) {
			p := mustPrincipal(ctx)
			if in.Reveal && (!p.Allows(perm(api.RoleAdmin, "receiver-results:reveal")) || !p.HasScope("destinations:read")) {
				return nil, errForbidden("Receiver disclosure requires an administrator with destination read and receiver reveal access.")
			}
			identity := synchronousStart(p, in.Key, "destinations:write", in.ID, in.Reveal)
			prior, err := s.store.LookupSynchronousStart(ctx, identity.StartIdentity)
			if err != nil {
				return nil, s.mapStoreErr(err, "receiver operation")
			}
			if prior != nil {
				return out(testOut{ReceiverOperation: prior, Body: displayBody(nil, false)}), nil
			}
			d, auth, err := s.store.DestinationForDispatch(ctx, p.WorkspaceID, in.ID, s.requireVerified())
			if err != nil {
				return nil, s.mapStoreErr(err, "The destination")
			}
			if !d.Verified {
				return nil, errConflict("destination_unverified", "Verify ownership of the destination before sending requests to it.")
			}
			if d.ArchivedAt != nil {
				return nil, errConflict("destination_archived", "The destination is archived.")
			}
			body := []byte(`{"type":"wrongendpoint.test","message":"Test request from WrongEndpoint"}`)
			req := &rules.OutRequest{Method: http.MethodPost, URL: d.URL, Body: body, Headers: [][2]string{{"Content-Type", "application/json"}}}
			send, _, err := delivery.Finalize(req, delivery.DeliveryIdentity{}, auth, time.Now())
			if err != nil {
				return nil, errInvalid("auth", err.Error())
			}
			if err := s.audit(ctx, "destination.test", "destination", d.ID, map[string]any{"dispatch_version": d.DispatchVersion}); err != nil {
				return nil, err
			}
			if in.Reveal {
				if err := s.audit(ctx, "destination.receiver_reveal", "destination", d.ID, map[string]any{"dispatch_version": d.DispatchVersion}); err != nil {
					return nil, err
				}
			}
			protectedResponse := s.protectedDestinationTest(req.URL, send, auth)
			start := time.Now()
			result, dispatchErr := delivery.SendDestination(ctx, s.store, s.outbound, identity, d.ID, d.DispatchVersion, protectedResponse,
				outbound.Request{Method: req.Method, URL: req.URL, Headers: send, Body: body, MaxResponseBytes: 16 << 10})
			if dispatchErr != nil {
				return nil, s.mapStoreErr(dispatchErr, "destination binding")
			}
			resp, err := result.Response, result.SendError
			if resp == nil && err == nil {
				return out(testOut{ReceiverOperation: result.Operation, Body: displayBody(nil, false)}), nil
			}
			credentials := s.cfg.DataCredentials()
			if (protectedResponse && (!in.Reveal || resp == nil)) ||
				(resp != nil && credentials.ContainsOutputCredential(string(resp.Body))) ||
				(err != nil && credentials.ContainsOutputCredential(err.Error())) {
				return out(testOut{ReceiverOperation: result.Operation, ErrorKind: "protected_response", Error: "The request used protected credentials. Receiver output is withheld.", Body: displayBody(nil, false)}), nil
			}
			o := testOut{ReceiverOperation: result.Operation, DurationMs: int(time.Since(start).Milliseconds()), Body: displayBody(nil, false)}
			if err != nil {
				if oe, ok := err.(*outbound.Error); ok {
					o.ErrorKind, o.Error = oe.Kind, oe.Err.Error()
				} else {
					o.ErrorKind, o.Error = "protocol", err.Error()
				}
			} else {
				o.Status, o.Body = resp.Status, displayBody(resp.Body, false)
			}
			return out(o), nil
		})

	const rtag = "Routes"
	rread, rwrite := perm(api.RoleViewer, "routes:read"), perm(api.RoleMember, "routes:write")

	type listRoutesIn struct {
		PageIn
		EndpointID string `query:"endpoint_id" format:"uuid"`
	}
	reg(s, http.MethodGet, "/routes", "list-routes", rtag, "List routes", rread,
		func(ctx context.Context, in *listRoutesIn) (*Out[api.Page[api.Route]], error) {
			pg, err := s.store.ListRoutes(ctx, mustPrincipal(ctx).WorkspaceID, in.EndpointID, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "routes")
			}
			for i := range pg.Items {
				classifyRoute(&pg.Items[i])
			}
			return out(pg), nil
		})

	validateRoute := func(ctx context.Context, ws string, r *api.Route, dry *DryRun, profile rules.CELProfile) error {
		if err := rules.ValidateGatewayPolicy(r.Gateway.Mode, r.Gateway.Key, r.Gateway.DedupKey, r.Gateway.DedupSeconds, r.Gateway.Ordered, r.Gateway.Priority, r.Gateway.WindowSeconds, r.Gateway.BatchSize, r.Gateway.GroupMapping != nil); err != nil {
			return errInvalid("gateway", err.Error())
		}
		if r.Gateway.GroupMapping != nil {
			mapping, err := s.bindMapping(ctx, *r.Gateway.GroupMapping)
			if err != nil {
				return err
			}
			if mapping.Definition.GroupingKey == "" {
				return errInvalid("gateway.group_mapping", "Select a mapping revision that defines a grouping key.")
			}
		}
		if r.Gateway.Active() {
			profile = rules.StrictCEL
		}
		grouped := r.Gateway.Mode != "single"
		if r.Gateway.ReceiverDedup && !grouped {
			return errInvalid("gateway.receiver_dedup", "Receiver deduplication applies to grouped sends.")
		}
		if grouped {
			p := mustPrincipal(ctx)
			if !p.Allows(perm(api.RoleAdmin, "destinations:write")) || p.ApprovalRequired {
				return errForbidden("Grouped delivery requires an administrator with destinations:write.")
			}
			if !r.Transform.IsZero() {
				return errInvalid("transform", "Grouped delivery uses a fixed batch or count representation.")
			}
		}
		if _, err := rules.CompileFilterProfile(r.Filter, profile); err != nil {
			return errInvalid("filter", err.Error())
		}
		if _, err := rules.CompileTransformProfile(r.Transform, profile); err != nil {
			return errInvalid("transform", err.Error())
		}
		if mapping := r.Transform.Mapping; mapping != nil {
			if !mustPrincipal(ctx).HasScope("routes:read") {
				return errForbidden("Using a mapping profile requires routes:read.")
			}
			if _, err := s.store.MappingProfile(ctx, ws, mapping.ID, mapping.Revision); err != nil {
				return s.mapStoreErr(err, "mapping revision")
			}
		}
		if len(r.DestinationIDs) == 0 {
			return errInvalid("destination_ids", "A route needs at least one destination.")
		}
		seen := map[string]bool{}
		for _, id := range r.DestinationIDs {
			if !ids.Valid(id) || seen[id] {
				return errInvalid("destination_ids", "destination_ids must contain distinct identifiers.")
			}
			seen[id] = true
		}
		dests, err := s.store.DestinationsByID(ctx, ws, r.DestinationIDs, s.requireVerified())
		if err != nil {
			return s.mapStoreErr(err, "destinations")
		}
		for _, id := range r.DestinationIDs {
			d := dests[id]
			if d == nil {
				return errInvalid("destination_ids", "Destination "+id+" does not exist in this workspace.")
			}
			if d.ArchivedAt != nil {
				return errInvalid("destination_ids", "Destination "+d.Name+" is archived.")
			}
			if grouped && (!d.Verified || d.VerificationMethod == "local_enrollment" || d.VerificationMethod == "operator_test" ||
				d.VerificationMethod == "" || d.VerificationMethod == "not_required" || d.VerificationMethod == "built_in_sink") {
				return errInvalid("destination_ids", "Grouped delivery requires a verified receiver with positive proof.")
			}
			if err := dry.checkURL(s, d.URL); err != nil {
				return err
			}
		}
		return nil
	}

	type createRouteIn struct {
		DryRun
		Body api.RouteInput
	}
	regMutation(s, http.MethodPost, "/routes", "create-route", rtag, "Create a route", rwrite,
		func(ctx context.Context, in *createRouteIn) (*Out[api.Route], error) {
			p := mustPrincipal(ctx)
			b := in.Body
			if _, err := s.store.GetEndpoint(ctx, p.WorkspaceID, b.EndpointID); err != nil {
				return nil, errInvalid("endpoint_id", "The endpoint does not exist in this workspace.")
			}
			existing, err := s.store.ListRoutes(ctx, p.WorkspaceID, b.EndpointID, store.PageParams{Limit: 200})
			if err != nil {
				return nil, s.mapStoreErr(err, "routes")
			}
			if len(existing.Items) >= 50 {
				return nil, errLimit("An endpoint can have at most 50 routes.")
			}
			r := &api.Route{EndpointID: b.EndpointID, Name: strings.TrimSpace(b.Name), Enabled: true, Position: b.Position, DestinationIDs: b.DestinationIDs, Gateway: api.GatewayPolicy{Mode: "single"}}
			if b.Gateway != nil {
				r.Gateway = *b.Gateway
			}
			if b.Enabled != nil {
				r.Enabled = *b.Enabled
			}
			if b.Filter != nil {
				r.Filter = *b.Filter
			}
			if b.Transform != nil {
				r.Transform = *b.Transform
			}
			r.CELMode = b.CELMode
			if r.CELMode == "" {
				r.CELMode = rules.LegacyRouteCEL
			}
			if err := validateRoute(ctx, p.WorkspaceID, r, &in.DryRun, r.CELMode); err != nil {
				return nil, err
			}
			if in.ValidateOnly {
				return nil, nil
			}
			id, err := s.store.CreateRoute(ctx, p.WorkspaceID, r)
			if err != nil {
				return nil, s.mapStoreErr(err, "route")
			}
			s.editedConfig(ctx, "endpoint:"+r.EndpointID)
			if err := s.audit(ctx, "route.create", "route", id, map[string]any{"name": r.Name, "endpoint_id": r.EndpointID}); err != nil {
				return nil, err
			}
			created, err := s.store.GetRoute(ctx, p.WorkspaceID, id)
			if err != nil {
				return nil, s.mapStoreErr(err, "The route")
			}
			classifyRoute(created)
			return out(*created), nil
		}, status(http.StatusCreated), idempotent(), describe("Matching routes deliver individually by default. Opt-in gateway policies can deduplicate, order, batch, or count matching events. Filters and transformations are declarative: structured conditions, RE2 regular expressions and CEL expressions that run under a cost limit and deadline with no I/O."))

	regRead(s, http.MethodGet, "/routes/{id}", "get-route", rtag, "Get a route", rread,
		func(ctx context.Context, in *IDIn) (*Out[api.Route], error) {
			r, err := s.store.GetRoute(ctx, mustPrincipal(ctx).WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The route")
			}
			classifyRoute(r)
			return out(*r), nil
		})

	type patchRouteIn struct {
		DryRun
		EditID
		Body api.RoutePatch
	}
	regMutation(s, http.MethodPatch, "/routes/{id}", "update-route", rtag, "Update, enable or pause a route", rwrite,
		func(ctx context.Context, in *patchRouteIn) (*Out[api.Route], error) {
			p := mustPrincipal(ctx)
			r, err := s.store.GetRoute(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The route")
			}
			b := in.Body
			if b.Gateway != nil {
				r.Gateway = *b.Gateway
			}
			if b.Name != nil {
				r.Name = strings.TrimSpace(*b.Name)
			}
			if b.Enabled != nil {
				r.Enabled = *b.Enabled
			}
			if b.Position != nil {
				r.Position = *b.Position
			}
			if b.Filter != nil {
				r.Filter = *b.Filter
			}
			if b.Transform != nil {
				r.Transform = *b.Transform
			}
			if b.DestinationIDs != nil {
				r.DestinationIDs = *b.DestinationIDs
			}
			if b.CELMode != nil {
				r.CELMode = *b.CELMode
			}
			if err := validateRoute(ctx, p.WorkspaceID, r, &in.DryRun, r.CELMode); err != nil {
				return nil, err
			}
			if in.ValidateOnly {
				return nil, nil
			}
			if err := s.store.PatchRoute(ctx, p.WorkspaceID, r, b); err != nil {
				return nil, s.mapStoreErr(err, "The route")
			}
			s.editedConfig(ctx, "endpoint:"+r.EndpointID)
			if err := s.audit(ctx, "route.update", "route", r.ID, map[string]any{"enabled": r.Enabled}); err != nil {
				return nil, err
			}
			updated, err := s.store.GetRoute(ctx, p.WorkspaceID, r.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The route")
			}
			classifyRoute(updated)
			return out(*updated), nil
		}, describe("Deliveries that are already scheduled keep the transformation they were created with."))

	regDelete(s, http.MethodDelete, "/routes/{id}", "delete-route", rtag, "Delete a route", rwrite,
		func(ctx context.Context, in *EditID) (*struct{}, error) {
			p := mustPrincipal(ctx)
			r, err := s.store.GetRoute(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "The route")
			}
			if err := s.store.DeleteRoute(ctx, p.WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "The route")
			}
			s.editedConfig(ctx, "endpoint:"+r.EndpointID)
			if err := s.audit(ctx, "route.delete", "route", in.ID, nil); err != nil {
				return nil, err
			}
			return nil, nil
		}, status(http.StatusNoContent))

	type previewIn struct {
		Body api.RoutePreviewInput
	}
	reg(s, http.MethodPost, "/routes/preview", "preview-route", rtag, "Dry-run a route against a captured event", rread,
		func(ctx context.Context, in *previewIn) (*Out[api.RoutePreview], error) {
			p := mustPrincipal(ctx)
			b := in.Body
			ev, err := s.computationEvent(ctx, b.EventID, b.Original)
			if err != nil {
				return nil, s.mapStoreErr(err, "The event")
			}
			if b.Original {
				if err := s.audit(ctx, "event.diagnose", "event", ev.ID, map[string]any{"via": "route"}); err != nil {
					return nil, err
				}
			}
			var filter rules.Filter
			var transform rules.Transform
			destID := b.DestinationID
			if b.RouteID != "" {
				r, err := s.store.GetRoute(ctx, p.WorkspaceID, b.RouteID)
				if err != nil {
					return nil, s.mapStoreErr(err, "The route")
				}
				filter, transform = r.Filter, r.Transform
				if destID == "" && len(r.DestinationIDs) > 0 {
					destID = r.DestinationIDs[0]
				}
			}
			if b.Filter != nil {
				filter = *b.Filter
			}
			if b.Transform != nil {
				transform = *b.Transform
			}
			cf, err := rules.CompileFilter(filter)
			if err != nil {
				return nil, errInvalid("filter", err.Error())
			}
			if _, err := rules.CompileTransform(transform); err != nil {
				return nil, errInvalid("transform", err.Error())
			}
			res := api.RoutePreview{Steps: []rules.MatchStep{}}
			res.Matched = cf.Match(ctx, ev.Input(), &res.Steps)
			if destID != "" && !p.HasScope("destinations:read") {
				return nil, errForbidden("Rendering the destination requires destinations:read.")
			}
			if res.Matched && destID != "" {
				d, err := s.store.GetDestination(ctx, p.WorkspaceID, destID, s.requireVerified())
				if err != nil {
					return nil, s.mapStoreErr(err, "The destination")
				}
				res.Request, err = s.renderPreview(ctx, p.WorkspaceID, ev, &transform, nil, nil, d)
				if err != nil {
					res.Error = err.Error()
				}
			}
			return out(res), nil
		}, describe("Evaluate the visible event representation without sending. Reading the event requires events:read. Rendering a destination also requires destinations:read."))
}

func (s *Server) verifyOwnership(ctx context.Context, workspaceID string, d *api.Destination) (api.DestinationVerification, error) {
	contains := func(resp *outbound.Response) bool {
		for _, h := range resp.Headers {
			if strings.EqualFold(h[0], "X-Wrongendpoint-Verification") && strings.TrimSpace(h[1]) == d.VerificationCode {
				return true
			}
		}
		return strings.Contains(string(resp.Body), d.VerificationCode)
	}
	var notes []string
	if err := s.store.ReserveVerification(ctx, workspaceID, d.ID, d.DispatchVersion); err != nil {
		return api.DestinationVerification{}, err
	}
	resp, err := s.outbound.Do(ctx, outbound.Request{Method: http.MethodPost, URL: d.URL, Timeout: 10 * time.Second, MaxResponseBytes: 16 << 10,
		Headers: [][2]string{{"Content-Type", "application/json"}, {"X-Wrongendpoint-Verification-Request", "1"}},
		Body:    []byte(`{"type":"wrongendpoint.destination_verification"}`)})
	switch {
	case err != nil:
		notes = append(notes, "challenge request failed: "+err.Error())
	case resp.Status >= 200 && resp.Status < 300 && contains(resp):
		return api.DestinationVerification{Verified: true, Method: "challenge", Detail: "The destination returned the verification code."}, nil
	default:
		notes = append(notes, "challenge request: HTTP "+http.StatusText(resp.Status)+" without the verification code")
	}
	if u, perr := url.Parse(d.URL); perr == nil {
		wk := u.Scheme + "://" + u.Host + "/.well-known/wrongendpoint-verification"
		if err := s.store.ReserveVerification(ctx, workspaceID, d.ID, d.DispatchVersion); err != nil {
			return api.DestinationVerification{}, err
		}
		resp, err := s.outbound.Do(ctx, outbound.Request{Method: http.MethodGet, URL: wk, Timeout: 10 * time.Second, MaxResponseBytes: 16 << 10})
		switch {
		case err != nil:
			notes = append(notes, "well-known file request failed: "+err.Error())
		case resp.Status == http.StatusOK && contains(resp):
			return api.DestinationVerification{Verified: true, Method: "well_known", Detail: "The verification code was found at " + wk + "."}, nil
		default:
			notes = append(notes, "well-known file: not found or without the verification code")
		}
	}
	return api.DestinationVerification{Verified: false, Detail: strings.Join(notes, "; ")}, nil
}

func classifyRoute(route *api.Route) {
	route.CELProfile = string(rules.StrictCEL)
	_, filterErr := rules.CompileFilter(route.Filter)
	_, transformErr := rules.CompileTransform(route.Transform)
	if filterErr == nil && transformErr == nil {
		return
	}
	if route.CELMode == rules.StrictCEL {
		route.CELProfile = "invalid"
		return
	}
	_, filterErr = rules.CompileFilterProfile(route.Filter, rules.LegacyRouteCEL)
	_, transformErr = rules.CompileTransformProfile(route.Transform, rules.LegacyRouteCEL)
	if filterErr == nil && transformErr == nil {
		route.CELProfile = string(rules.LegacyRouteCEL)
	} else {
		route.CELProfile = "invalid"
	}
}
