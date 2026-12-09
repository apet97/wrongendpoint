package configuration

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/apet97/wrongendpoint/pkg/api"
)

// PortableMock is the portable subset of reviewed mock producer definitions. Tokens,
// recorded requests, scenario state, templates and outbound actions are local.
type PortableMock struct {
	Name        string             `json:"name"`
	Description string             `json:"description,omitempty"`
	Rules       []PortableMockRule `json:"rules"`
}

type PortableMockRule struct {
	Name        string `json:"name"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	Body        string `json:"body,omitempty"`
}

var staticMockPath = regexp.MustCompile(`^/[A-Za-z0-9_./-]{0,127}$`)

func (m PortableMock) valid() bool {
	if !validName(m.Name) || len(m.Description) > 1000 || len(m.Rules) == 0 || len(m.Rules) > 25 {
		return false
	}
	paths := make(map[string]bool)
	names := make(map[string]bool)
	for _, r := range m.Rules {
		key := r.Method + " " + r.Path
		if !r.valid() || paths[key] || names[r.Name] {
			return false
		}
		paths[key], names[r.Name] = true, true
	}
	return true
}

func (r PortableMockRule) valid() bool {
	return validName(r.Name) && (r.Method == "GET" || r.Method == "HEAD") &&
		staticMockPath.MatchString(r.Path) && !strings.Contains(r.Path, "//") && !strings.Contains(r.Path, "..") &&
		r.Status >= 200 && r.Status <= 599 && len(r.Body) <= 8192 &&
		(r.ContentType == "text/plain" || (r.ContentType == "application/json" && json.Valid([]byte(r.Body))))
}

func (r PortableMockRule) Materialize(id string) api.MockRule {
	return api.MockRule{MockID: id, Name: r.Name, Enabled: true, Method: r.Method, Path: r.Path, SequenceMode: "cycle",
		Responses: []api.MockResponse{{Status: r.Status, Body: r.Body, Headers: map[string]string{"Content-Type": r.ContentType}}}}
}

func ProjectMockRule(r api.MockRule) (PortableMockRule, bool) {
	if !r.Enabled || len(r.Responses) != 1 || r.Transition != nil ||
		r.Conditions.Count() != 0 {
		return PortableMockRule{}, false
	}
	v := r.Responses[0]
	if v.Template || v.DelayMs != 0 || (v.Fault != "" && v.Fault != "none") || v.JSON != nil || len(v.Headers) != 1 {
		return PortableMockRule{}, false
	}
	out := PortableMockRule{Name: r.Name, Method: r.Method, Path: r.Path, Status: v.Status, Body: v.Body}
	for name, value := range v.Headers {
		if !strings.EqualFold(name, "Content-Type") {
			return PortableMockRule{}, false
		}
		out.ContentType = value
	}
	return out, out.valid()
}
