package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/apet97/wrongendpoint/internal/auth"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/workflow"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func workflowActor(p *auth.Principal) store.WorkflowActor {
	return store.WorkflowActor{Kind: string(p.Kind), ID: p.ActorID(), UserID: p.UserID, Session: p.SessionID}
}

func workflowGrant(p *auth.Principal, scopes ...string) error {
	if err := featureMutation(p); err != nil {
		return err
	}
	for _, scope := range scopes {
		if !p.HasScope(scope) {
			return errForbidden("This operation requires " + scope + ".")
		}
	}
	return nil
}

func (s *Server) registerGateway() {
	type gatewayList struct {
		PageIn
		Route string `query:"route_id" format:"uuid"`
		Event string `query:"event_id" format:"uuid"`
	}
	reg(s, http.MethodGet, "/gateway/dispositions", "list-gateway-dispositions", "Gateway", "List gateway admission dispositions",
		perm(api.RoleViewer, "routes:read"), func(ctx context.Context, in *gatewayList) (*Out[api.Page[api.GatewayDisposition]], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("deliveries:read") || !p.HasScope("events:read") {
				return nil, errForbidden("Gateway dispositions require deliveries:read and events:read.")
			}
			rows, err := s.store.GatewayDispositions(ctx, p.WorkspaceID, in.Route, in.Event, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "gateway dispositions")
			}
			return out(rows), nil
		})
	type routeList struct {
		PageIn
		Route string `query:"route_id" format:"uuid"`
	}
	reg(s, http.MethodGet, "/gateway/groups", "list-gateway-groups", "Gateway", "List grouped deliveries and their queue state",
		perm(api.RoleViewer, "routes:read"), func(ctx context.Context, in *routeList) (*Out[api.Page[api.GatewayGroup]], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("deliveries:read") {
				return nil, errForbidden("Gateway groups require deliveries:read.")
			}
			rows, err := s.store.GatewayGroups(ctx, p.WorkspaceID, in.Route, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "gateway groups")
			}
			return out(rows), nil
		})
	reg(s, http.MethodGet, "/gateway/holds", "list-gateway-holds", "Gateway", "List unresolved gateway holds",
		perm(api.RoleViewer, "routes:read"), func(ctx context.Context, in *routeList) (*Out[api.Page[api.GatewayHold]], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("deliveries:read") {
				return nil, errForbidden("Gateway holds require deliveries:read.")
			}
			rows, err := s.store.GatewayHolds(ctx, p.WorkspaceID, in.Route, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "gateway holds")
			}
			return out(rows), nil
		}, describe("Returns delivery and routing identifiers for unresolved holds. Ordered holds remain available after capture and admission history expire."))
	regAtomic(s, http.MethodPost, "/gateway/holds/{id}/skip", "skip-gateway-hold", "Gateway", "Skip an ambiguous delivery and release its ordered successors",
		perm(api.RoleAdmin, "deliveries:write"), func(ctx context.Context, in *IDIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "routes:write"); err != nil {
				return nil, err
			}
			if err := s.store.SkipGatewayHold(ctx, p.WorkspaceID, in.ID); err != nil {
				return nil, s.mapStoreErr(err, "gateway hold")
			}
			return nil, s.audit(ctx, "gateway.hold_skip", "delivery", in.ID, nil)
		}, status(http.StatusNoContent))
}

func (s *Server) registerWorkflows() {
	const tag = "Workflows"
	const workflowPath = "/workflows/{id}"
	const runPath = "/workflow-runs/{id}"
	read := perm(api.RoleViewer, "workflows:read")
	manage := perm(api.RoleAdmin, "workflows:manage")
	run := perm(api.RoleMember, "workflows:run")
	approve := sessionPerm(api.RoleAdmin, "workflows:approve")
	reg(s, http.MethodGet, "/workflows", "list-workflows", tag, "List workflows", read,
		func(ctx context.Context, in *PageIn) (*Out[api.Page[api.Workflow]], error) {
			rows, err := s.store.Workflows(ctx, mustPrincipal(ctx).WorkspaceID, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "workflows")
			}
			return out(rows), nil
		})
	type versionIn struct {
		IDIn
		Revision int64 `query:"revision" minimum:"0"`
	}
	reg(s, http.MethodGet, workflowPath, "get-workflow", tag, "Get a workflow revision", read,
		func(ctx context.Context, in *versionIn) (*Out[api.Workflow], error) {
			row, err := s.store.Workflow(ctx, mustPrincipal(ctx).WorkspaceID, in.ID, in.Revision)
			if err != nil {
				return nil, s.mapStoreErr(err, "workflow revision")
			}
			return out(*row), nil
		})
	type createIn struct{ Body api.WorkflowDefinition }
	save := func(ctx context.Context, id string, revision int64, b api.WorkflowDefinition) (*Out[api.Workflow], error) {
		p := mustPrincipal(ctx)
		if err := workflowGrant(p, "destinations:write", "workflows:run"); err != nil {
			return nil, err
		}
		b.Name = strings.TrimSpace(b.Name)
		if err := workflow.Validate(b); err != nil {
			return nil, errInvalid("steps", err.Error())
		}
		for _, step := range b.Steps {
			if step.Mapping != nil {
				profile, err := s.bindMapping(ctx, *step.Mapping)
				if err != nil {
					return nil, err
				}
				if (step.Connector != nil || step.Publication != nil) && profile.Definition.OutputFormat != "json" {
					return nil, errInvalid("mapping", "Connector and publication mappings must output JSON.")
				}
			}
			if action := step.Connector; action != nil {
				d, ok := s.connectorDriver(action.Action)
				if !ok || action.Version != d.Version {
					return nil, errInvalid("connector", "Select a supported action version.")
				}
				if !connectorMayInvoke(p, d) {
					return nil, errForbidden("This action requires connector invocation authority.")
				}
				b, err := s.connectorReadBinding(ctx, action.BindingID)
				if err != nil {
					return nil, err
				}
				if b.Action != action.Action || b.Version != action.Version || b.RevokedAt != nil {
					return nil, errInvalid("connector", "Select an active binding for this action version.")
				}
			}
			if step.Publication != nil {
				if err := workflowGrant(p, "publishing:read", "publishing:send"); err != nil {
					return nil, err
				}
			}
		}
		row, err := s.store.SaveWorkflow(ctx, p.WorkspaceID, id, revision, b, workflowActor(p))
		if err != nil {
			return nil, s.featureError(err, "workflow revision")
		}
		if err := s.audit(ctx, "workflow.save", "workflow", row.ID, map[string]any{"revision": row.Revision}); err != nil {
			return nil, err
		}
		return out(*row), nil
	}
	regAtomic(s, http.MethodPost, "/workflows", "create-workflow", tag, "Create an immutable workflow revision", manage,
		func(ctx context.Context, in *createIn) (*Out[api.Workflow], error) { return save(ctx, "", 0, in.Body) }, status(http.StatusCreated), maxBody(96<<10))
	type reviseIn struct {
		IDIn
		Revision int64 `query:"from_revision" minimum:"1" required:"true"`
		Body     api.WorkflowDefinition
	}
	regAtomic(s, http.MethodPost, workflowPath+"/versions", "revise-workflow", tag, "Publish a new workflow revision", manage,
		func(ctx context.Context, in *reviseIn) (*Out[api.Workflow], error) {
			return save(ctx, in.ID, in.Revision, in.Body)
		}, status(http.StatusCreated), maxBody(96<<10))
	type startIn struct {
		IDIn
		Key  string `header:"Idempotency-Key" minLength:"1" maxLength:"200" required:"true"`
		Body api.WorkflowStart
	}
	regAtomic(s, http.MethodPost, workflowPath+"/runs", "start-workflow", tag, "Start or recover a workflow run", run,
		func(ctx context.Context, in *startIn) (*Out[api.WorkflowRun], error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "destinations:write"); err != nil {
				return nil, err
			}
			body, err := json.Marshal(in.Body.Input)
			if err != nil || len(body) > 16<<10 {
				return nil, errInvalid("input", "Workflow input must fit in 16 KiB.")
			}
			row, fresh, err := s.store.StartWorkflow(ctx, p.WorkspaceID, in.ID, in.Key, in.Body.Revision, body, workflowActor(p))
			if errors.Is(err, store.ErrEffectKeyConflict) {
				return nil, errConflict("idempotency_conflict", "The key already belongs to a different workflow start.")
			}
			if err != nil {
				return nil, s.featureError(err, "workflow run")
			}
			if fresh {
				if err := s.audit(ctx, "workflow.start", "workflow_run", row.ID, map[string]any{"revision": row.Revision}); err != nil {
					return nil, err
				}
			}
			return out(*row), nil
		}, status(http.StatusCreated), maxBody(18<<10))
	type runList struct {
		IDIn
		PageIn
	}
	reg(s, http.MethodGet, workflowPath+"/runs", "list-workflow-runs", tag, "List workflow runs", read,
		func(ctx context.Context, in *runList) (*Out[api.Page[api.WorkflowRun]], error) {
			p := mustPrincipal(ctx)
			rows, protected, err := s.store.WorkflowRuns(ctx, p.WorkspaceID, in.ID, in.params(), p.Allows(perm(api.RoleAdmin, "receiver-results:reveal")))
			if err != nil {
				return nil, s.mapStoreErr(err, "workflow runs")
			}
			if protected {
				if err := s.audit(ctx, "workflow.result.read", "workflow", in.ID, nil); err != nil {
					return nil, err
				}
			}
			return out(rows), nil
		})
	reg(s, http.MethodGet, runPath, "get-workflow-run", tag, "Get run and step history", read,
		func(ctx context.Context, in *IDIn) (*Out[api.WorkflowRunDetail], error) {
			p := mustPrincipal(ctx)
			var reviewer store.WorkflowActor
			if p.Allows(approve) && workflowGrant(p) == nil {
				reviewer = workflowActor(p)
			}
			row, protected, err := s.store.WorkflowRun(ctx, p.WorkspaceID, in.ID, reviewer, p.Allows(perm(api.RoleAdmin, "receiver-results:reveal")))
			if err != nil {
				return nil, s.mapStoreErr(err, "workflow run")
			}
			if protected {
				if err := s.audit(ctx, "workflow.result.read", "workflow_run", in.ID, nil); err != nil {
					return nil, err
				}
			}
			return out(*row), nil
		})
	regAtomic(s, http.MethodPost, runPath+"/cancel", "cancel-workflow-run", tag, "Cancel remaining steps in the run lineage", manage,
		func(ctx context.Context, in *IDIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p); err != nil {
				return nil, err
			}
			if err := s.store.CancelWorkflow(ctx, p.WorkspaceID, in.ID); err != nil {
				return nil, s.featureError(err, "workflow run")
			}
			return nil, s.audit(ctx, "workflow.cancel", "workflow_run", in.ID, nil)
		}, status(http.StatusNoContent))
	type approveIn struct {
		IDIn
		Step string `path:"step" maxLength:"40"`
		Body struct {
			Revoke bool `json:"revoke,omitempty"`
		}
	}
	regAtomic(s, http.MethodPost, runPath+"/steps/{step}/approval", "decide-workflow-approval", tag, "Approve a waiting step or revoke its approval",
		approve, func(ctx context.Context, in *approveIn) (*struct{}, error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p); err != nil {
				return nil, err
			}
			if err := s.store.ApproveWorkflow(ctx, p.WorkspaceID, in.ID, in.Step, workflowActor(p), in.Body.Revoke); err != nil {
				return nil, s.featureError(err, "workflow approval")
			}
			return nil, s.audit(ctx, "workflow.approval", "workflow_run", in.ID, map[string]any{"step": in.Step, "revoked": in.Body.Revoke})
		}, status(http.StatusNoContent))
	reg(s, http.MethodGet, workflowPath+"/trigger", "get-workflow-trigger", tag, "Get the workflow capture trigger", read,
		func(ctx context.Context, in *IDIn) (*Out[api.WorkflowTrigger], error) {
			p := mustPrincipal(ctx)
			if !p.HasScope("endpoints:read") {
				return nil, errForbidden("Trigger details require endpoints:read.")
			}
			row, err := s.store.WorkflowTrigger(ctx, p.WorkspaceID, in.ID)
			if err != nil {
				return nil, s.mapStoreErr(err, "workflow trigger")
			}
			return out(*row), nil
		})
	type triggerIn struct {
		IDIn
		Body api.WorkflowTriggerInput
	}
	regAtomic(s, http.MethodPut, workflowPath+"/trigger", "save-workflow-trigger", tag, "Set the authorized capture source", manage,
		func(ctx context.Context, in *triggerIn) (*Out[api.WorkflowTrigger], error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "endpoints:write", "workflows:run", "destinations:write"); err != nil {
				return nil, err
			}
			if _, err := s.store.Workflow(ctx, p.WorkspaceID, in.ID, 0); err != nil {
				return nil, s.mapStoreErr(err, "workflow")
			}
			row, err := s.store.SaveWorkflowTrigger(ctx, p.WorkspaceID, in.ID, in.Body, workflowActor(p))
			if err != nil {
				return nil, s.featureError(err, "workflow trigger")
			}
			if err := s.audit(ctx, "workflow.trigger", "workflow", row.WorkflowID, map[string]any{"endpoint_id": row.EndpointID, "revision": row.Revision}); err != nil {
				return nil, err
			}
			return out(*row), nil
		})
	s.registerSchedules(read, manage)
}

func (s *Server) registerSchedules(read, manage auth.Permission) {
	const tag = "Schedules"
	reg(s, http.MethodGet, "/schedules", "list-schedules", tag, "List workflow schedules", read,
		func(ctx context.Context, in *PageIn) (*Out[api.Page[api.WorkflowSchedule]], error) {
			rows, err := s.store.WorkflowSchedules(ctx, mustPrincipal(ctx).WorkspaceID, in.params())
			if err != nil {
				return nil, s.mapStoreErr(err, "schedules")
			}
			return out(rows), nil
		})
	type createIn struct{ Body api.WorkflowScheduleInput }
	regAtomic(s, http.MethodPost, "/schedules", "create-schedule", tag, "Schedule a pinned workflow revision", manage,
		func(ctx context.Context, in *createIn) (*Out[api.WorkflowSchedule], error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "workflows:run", "destinations:write"); err != nil {
				return nil, err
			}
			b := in.Body
			b.Name = strings.TrimSpace(b.Name)
			if b.Name == "" || b.FirstAt.IsZero() || b.FirstAt.Year() < 2000 || b.FirstAt.Year() > 2100 {
				return nil, errInvalid("first_at", "Supply a name and first occurrence between 2000 and 2100.")
			}
			if _, err := s.store.Workflow(ctx, p.WorkspaceID, b.WorkflowID, b.Revision); err != nil {
				return nil, s.mapStoreErr(err, "workflow revision")
			}
			row, err := s.store.SaveWorkflowSchedule(ctx, p.WorkspaceID, b, workflowActor(p))
			if err != nil {
				return nil, s.featureError(err, "schedule")
			}
			if err := s.audit(ctx, "schedule.create", "schedule", row.ID, map[string]any{"workflow_id": row.WorkflowID, "revision": row.Revision}); err != nil {
				return nil, err
			}
			return out(*row), nil
		}, status(http.StatusCreated))
	type updateIn struct {
		IDIn
		Body struct {
			Enabled bool `json:"enabled"`
		}
	}
	regAtomic(s, http.MethodPatch, "/schedules/{id}", "update-schedule", tag, "Pause or resume a schedule", manage,
		func(ctx context.Context, in *updateIn) (*Out[api.WorkflowSchedule], error) {
			p := mustPrincipal(ctx)
			if err := workflowGrant(p, "workflows:run", "destinations:write"); err != nil {
				return nil, err
			}
			row, err := s.store.EnableWorkflowSchedule(ctx, p.WorkspaceID, in.ID, in.Body.Enabled)
			if err != nil {
				return nil, s.featureError(err, "schedule")
			}
			if err := s.audit(ctx, "schedule.state", "schedule", row.ID, map[string]any{"enabled": row.Enabled}); err != nil {
				return nil, err
			}
			return out(*row), nil
		})
}
