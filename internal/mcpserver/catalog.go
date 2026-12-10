package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/apet97/wrongendpoint/pkg/client"
)

// collection is one read-only REST list the generic catalog tools may relay.
// Only fixed paths are reachable; a caller cannot name an arbitrary API path.
type collection struct {
	Path      string // list path, also the prefix of the item path
	Operation string // list operation ID used for permission discovery
	Item      string // get operation ID when GET Path/{id} exists
	// Untrusted marks collections whose items hold captured, caller- or
	// receiver-controlled strings: client results, proxy exchanges, test and
	// performance results, replay notes and filters, monitor observation reasons,
	// alert messages, incident entries and delivery errors.
	Untrusted bool
}

var collections = map[string]collection{
	"http-client/collections": {Path: "/http-client/collections", Operation: "list-client-collections"},
	"http-client/runs":        {Path: "/http-client/runs", Operation: "list-client-runs", Untrusted: true},
	"proxy/routes":            {Path: "/proxy/routes", Operation: "list-proxy-routes", Item: "get-proxy-route"},
	"proxy/exchanges":         {Path: "/proxy/exchanges", Item: "get-proxy-exchange", Untrusted: true},
	"mocks":                   {Path: "/mocks", Operation: "list-mocks", Item: "get-mock"},
	"tunnels":                 {Path: "/tunnels", Operation: "list-named-tunnels"},
	"workflows":               {Path: "/workflows", Operation: "list-workflows"},
	"gateway/groups":          {Path: "/gateway/groups", Operation: "list-gateway-groups"},
	"gateway/holds":           {Path: "/gateway/holds", Operation: "list-gateway-holds"},
	"gateway/dispositions":    {Path: "/gateway/dispositions", Operation: "list-gateway-dispositions"},
	"routes":                  {Path: "/routes", Operation: "list-routes", Item: "get-route"},
	"destinations":            {Path: "/destinations", Operation: "list-destinations", Item: "get-destination"},
	"endpoints":               {Path: "/endpoints", Operation: "list-endpoints", Item: "get-endpoint"},
	"publishers":              {Path: "/publishers", Operation: "list-publishers"},
	"connectors":              {Path: "/connectors", Operation: "list-connectors", Item: "get-connector"},
	"connector-actions":       {Path: "/connector-actions", Operation: "list-connector-actions"},
	"schedules":               {Path: "/schedules", Operation: "list-schedules"},
	"test-cases":              {Path: "/test-cases", Operation: "list-test-cases", Item: "get-test-case"},
	"test-suites":             {Path: "/test-suites", Operation: "list-test-suites"},
	"test-runs":               {Path: "/test-runs", Operation: "list-test-runs", Item: "get-test-run", Untrusted: true},
	"contracts":               {Path: "/contracts", Operation: "list-customer-contracts", Item: "get-customer-contract"},
	"performance/profiles":    {Path: "/performance/profiles", Operation: "list-performance-profiles", Item: "get-performance-profile"},
	"performance/runs":        {Path: "/performance/runs", Item: "get-performance-run", Untrusted: true},
	"replays":                 {Path: "/replays", Operation: "list-replays", Item: "get-replay", Untrusted: true},
	"monitors":                {Path: "/monitors", Operation: "list-monitors", Untrusted: true},
	"alert-rules":             {Path: "/alert-rules", Operation: "list-alert-rules", Item: "get-alert-rule"},
	"alert-history":           {Path: "/alert-history", Operation: "list-alert-history", Untrusted: true},
	"incidents":               {Path: "/incidents", Operation: "list-incidents", Untrusted: true},
	"deliveries":              {Path: "/deliveries", Operation: "list-deliveries", Item: "get-delivery", Untrusted: true},
	"effects/held":            {Path: "/effects/held", Operation: "list-held-receiver-operations"},
	"environments":            {Path: "/environments", Operation: "list-environments"},
	"environment-secrets":     {Path: "/environment-secrets", Operation: "list-environment-secrets"},
	"auth-profiles":           {Path: "/auth-profiles", Operation: "list-auth-profiles"},
	"projects":                {Path: "/projects", Operation: "list-projects", Item: "get-project"},
	"mapping-profiles":        {Path: "/mapping-profiles", Operation: "list-mapping-profiles", Item: "get-mapping-profile"},
	"audit-log":               {Path: "/audit-log", Operation: "list-audit-log"},
	"workspace/members":       {Path: "/workspace/members", Operation: "list-members"},
}

// destination is one entry of the product navigation. Tools and collections
// name the MCP surface that covers it; the REST operations decide access.
type destination struct {
	Name        string   `json:"name"`
	Tools       []string `json:"tools"`
	Collections []string `json:"collections"`
}

type section struct {
	Name         string        `json:"name"`
	Destinations []destination `json:"destinations"`
}

// Tokens, sessions, enrollment and identity factors are deliberately absent:
// they are not agent context and are excluded from the catalog.
var catalog = []section{
	{"Develop", []destination{
		{"Inbox", []string{"list_events", "get_event", "compare_events", "wait_for_event", "get_event_context", "evaluate_event", "send_test_event"}, []string{"endpoints"}},
		{"HTTP Client", nil, []string{"http-client/collections", "http-client/runs"}},
		{"Proxy", nil, []string{"proxy/routes", "proxy/exchanges"}},
		{"Mocks", []string{"get_mocks", "create_mock", "add_mock_rule"}, []string{"mocks"}},
		{"Tunnels", nil, []string{"tunnels"}},
	}},
	{"Automate", []destination{
		{"Workflows", nil, []string{"workflows"}},
		{"Gateway", []string{"list_destinations", "create_destination", "update_destination", "create_route", "update_route", "list_deliveries", "get_delivery", "diagnose_delivery", "retry_delivery"}, []string{"routes", "destinations", "gateway/groups", "gateway/holds", "gateway/dispositions"}},
		{"Publishing", nil, []string{"publishers"}},
		{"Connectors", nil, []string{"connectors", "connector-actions"}},
		{"Schedules", nil, []string{"schedules"}},
	}},
	{"Verify", []destination{
		{"Tests", []string{"list_tests", "run_tests", "create_test_case"}, []string{"test-cases", "test-suites", "test-runs"}},
		{"Contracts", nil, []string{"contracts"}},
		{"Performance", nil, []string{"performance/profiles", "performance/runs"}},
		{"Replay", []string{"replay"}, []string{"replays"}},
	}},
	{"Operate", []destination{
		{"Monitoring", nil, []string{"monitors", "alert-rules", "alert-history"}},
		{"Queues", []string{"list_deliveries", "get_overview"}, []string{"deliveries", "effects/held"}},
		{"Incidents", nil, []string{"incidents"}},
		{"Analytics", []string{"get_overview"}, nil},
	}},
	{"Manage", []destination{
		{"Environments", nil, []string{"environments"}},
		{"Secrets", nil, []string{"environment-secrets", "auth-profiles"}},
		{"Configuration", []string{"export_configuration"}, []string{"projects", "mapping-profiles"}},
		{"Administration", []string{"get_permissions"}, []string{"audit-log", "workspace/members"}},
	}},
}

func collectionNames() []string {
	names := make([]string, 0, len(collections))
	for n := range collections {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

func capabilities(ctx context.Context, c *client.Client) (map[string]any, error) {
	perms, err := c.Permissions(ctx)
	if err != nil {
		return nil, err
	}
	type coll struct {
		Name         string `json:"name"`
		Readable     bool   `json:"readable"`
		ItemReadable bool   `json:"item_readable"`
	}
	type dest struct {
		Name        string   `json:"name"`
		Tools       []string `json:"tools"`
		Collections []coll   `json:"collections"`
	}
	type sect struct {
		Name         string `json:"name"`
		Destinations []dest `json:"destinations"`
	}
	allowed := func(op string) bool { return op != "" && slices.Contains(perms.OperationIDs, op) }
	out := make([]sect, 0, len(catalog))
	for _, s := range catalog {
		ds := make([]dest, 0, len(s.Destinations))
		for _, d := range s.Destinations {
			cs := make([]coll, 0, len(d.Collections))
			for _, n := range d.Collections {
				m := collections[n]
				cs = append(cs, coll{n, allowed(m.Operation), allowed(m.Item)})
			}
			ds = append(ds, dest{d.Name, slices.Concat(d.Tools, []string{"list_resources", "get_resource"}), cs})
		}
		out = append(out, sect{s.Name, ds})
	}
	return map[string]any{"role": perms.Role, "sections": out,
		"note": "readable reflects role and scope only; resource state and input constraints still apply. Mutations need a preview and an independent approval."}, nil
}

func addCatalogTools(g *tools) {
	s, c := g.s, g.c
	addTool(s, newTool("get_capabilities", "Map the 5 product sections and 22 destinations to MCP tools and readable collections for these credentials.", readOnly),
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			v, err := capabilities(ctx, c)
			if err != nil {
				return fail(err)
			}
			return result(v)
		})
	s.AddResource(&mcp.Resource{Name: "capabilities", URI: "wrongendpoint://capabilities", MIMEType: "application/json", Description: "Product sections, destinations, tools and readable collections for these credentials"},
		func(ctx context.Context, r *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			v, err := capabilities(ctx, c)
			if err != nil {
				return nil, errors.New(describe(err))
			}
			return resourceText(r.Params.URI, v, replyOpts{})
		})

	type listIn struct {
		Collection string `json:"collection" jsonschema:"collection name from get_capabilities, for example workflows, monitors or http-client/runs"`
		Cursor     string `json:"cursor,omitempty" jsonschema:"next_cursor of a previous call"`
	}
	addTool(s, newTool("list_resources", "List one product collection (bounded to 50 items). Credential-like values are withheld; captured content is fenced as untrusted.", readOnly),
		func(ctx context.Context, _ *mcp.CallToolRequest, in listIn) (*mcp.CallToolResult, any, error) {
			m, ok := collections[in.Collection]
			if !ok || m.Operation == "" {
				return fail(fmt.Errorf("unknown or item-only collection %q; listable collections come from get_capabilities", in.Collection))
			}
			var q url.Values
			if in.Cursor != "" {
				q = url.Values{"cursor": {in.Cursor}}
			}
			var raw any
			if err := c.Do(ctx, "GET", m.Path, q, nil, &raw); err != nil {
				return fail(err)
			}
			out := map[string]any{"collection": in.Collection}
			switch v := raw.(type) {
			case map[string]any:
				if items, ok := v["items"].([]any); ok {
					out["items"], out["has_more"], out["next_cursor"] = items, v["has_more"], v["next_cursor"]
				} else {
					out["items"] = []any{v}
				}
			case []any:
				out["items"] = v
			default:
				out["items"] = []any{}
			}
			if items := out["items"].([]any); len(items) > maxItems {
				out["items"], out["items_truncated"] = items[:maxItems], true
			}
			return catalogReply(out, m.Untrusted, "items")
		})

	type getIn struct {
		Collection string `json:"collection" jsonschema:"collection name with item_readable=true in get_capabilities"`
		ID         string `json:"id" jsonschema:"resource identifier"`
	}
	addTool(s, newTool("get_resource", "Read one resource of a product collection. Credential-like values are withheld; captured content is fenced as untrusted.", readOnly),
		func(ctx context.Context, _ *mcp.CallToolRequest, in getIn) (*mcp.CallToolResult, any, error) {
			m, ok := collections[in.Collection]
			if !ok || m.Item == "" {
				return fail(fmt.Errorf("collection %q has no item reads; see get_capabilities", in.Collection))
			}
			if !ids.Valid(in.ID) {
				return fail(errors.New("id must be a resource identifier"))
			}
			var raw any
			if err := c.Do(ctx, "GET", m.Path+"/"+in.ID, nil, nil, &raw); err != nil {
				return fail(err)
			}
			return catalogReply(map[string]any{"collection": in.Collection, "id": in.ID, "resource": raw}, m.Untrusted, "resource")
		})

	type evalIn struct {
		Kind             string         `json:"kind" jsonschema:"route_preview, schema_validate or schema_infer"`
		EventID          string         `json:"event_id" jsonschema:"captured event to evaluate"`
		RouteID          string         `json:"route_id,omitempty" jsonschema:"route_preview: saved route to evaluate"`
		DestinationID    string         `json:"destination_id,omitempty" jsonschema:"route_preview: destination to render the request for"`
		FilterExpression string         `json:"filter_expression,omitempty" jsonschema:"route_preview: unsaved CEL filter"`
		BodyExpression   string         `json:"body_expression,omitempty" jsonschema:"route_preview: unsaved CEL body transform"`
		Schema           map[string]any `json:"schema,omitempty" jsonschema:"schema_validate: JSON Schema (draft 2020-12)"`
	}
	addTool(s, newTool("evaluate_event", "Evaluate a route, schema validation or schema inference against the visible (use-only) projection of a captured event. Never evaluates original protected values; hidden-field changes cannot change the result.", readOnly),
		func(ctx context.Context, _ *mcp.CallToolRequest, in evalIn) (*mcp.CallToolResult, any, error) {
			if !ids.Valid(in.EventID) {
				return fail(errors.New("event_id must be an event ID"))
			}
			for _, id := range []string{in.RouteID, in.DestinationID} {
				if id != "" && !ids.Valid(id) {
					return fail(errors.New("route_id and destination_id must be identifiers"))
				}
			}
			var path string
			var body any
			switch in.Kind {
			case "route_preview":
				b := api.RoutePreviewInput{EventID: in.EventID, RouteID: in.RouteID, DestinationID: in.DestinationID}
				if in.FilterExpression != "" {
					b.Filter = &rules.Filter{Expression: in.FilterExpression}
				}
				if in.BodyExpression != "" {
					b.Transform = &rules.Transform{BodyExpression: in.BodyExpression}
				}
				path, body = "/routes/preview", b
			case "schema_validate":
				if in.Schema == nil {
					return fail(errors.New("schema_validate requires schema"))
				}
				path, body = "/schema/validate", api.SchemaValidateInput{EventID: in.EventID, Schema: in.Schema}
			case "schema_infer":
				path, body = "/schema/infer", map[string]string{"event_id": in.EventID}
			default:
				return fail(errors.New("kind must be route_preview, schema_validate or schema_infer"))
			}
			var raw map[string]any
			if err := c.Do(ctx, "POST", path, nil, body, &raw); err != nil {
				return fail(err)
			}
			return untrustedResult(map[string]any{"kind": in.Kind, "projection": "use_only", "result": raw}, "result")
		})
}

func catalogReply(v map[string]any, captured bool, field string) (*mcp.CallToolResult, any, error) {
	o := replyOpts{credentials: true}
	if captured {
		o.untrusted = &untrusted{Fields: []string{field}}
	}
	return reply(v, o)
}
