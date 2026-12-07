package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/apet97/wrongendpoint/pkg/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Approval struct {
	Nonce string `json:"approval_nonce,omitempty" jsonschema:"Single-use approval from a different administrator for the exact REST action and request."`
}

func (a Approval) approvalNonce() string { return a.Nonce }

type Confirmation struct {
	Approval
	Confirm bool `json:"confirm,omitempty" jsonschema:"true only after the user approves this change"`
}

func (c Confirmation) confirmed() bool { return c.Confirm }

var outputKeys = map[string]string{
	"list_endpoints":       "endpoints:array has_more:boolean",
	"create_endpoint":      "id:string name:string url:string verification:string",
	"list_events":          "items:array has_more:boolean",
	"get_event":            "event:object body_size:integer",
	"compare_events":       "left_id:string right_id:string",
	"send_test_event":      "sent:boolean",
	"list_templates":       "templates:array",
	"list_deliveries":      "items:array has_more:boolean",
	"get_delivery":         "id:string status:string",
	"list_destinations":    "destinations:array has_more:boolean",
	"retry_delivery":       "retried:boolean",
	"replay":               "executed:boolean",
	"get_mocks":            "items:array has_more:boolean|mock:object rules:array",
	"create_mock":          "id:string name:string url:string",
	"add_mock_rule":        "id:string method:string path:string priority:integer",
	"list_tests":           "tests:array has_more:boolean",
	"run_tests":            "executed:boolean",
	"get_overview":         "events:number",
	"wait_for_event":       "items:array has_more:boolean",
	"diagnose_delivery":    "classification:string attempts:array next_actions:array",
	"get_event_context":    "event_id:string deliveries:array",
	"get_permissions":      "role:string scopes:array operation_ids:array",
	"export_configuration": "records:array count:integer",
	"create_destination":   "id:string",
	"update_destination":   "id:string",
	"create_route":         "id:string",
	"update_route":         "id:string",
	"create_test_case":     "id:string",
}

func addTool[In any](s *mcp.Server, t *mcp.Tool, h mcp.ToolHandlerFor[In, any]) {
	keys := outputKeys[t.Name]
	if keys == "" {
		panic("missing tool schema: " + t.Name)
	}
	props := map[string]any{}
	alts := []any{}
	for _, variant := range strings.Split(keys, "|") {
		required := []string{}
		for _, f := range strings.Fields(variant) {
			n, k, _ := strings.Cut(f, ":")
			props[n] = map[string]any{"type": k}
			required = append(required, n)
		}
		alts = append(alts, map[string]any{"required": required})
	}
	if !t.Annotations.ReadOnlyHint {
		props["confirmation_required"] = map[string]any{"type": "boolean"}
		alts = append(alts, map[string]any{"required": []string{"confirmation_required"}})
	}
	t.OutputSchema = map[string]any{"type": "object", "properties": props, "anyOf": alts}
	mcp.AddTool(s, t, func(ctx context.Context, r *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		if check, ok := any(in).(interface{ confirmed() bool }); ok && !check.confirmed() {
			return result(map[string]any{"confirmation_required": true, "reason": "Ask the user before applying this change."})
		}
		if !t.Annotations.ReadOnlyHint {
			a, ok := any(in).(interface{ approvalNonce() string })
			if !ok {
				return fail(errors.New("missing approval binding"))
			}
			ctx = client.WithApproval(ctx, a.approvalNonce())
		}
		return h(ctx, r, in)
	})
}

type eventIDArg struct {
	EventID string `json:"event_id"`
}
type deliveryIDArg struct {
	DeliveryID string `json:"delivery_id"`
}

func toolValue[T any](v T, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return fail(err)
	}
	return result(v)
}
func newTool(name, description string, annotations *mcp.ToolAnnotations) *mcp.Tool {
	return &mcp.Tool{Name: name, Description: description, Annotations: annotations}
}
func addAgentTools(s *mcp.Server, c *client.Client) {
	addTool(s, newTool("get_permissions", "List effective role, scopes and allowed operation IDs.", readOnly), func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return toolValue(c.Permissions(ctx))
	})
	type wait struct {
		After      string `json:"after"`
		Seconds    int    `json:"seconds,omitempty"`
		EndpointID string `json:"endpoint_id,omitempty"`
	}
	addTool(s, newTool("wait_for_event", "Wait up to 60 seconds for the next event after an event ID. Timeout returns an empty page.", readOnly), func(ctx context.Context, _ *mcp.CallToolRequest, in wait) (*mcp.CallToolResult, any, error) {
		if !ids.Valid(in.After) {
			return fail(errors.New("after must be an event ID"))
		}
		if in.Seconds == 0 {
			in.Seconds = 30
		}
		return toolValue(c.ListEvents(ctx, client.EventQuery{ListOptions: client.ListOptions{Limit: 1}, After: in.After, EndpointID: in.EndpointID, Wait: in.Seconds}))
	})
	addTool(s, newTool("diagnose_delivery", "Classify a delivery failure with bounded evidence and suggested operations.", readOnly), func(ctx context.Context, _ *mcp.CallToolRequest, in deliveryIDArg) (*mcp.CallToolResult, any, error) {
		return toolValue(c.DiagnoseDelivery(ctx, in.DeliveryID))
	})
	addTool(s, newTool("get_event_context", "Read a bounded, redacted event and its related delivery evidence.", readOnly), func(ctx context.Context, _ *mcp.CallToolRequest, in eventIDArg) (*mcp.CallToolResult, any, error) {
		return toolValue(c.EventContext(ctx, in.EventID))
	})
	addTool(s, newTool("export_configuration", "Read a verified configuration export, up to 512 KiB. Use the CLI for larger streams.", readOnly), func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		a, e := c.BoundedConfiguration(ctx)
		if e != nil {
			return fail(e)
		}
		return result(map[string]any{"records": a, "count": len(a)})
	})
	addCreate[api.DestinationInput](s, c, "create_destination", "destinations")
	addUpdate[api.DestinationPatch](s, c, "update_destination", "destinations")
	addCreate[api.RouteInput](s, c, "create_route", "routes")
	addUpdate[api.RoutePatch](s, c, "update_route", "routes")
	addCreate[api.TestCaseInput](s, c, "create_test_case", "test-cases")
	for _, kind := range []string{"events", "deliveries"} {
		prefix := "wrongendpoint://" + kind + "/"
		s.AddResourceTemplate(&mcp.ResourceTemplate{Name: kind, URITemplate: prefix + "{id}", MIMEType: "application/json", Description: "Bounded workspace-scoped " + kind + " record"}, func(ctx context.Context, r *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			uri := r.Params.URI
			id, ok := strings.CutPrefix(uri, prefix)
			if !ok || !ids.Valid(id) {
				return nil, errors.New("invalid resource identifier")
			}
			var v any
			if kind == "events" {
				ev, e := c.EventContext(ctx, id)
				if e != nil {
					return nil, e
				}
				v = ev
			} else {
				d, e := c.GetDelivery(ctx, id)
				if e != nil {
					return nil, e
				}
				v = map[string]any{"id": d.ID, "status": d.Status, "attempt_count": d.AttemptCount, "destination_id": d.DestinationID, "event_id": d.EventID}
			}
			b, e := json.Marshal(v)
			if e != nil {
				return nil, e
			}
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: "application/json", Text: string(b)}}}, nil
		})
	}
}

type createArg[T any] struct {
	Confirmation
	Body T `json:"body"`
}
type updateArg[T any] struct {
	Confirmation
	ID   string `json:"id"`
	Body T      `json:"body"`
}

func addCreate[T any](s *mcp.Server, c *client.Client, name, path string) {
	addTool(s, newTool(name, "Create a workspace resource after user confirmation; returns its ID.", mutating), func(ctx context.Context, _ *mcp.CallToolRequest, in createArg[T]) (*mcp.CallToolResult, any, error) {
		var saved struct {
			ID string `json:"id"`
		}
		return mutationReply(c.Do(ctx, "POST", "/"+path, nil, in.Body, &saved), &saved)
	})
}
func addUpdate[T any](s *mcp.Server, c *client.Client, name, path string) {
	addTool(s, newTool(name, "Apply the submitted fields after user confirmation; returns the resource ID.", mutating), func(ctx context.Context, _ *mcp.CallToolRequest, in updateArg[T]) (*mcp.CallToolResult, any, error) {
		if !ids.Valid(in.ID) {
			return fail(fmt.Errorf("invalid %s ID", path))
		}
		var saved struct {
			ID string `json:"id"`
		}
		return mutationReply(c.Do(ctx, "PATCH", "/"+path+"/"+in.ID, nil, in.Body, &saved), &saved)
	})
}
func mutationReply(err error, v any) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return fail(err)
	}
	return result(v)
}
