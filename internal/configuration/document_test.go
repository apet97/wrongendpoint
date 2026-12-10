package configuration

import (
	"encoding/json"
	"testing"
)

func TestConfigPlanDocumentCanonicalization(t *testing.T) {
	yaml := `version: 1
auth_profiles:
  - name: shared
    credential: Receiver
    destination: Orders
    action: http_client.run
http_requests:
  - {name: Z, destination: Orders, method: HEAD, auth_profile: shared}
  - {name: A, destination: Orders, method: GET, auth_profile: shared}
`
	a, err := Parse(yaml)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse(string(raw))
	if err != nil || Digest(a) != Digest(b) || a.Requests[0].Name != "A" {
		t.Fatalf("unstable canonical configuration: %v", err)
	}
	for _, invalid := range []string{
		"version: 1\nversion: 1", "version: 1\n---\nversion: 1",
		"version: 1\nauth_profiles: &all [*all]",
		"version: 1\nauth_profiles: [{name: shared, credential: Receiver, destination: Orders, action: http_client.run, token: canary}]",
		"version: 1\nhttp_requests: [{name: A, destination: Orders, method: GET, auth_profile: A}]",
	} {
		if _, err := Parse(invalid); err == nil {
			t.Fatal("accepted an invalid document")
		}
	}
}
