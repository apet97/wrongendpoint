package testkit

import (
	"testing"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestSuiteFixtureRejectsVolatilityAndExcessWork(t *testing.T) {
	c := api.SuiteCase{Name: "verify", TestCaseID: ids.New(), Assert: "now() > timestamp(0)"}
	if _, err := CompileSuite(api.TestSuiteDefinition{Cases: []api.SuiteCase{c}}); err == nil {
		t.Fatal("a volatile assertion was accepted")
	}
	c.Assert = "body.id == pinned.parameters.id"
	c.Body = "uuid()"
	if _, err := CompileSuite(api.TestSuiteDefinition{Cases: []api.SuiteCase{c}}); err == nil {
		t.Fatal("a volatile body expression was accepted")
	}
	c.Body = "{'id': pinned.parameters.id}"
	program, err := CompileSuite(api.TestSuiteDefinition{Cases: []api.SuiteCase{c}})
	if err != nil {
		t.Fatal(err)
	}
	body, err := SuiteBody(t.Context(), program[0].Body, map[string]any{"parameters": map[string]any{"id": "stable"}})
	if err != nil || body != `{"id":"stable"}` {
		t.Fatalf("strict fixture produced %q, %v", body, err)
	}
	rows := make([]api.TestMatrixRow, 16)
	if _, err := CompileSuite(api.TestSuiteDefinition{Cases: []api.SuiteCase{c, c, c}, Rows: rows}); err == nil {
		t.Fatal("matrix exceeded the shared case allowance")
	}
}

func TestSuiteSnapshotRequiresCompleteUnprotectedJSON(t *testing.T) {
	body := api.EventBody{Encoding: "utf8", Data: `{ "z": true, "n": 4 }`}
	r := &api.TestRun{Response: &api.TestResponse{Body: body}}
	document, digest, ok := CanonicalSuiteSnapshot(r)
	if !ok || document != `{"n":4,"z":true}` || len(digest) != 64 {
		t.Fatalf("canonical document was %q", document)
	}
	r.Response.Body.Data = document
	if _, sha, ok := CanonicalSuiteSnapshot(r); !ok || sha != digest {
		t.Fatal("formatting changed the digest")
	}
	r.ResponseProtected = true
	if got, sha, ok := CanonicalSuiteSnapshot(r); ok || got != "" || sha != "" {
		t.Fatal("protected receiver bytes became a snapshot candidate")
	}
	r.ResponseProtected, r.Response.Body.Truncated = false, true
	if _, _, ok := CanonicalSuiteSnapshot(r); ok {
		t.Fatal("a truncated response yielded a snapshot")
	}
}
