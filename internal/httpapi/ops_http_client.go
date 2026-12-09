package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/schema"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/pkg/api"
)

const clientTag = "HTTP Client"

func validateClientRequest(v *api.ClientRequestInput) error {
	v.Name = strings.TrimSpace(v.Name)
	if v.Name == "" || len(v.Body) > 128<<10 {
		return errInvalid("request", "Enter a request name and a bounded body.")
	}
	switch v.Method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
	default:
		return errInvalid("method", "Choose a supported HTTP method.")
	}
	if v.Mapping != nil && (v.Protocol != "rest" || v.Method == http.MethodGet || v.Method == http.MethodHead) {
		return errInvalid("mapping", "A mapping requires a REST method that accepts a body.")
	}
	switch v.Protocol {
	case "rest":
		if v.Method == http.MethodGet || v.Method == http.MethodHead {
			if v.Body != "" {
				return errInvalid("body", "GET and HEAD requests cannot have a body.")
			}
		}
		if v.Mapping == nil {
			if _, err := rules.CompileTemplate(v.Body); err != nil {
				return errInvalid("body", err.Error())
			}
		}
	case "graphql":
		if v.Method != http.MethodPost || strings.TrimSpace(v.GraphQLQuery) == "" || v.Body != "" {
			return errInvalid("protocol", "GraphQL requires a POST operation document.")
		}
	case "sse", "websocket":
		if v.Method != http.MethodGet || v.Body != "" {
			return errInvalid("protocol", "Streams require GET with no request body.")
		}
	default:
		return errInvalid("protocol", "Choose a supported protocol.")
	}
	if (v.Protocol != "websocket" && len(v.Frames) > 0) || len(v.Frames) > 4 {
		return errInvalid("frames", "Provide at most four WebSocket messages.")
	}
	for _, frame := range v.Frames {
		if len(frame) > 8<<10 {
			return errInvalid("frames", "Each outgoing frame is limited to 8 KiB.")
		}
	}
	for _, h := range v.Headers {
		name := strings.ToLower(h.Name)
		if !rules.ValidHeaderName(h.Name) || !rules.ValidHeaderValue(h.Value) || h.Sensitive || delivery.IsSensitiveHeader(h.Name) ||
			outbound.IsHopHeader(h.Name) || name == "host" || strings.HasPrefix(name, "sec-websocket-") || strings.HasPrefix(name, "x-wrongendpoint-") {
			return errInvalid("headers", "Use an auth profile for credentials and leave transport headers to the client.")
		}
	}
	if _, err := schema.EncodeFormat("json", v.Variables); err != nil {
		return errInvalid("variables", err.Error())
	}
	return nil
}

func (s *Server) clientWire(ctx context.Context, d *api.Destination, r *api.ClientRequestDefinition, vars map[string]any, auth *api.DestinationAuth) (outbound.Request, error) {
	var request outbound.Request
	wire := &rules.OutRequest{Method: r.Method, URL: d.URL}
	for _, h := range r.Headers {
		if r.Protocol == "graphql" && strings.EqualFold(h.Name, "Content-Type") {
			continue
		}
		wire.Headers = append(wire.Headers, [2]string{h.Name, h.Value})
	}
	mode := ""
	switch r.Protocol {
	case "graphql":
		body, err := json.Marshal(struct {
			Query         string         `json:"query"`
			OperationName string         `json:"operationName,omitempty"`
			Variables     map[string]any `json:"variables,omitempty"`
		}{r.GraphQLQuery, r.OperationName, vars})
		if err != nil {
			return request, errInvalid("variables", "The GraphQL variables cannot be encoded.")
		}
		wire.Body, wire.BodyModified = body, true
		wire.Headers = append(wire.Headers, [2]string{"Content-Type", "application/json"})
	case "rest":
		if r.Mapping != nil {
			result, err := s.store.EvaluateMapping(ctx, mustPrincipal(ctx).WorkspaceID, *r.Mapping, []byte(r.Body), nil, schema.PinnedInputs{}, false)
			if err != nil {
				return request, errInvalid("mapping", "The pinned mapping could not process the literal request body.")
			}
			delivery.ApplyMappedBody(wire, result)
			break
		}
		t, err := rules.CompileTemplate(r.Body)
		if err != nil {
			return request, errInvalid("body", err.Error())
		}
		body, err := t.Render(ctx, map[string]any{"pinned": vars})
		if err != nil {
			// An evaluated variable may originate in an audited protected result.
			return request, errInvalid("body", "The request body could not be rendered.")
		}
		wire.Body = []byte(body)
	case "sse", "websocket":
		mode = r.Protocol
	}
	if len(wire.Body) > 128<<10 {
		return request, errInvalid("body", "The rendered request body exceeds the byte limit.")
	}
	headers, _, err := delivery.Finalize(wire, delivery.DeliveryIdentity{}, auth, time.Now())
	if err != nil {
		return request, errInvalid("profile_id", "The auth profile cannot prepare this request.")
	}
	return outbound.Request{Method: r.Method, URL: d.URL, Body: wire.Body, Headers: headers, MaxResponseBytes: 64 << 10, Mode: mode, Frames: r.Frames}, nil
}

func (s *Server) runClientRequest(ctx context.Context, id, key string, input api.ClientRunInput) (*api.ClientRun, error) {
	p := mustPrincipal(ctx)
	ws := p.WorkspaceID
	if p.IsDemo {
		return nil, errForbidden("HTTP Client dispatch requires a regular workspace.")
	}
	if !p.HasScope("http-client:read") || !p.HasScope("destinations:read") {
		return nil, errForbidden("Running a saved request requires HTTP Client and destination read access.")
	}
	fingerprint, err := json.Marshal(input)
	if err != nil {
		return nil, errInvalid("variables", "The run variables cannot be encoded.")
	}
	start := synchronousStart(p, key, "http-client:run", id, false)
	hash := sha256.Sum256(append(start.RequestHash, fingerprint...))
	start.RequestHash = hash[:]
	prior, err := s.store.LookupSynchronousStart(ctx, start.StartIdentity)
	if err != nil {
		return nil, err
	}
	if prior != nil {
		return s.store.ClientRun(ctx, ws, prior.ID)
	}
	if _, bound := approvalBudget(ctx); p.ApprovalRequired && !bound {
		return nil, newError(http.StatusForbidden, "approval_required", "A matching independent approval is required.")
	}
	r, err := s.store.ClientRequest(ctx, ws, id, false)
	if err != nil {
		return nil, err
	}
	if r.Revision != input.Revision {
		return nil, errConflict("precondition_failed", "The saved request revision changed.")
	}
	if r.Mapping != nil {
		if err := requireMappingGrant(p); err != nil {
			return nil, err
		}
		if input.PreviousRunID != "" {
			return nil, errInvalid("previous_run_id", "A mapped request uses its pinned literal input.")
		}
		start.UsesMapping = true
	}
	if r.ProfileID != "" && !p.HasScope("auth-profiles:use") {
		return nil, errForbidden("Executing this request requires auth-profiles:use.")
	}
	if input.PreviousRunID == "" && (input.FromJSONPath != "" || input.IntoVariable != "") ||
		input.PreviousRunID != "" && (input.FromJSONPath == "" || input.IntoVariable == "") {
		return nil, errInvalid("previous_run_id", "Supply a previous run, its result path and the destination variable together.")
	}
	if input.PreviousRunID != "" && !p.Allows(perm(api.RoleAdmin, "receiver-results:reveal")) {
		return nil, errForbidden("Chaining a protected result requires receiver-results:reveal.")
	}
	d, err := s.store.GetDestination(ctx, ws, r.DestinationID, true)
	if err != nil {
		return nil, err
	}
	if !d.Verified || d.Paused || d.ArchivedAt != nil || d.VerificationMethod == "local_enrollment" || d.AuthType != "none" {
		return nil, store.ErrDestinationBinding
	}
	if _, err := s.outbound.Policy().CheckURL(d.URL); err != nil {
		return nil, err
	}
	if live, ok := ctx.Value(recheckKey).(func(context.Context) error); ok {
		if err := live(ctx); err != nil {
			return nil, err
		}
	}
	req := outbound.Request{Method: r.Method, URL: d.URL}
	start.Prepare = func(txCtx context.Context, runID string) (context.Context, error) {
		// Saved-request edits lock the request before the trigger advances
		// the workspace approval revision. Follow the same order here.
		current, err := s.store.ClientRequest(txCtx, ws, id, true)
		if err != nil {
			return txCtx, err
		}
		if current.Revision != input.Revision {
			return txCtx, store.ErrConflict
		}
		if err := s.consumeApproval(txCtx); err != nil {
			return txCtx, err
		}
		txCtx = approvedDispatchContext(txCtx)
		if err := s.store.CheckClientDestination(txCtx, ws, d); err != nil {
			return txCtx, err
		}
		var credential *api.DestinationAuth
		var revision *int64
		if current.ProfileID != "" {
			credential, revision, err = s.store.ClientProfile(txCtx, ws, current.ProfileID, current.EnvironmentID, d)
			if err != nil {
				return txCtx, err
			}
		}
		vars := map[string]any{}
		var environmentRevision *int64
		if current.EnvironmentID != "" {
			env, err := s.store.ClientEnvironment(txCtx, ws, current.EnvironmentID)
			if err != nil {
				return txCtx, err
			}
			maps.Copy(vars, env.ClientVariables)
			environmentRevision = &env.ClientVariablesRevision
		}
		if approval, ok := txCtx.Value(approvalKey{}).(*approvalUse); ok {
			binding, _, err := s.store.ClientApprovalBinding(txCtx, ws, current.ID, current.Revision)
			if err != nil {
				return txCtx, err
			}
			if approval.clientBinding != digest([]byte(binding)) {
				return txCtx, errForbidden("The reviewed HTTP Client binding changed.")
			}
		}
		maps.Copy(vars, current.Variables)
		maps.Copy(vars, input.Variables)
		depth := 0
		if input.PreviousRunID != "" {
			previous, err := s.store.ClientRun(txCtx, ws, input.PreviousRunID)
			if err != nil {
				return txCtx, err
			}
			if err := s.store.CheckClientChain(txCtx, ws, previous.ID, current.CollectionID, d); err != nil {
				return txCtx, s.mapStoreErr(err, "previous run receiver")
			}
			if err := s.audit(txCtx, "http_client.chain", "client_run", previous.ID, map[string]any{"request_id": id}); err != nil {
				return txCtx, err
			}
			value, err := s.clientChainInput(txCtx, ws, input)
			if err != nil {
				return txCtx, err
			}
			vars[input.IntoVariable] = value
			depth = previous.ChainDepth + 1
		}
		if _, err := schema.EncodeFormat("json", vars); err != nil {
			return txCtx, errInvalid("variables", "Run variables exceed the supported limits.")
		}
		prepared, err := s.clientWire(txCtx, d, current, vars, credential)
		if err != nil {
			return txCtx, err
		}
		req = prepared
		if err := s.store.BeginClientRun(txCtx, ws, runID, current, revision, environmentRevision, depth, input.PreviousRunID); err != nil {
			return txCtx, err
		}
		if err := s.audit(txCtx, "http_client.run", "client_request", id, map[string]any{"run_id": runID, "revision": r.Revision, "profile_revision": revision}); err != nil {
			return txCtx, err
		}
		return txCtx, nil
	}
	result, err := delivery.SendPreparedDestination(ctx, s.store, s.outbound, start, d.ID, d.DispatchVersion, true, &req,
		func(ctx context.Context, observed delivery.ReceiverResult) error {
			operation, resp, sendErr := observed.Operation.ID, observed.Response, observed.SendError
			v := api.ClientResult{Body: displayBody(nil, false)}
			if resp != nil {
				v.Status, v.Termination, v.CloseCode = resp.Status, resp.Termination, resp.CloseCode
				v.Body = displayBody(resp.Body, false)
				v.Body.Truncated = v.Body.Truncated || resp.Truncated
				for _, h := range resp.Headers {
					v.Headers = append(v.Headers, api.Header{Name: h[0], Value: strings.ToValidUTF8(h[1], "\ufffd")})
				}
				for _, h := range resp.Trailers {
					v.Trailers = append(v.Trailers, api.Header{Name: h[0], Value: strings.ToValidUTF8(h[1], "\ufffd")})
				}
				for _, frame := range resp.Frames {
					v.Frames = append(v.Frames, api.ClientFrame{Type: frame.Type, Body: displayBody(frame.Data, false)})
				}
			}
			if sendErr != nil {
				v.ErrorKind = "protocol"
				var transport *outbound.Error
				if errors.As(sendErr, &transport) {
					v.ErrorKind = transport.Kind
				}
			}
			if req.Mode != "" && v.Termination == "" && sendErr != nil {
				switch v.ErrorKind {
				case outbound.KindCanceled:
					v.Termination = "cancelled"
				case outbound.KindTimeout:
					v.Termination = "deadline"
				default:
					v.Termination = "disconnected"
				}
			}
			return s.store.SaveClientResult(ctx, ws, operation, v)
		})
	if err != nil {
		return nil, err
	}
	return s.store.ClientRun(ctx, ws, result.Operation.ID)
}

func (s *Server) clientChainInput(ctx context.Context, ws string, input api.ClientRunInput) (any, error) {
	path, err := rules.ParsePath(input.FromJSONPath)
	if err != nil {
		return nil, errInvalid("from_json_path", "Enter a valid field path.")
	}
	source, err := s.store.ClientResult(ctx, ws, input.PreviousRunID)
	if err != nil {
		return nil, s.mapStoreErr(err, "previous run evidence")
	}
	if source.Body.Encoding != "utf8" || source.Body.Truncated || source.Termination != "" || source.ErrorKind != "" {
		return nil, errInvalid("previous_run_id", "The previous result is incomplete or is not a JSON document.")
	}
	doc, ok := rules.DecodeJSON([]byte(source.Body.Data))
	if !ok {
		return nil, errInvalid("previous_run_id", "The previous result is not a JSON document.")
	}
	value, ok := rules.Lookup(doc, path)
	if !ok {
		return nil, errInvalid("from_json_path", "The selected result field is unavailable.")
	}
	return value, nil
}

func (s *Server) registerHTTPClient() {
	read, write := perm(api.RoleViewer, "http-client:read"), perm(api.RoleMember, "http-client:write")
	reg(s, http.MethodGet, "/http-client/collections", "list-client-collections", clientTag, "List HTTP collections", read,
		func(ctx context.Context, _ *struct{}) (*Out[[]api.ClientCollection], error) {
			rows, err := s.store.ClientCollections(ctx, mustPrincipal(ctx).WorkspaceID)
			return out(rows), s.mapStoreErr(err, "HTTP collections")
		})
	type collectionIn struct {
		Body struct {
			Name string `json:"name" minLength:"1" maxLength:"100"`
		}
	}
	regAtomic(s, http.MethodPost, "/http-client/collections", "create-client-collection", clientTag, "Create an HTTP collection", write,
		func(ctx context.Context, in *collectionIn) (*Out[api.ClientCollection], error) {
			name := strings.TrimSpace(in.Body.Name)
			if name == "" {
				return nil, errInvalid("name", "Enter a collection name.")
			}
			row, err := s.store.CreateClientCollection(ctx, mustPrincipal(ctx).WorkspaceID, name)
			if err != nil {
				return nil, s.mapStoreErr(err, "HTTP collection")
			}
			if err := s.audit(ctx, "http_client.collection_create", "client_collection", row.ID, nil); err != nil {
				return nil, err
			}
			return out(*row), nil
		}, status(http.StatusCreated))
	reg(s, http.MethodGet, "/http-client/collections/{id}/requests", "list-client-requests", clientTag, "List saved requests", read,
		func(ctx context.Context, in *IDIn) (*Out[[]api.ClientRequestDefinition], error) {
			rows, err := s.store.ClientRequests(ctx, mustPrincipal(ctx).WorkspaceID, in.ID)
			return out(rows), s.mapStoreErr(err, "saved requests")
		})
	save := func(ctx context.Context, id, collection string, revision int64, b api.ClientRequestInput) (*Out[api.ClientRequestDefinition], error) {
		if err := validateClientRequest(&b); err != nil {
			return nil, err
		}
		p := mustPrincipal(ctx)
		if !p.HasScope("destinations:read") || b.ProfileID != "" && !p.HasScope("auth-profiles:use") {
			return nil, errForbidden("Saving a request requires read access to the destination and use access to any auth profile.")
		}
		if b.Mapping != nil {
			if _, err := s.bindMapping(ctx, *b.Mapping); err != nil {
				return nil, err
			}
		}
		row, err := s.store.SaveClientRequest(ctx, p.WorkspaceID, id, collection, revision, b)
		if err != nil {
			return nil, s.mapStoreErr(err, "saved request")
		}
		if err := s.audit(ctx, "http_client.request_save", "client_request", row.ID, map[string]any{"revision": row.Revision}); err != nil {
			return nil, err
		}
		return out(*row), nil
	}
	type requestIn struct {
		IDIn
		Body api.ClientRequestInput
	}
	regAtomic(s, http.MethodPost, "/http-client/collections/{id}/requests", "create-client-request", clientTag, "Save an HTTP request", write,
		func(ctx context.Context, in *requestIn) (*Out[api.ClientRequestDefinition], error) {
			return save(ctx, "", in.ID, 0, in.Body)
		}, status(http.StatusCreated))
	type editIn struct {
		IDIn
		Body struct {
			api.ClientRequestInput
			Revision int64 `json:"revision" minimum:"1"`
		}
	}
	regAtomic(s, http.MethodPut, "/http-client/requests/{id}", "update-client-request", clientTag, "Save a new request revision", write,
		func(ctx context.Context, in *editIn) (*Out[api.ClientRequestDefinition], error) {
			return save(ctx, in.ID, "", in.Body.Revision, in.Body.ClientRequestInput)
		})
	type runIn struct {
		IDIn
		Key  string `header:"Idempotency-Key" required:"true" minLength:"16" maxLength:"200"`
		Body api.ClientRunInput
	}
	reg(s, http.MethodPost, "/http-client/requests/{id}/run", "run-client-request", clientTag, "Run a saved request through guarded dispatch", perm(api.RoleMember, "http-client:run"),
		func(ctx context.Context, in *runIn) (*Out[api.ClientRun], error) {
			row, err := s.runClientRequest(ctx, in.ID, in.Key, in.Body)
			if err != nil {
				return nil, s.mapStoreErr(err, "HTTP client run")
			}
			return out(*row), nil
		})
	type runsIn struct {
		PageIn
		RequestID string `query:"request_id" format:"uuid"`
	}
	reg(s, http.MethodGet, "/http-client/runs", "list-client-runs", clientTag, "List HTTP client history", read,
		func(ctx context.Context, in *runsIn) (*Out[api.Page[api.ClientRun]], error) {
			rows, err := s.store.ClientRuns(ctx, mustPrincipal(ctx).WorkspaceID, in.RequestID, in.params())
			return out(rows), s.mapStoreErr(err, "HTTP client runs")
		})
	reg(s, http.MethodGet, "/http-client/runs/{id}/result", "reveal-client-result", clientTag, "Reveal and audit a retained client result", perm(api.RoleAdmin, "receiver-results:reveal"),
		func(ctx context.Context, in *IDIn) (*Out[api.ClientResult], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("http-client:read") {
				return nil, errForbidden("Reading the run requires http-client:read.")
			}
			r, err := s.store.ClientResult(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "retained receiver result")
			}
			if err := s.audit(ctx, "http_client.result_reveal", "client_run", in.ID, nil); err != nil {
				return nil, err
			}
			return out(*r), nil
		})
}
