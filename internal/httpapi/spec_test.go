package httpapi

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/apet97/wrongendpoint/internal/auth"
)

func TestOpenAPIDocumentIsCurrent(t *testing.T) {
	want, err := Spec(false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatal("api/openapi.yaml is out of date; run `make openapi` and commit the result")
	}
}

func TestOpenAPIDocumentShape(t *testing.T) {
	raw, err := Spec(true)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		OpenAPI string `json:"openapi"`
		Paths   map[string]map[string]struct {
			OperationID string                `json:"operationId"`
			Summary     string                `json:"summary"`
			Description string                `json:"description"`
			Tags        []string              `json:"tags"`
			Security    []map[string][]string `json:"security"`
			Responses   map[string]any        `json:"responses"`
		} `json:"paths"`
		Components struct {
			SecuritySchemes map[string]any `json:"securitySchemes"`
			Schemas         map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(doc.OpenAPI, "3.1") {
		t.Fatalf("the contract must be OpenAPI 3.1, got %s", doc.OpenAPI)
	}
	schemes := []string{"bearerAuth", "sessionCookie", "subscriberCapability", "tunnelEnrollment", "tunnelSession"}
	if len(doc.Components.SecuritySchemes) != len(schemes) {
		t.Fatalf("unexpected security scheme inventory: %v", doc.Components.SecuritySchemes)
	}
	for _, scheme := range schemes {
		if doc.Components.SecuritySchemes[scheme] == nil {
			t.Errorf("missing security scheme %s", scheme)
		}
	}
	seen := map[string]bool{}
	kebab := regexp.MustCompile(`^[a-z]+(-[a-z0-9]+)+$`)
	n := 0
	for path, item := range doc.Paths {
		for method, op := range item {
			n++
			if !kebab.MatchString(op.OperationID) || seen[op.OperationID] {
				t.Errorf("%s %s: operationId %q must be unique kebab-case", method, path, op.OperationID)
			}
			seen[op.OperationID] = true
			if op.Summary == "" || len(op.Tags) != 1 {
				t.Errorf("%s: summary and exactly one tag are required", op.OperationID)
			}
			if len(op.Responses) == 0 {
				t.Errorf("%s: no responses documented", op.OperationID)
			}
			if strings.Contains(path, "_") && !strings.Contains(path, "{") {
				t.Errorf("%s: paths use kebab-case", path)
			}
		}
	}
	if n < 90 {
		t.Fatalf("expected the full API surface, found %d operations", n)
	}
	for _, name := range []string{"Endpoint", "EventDetail", "Delivery", "DeliveryDetail", "Replay", "Mock", "MockRule", "TestCase", "TestRun", "Error", "Overview", "VerificationPolicy", "RouteFilter", "RouteTransform"} {
		if doc.Components.Schemas[name] == nil {
			t.Errorf("schema %s is missing", name)
		}
	}
}

func TestGeneratedAgentGuideIsCurrent(t *testing.T) {
	doc, err := os.ReadFile("../../api/llms.txt")
	if err != nil || string(doc) != SpecServer().AgentGuide() {
		t.Fatal("api/llms.txt is out of date; run make openapi")
	}
}

func TestEveryOperationDeclaresPermission(t *testing.T) {
	s := SpecServer()
	selfService := map[string]bool{"create-token": true, "revoke-token": true, "rotate-token": true, "remove-member": true}
	for _, op := range s.Operations() {
		p := op.Perm
		switch {
		case p.Capability != "":
			prefix := map[string]string{"subscriberCapability": "/subscriber-portal", "tunnelEnrollment": "/tunnel-agent/", "tunnelSession": "/tunnel-agent/"}[p.Capability]
			if prefix == "" || !strings.HasPrefix(op.Path, prefix) {
				t.Errorf("%s uses an unexpected capability", op.ID)
			}
		case p.Public:
			if !strings.HasPrefix(op.Path, "/auth/") && !strings.HasPrefix(op.Path, "/invitations/") && op.Path != "/instance" && op.ID != "get-shared-capture" {
				t.Errorf("%s is public but is not an authentication operation", op.ID)
			}
		case p.Account:
		default:
			if !auth.ValidRole(p.Role) {
				t.Errorf("%s has no valid minimum role", op.ID)
			}
			if p.Scope != "" && !auth.ValidScope(p.Scope) {
				t.Errorf("%s requires unknown scope %q", op.ID, p.Scope)
			}
			selfDiscovery := op.ID == "get-permissions" && op.Method == "GET" && op.Path == "/me/permissions" && p.Role == "viewer"
			if p.Scope == "" && op.ID != "get-workspace" && !selfDiscovery {
				t.Errorf("%s has no scope", op.ID)
			}
			write := op.Method != "GET"
			readOnlyPost := map[string]bool{"preview-contract-event": true, "preview-route": true, "preview-mapping": true, "validate-schema": true, "infer-event-schema": true, "verify-mock-requests": true}
			if write && p.Role == "viewer" && !selfService[op.ID] && !readOnlyPost[op.ID] {
				t.Errorf("%s changes state but is open to the read-only role", op.ID)
			}
			if write && strings.HasSuffix(p.Scope, ":read") && !readOnlyPost[op.ID] && op.ID != "verify-event" {
				t.Errorf("%s changes state but only needs a read scope", op.ID)
			}
		}
	}
}
