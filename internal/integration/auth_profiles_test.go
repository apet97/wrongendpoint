package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestAuthProfileCredentialLifecycleAndProjection(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.DestinationVerification = "required" }})
	var code, credential atomic.Value
	var requests, receiverStatus atomic.Int32
	receiverStatus.Store(401)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", code.Load().(string))
			w.WriteHeader(204)
			return
		}
		requests.Add(1)
		got := r.Header.Get("Authorization")
		if got != credential.Load().(string) {
			t.Error("receiver did not get the pinned credential")
		}
		w.Header().Set("X-Echo", got)
		w.WriteHeader(int(receiverStatus.Load()))
		_, _ = w.Write([]byte(`{"detail":{"ordinary":"` + got + `"}}`))
	}))
	defer sink.Close()
	destination := f.destination("profile sink", sink.URL+"/hooks", nil)
	dp := "/destinations/" + destination
	code.Store(f.c.Get(dp).Want(200).Str("verification_code"))
	f.c.Post(dp+"/verify", nil).Want(200)
	env := f.c.Post("/environments", map[string]string{"name": "Staging"}).Want(201).Str("id")
	otherEnv := f.c.Post("/environments", map[string]string{"name": "Production"}).Want(201).Str("id")
	auth := func(token string) map[string]string { return map[string]string{"type": "bearer", "token": token} }
	secret := f.c.Post("/environment-secrets", map[string]any{"environment_id": env, "name": "Receiver credential", "auth": auth("first-test-credential")}).Want(201)
	reference := secret.Str("id")
	profile := map[string]any{"name": "Receiver", "environment_id": otherEnv, "secret_id": reference, "secret_revision": 1, "origin": sink.URL}
	f.c.Post("/auth-profiles", profile).Want(404)
	profile["environment_id"] = env
	id := f.c.Post("/auth-profiles", profile).Want(201).Str("id")
	for _, route := range []string{"/auth-profiles", "/environment-secrets"} {
		r := f.c.Get(route).Want(200)
		var items []map[string]any
		r.JSON(&items)
		if len(items) != 1 || bytes.Contains(r.Raw, []byte("first-test-credential")) {
			t.Fatalf("unexpected credential projection on %s", route)
		}
	}
	path := "/auth-profiles/" + id
	input := map[string]any{"destination_id": destination, "revision": 1}
	denied := f.c.Post("/tokens", map[string]any{"name": "missing use grant", "scopes": []string{"destinations:write"}}).Want(201).Str("secret")
	withUse := f.c.Post("/tokens", map[string]any{"name": "profile user", "scopes": []string{"destinations:write", "auth-profiles:use"}}).Want(201).Str("secret")
	noUse := f.c.WithToken(denied)
	noUse.Headers = map[string]string{"Idempotency-Key": "profile-fixture-request-denied"}
	noUse.Post(path+"/test-destination", input).Want(403)
	use := f.c.WithToken(withUse)
	use.Headers = map[string]string{"Idempotency-Key": "profile-fixture-request-1"}
	credential.Store("Bearer first-test-credential")
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_profile_test_audit CHECK (action<>'auth_profile.test') NOT VALID`)
	use.Post(path+"/test-destination", input).Want(503)
	if requests.Load() != 0 {
		t.Fatal("receiver was contacted without the use grant and successful audit")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_profile_test_audit`)
	test := use.Post(path+"/test-destination", input).Want(200)
	if test.Str("outcome") != "protected" || bytes.Contains(test.Raw, []byte("first-test-credential")) || test.Str("id") == "" {
		t.Fatal("use-only actor obtained receiver output")
	}
	diagnosticPath := "/effects/" + test.Str("id") + "/diagnostic"
	use.Get(diagnosticPath).Want(403)
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_profile_diagnostic CHECK (action<>'auth_profile.receiver_diagnose') NOT VALID`)
	f.c.Get(diagnosticPath).Want(503)
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_profile_diagnostic`)
	if got := f.c.Get(diagnosticPath).Want(200); got.Str("result") != "authentication_rejected" || got.Map()["http_status"] != float64(401) {
		t.Fatal("credential rejection was not classified")
	}
	if recovered := use.Post(path+"/test-destination", input).Want(200); recovered.Str("id") != test.Str("id") || recovered.Str("outcome") != "protected" {
		t.Fatal("same-key recovery did not preserve the protected rejection")
	}
	f.c.Post("/environment-secrets/"+reference+"/rotate", map[string]any{"revision": 1, "auth": auth("replacement-test-credential")}).Want(200)
	use.Headers["Idempotency-Key"] = "profile-fixture-request-2"
	use.Post(path+"/test-destination", input).Want(404)
	profile["secret_revision"], profile["revision"] = 2, 1
	profile["name"] = "Updated receiver"
	f.c.Patch(path, profile).Want(200)
	input["revision"] = 2
	credential.Store("Bearer replacement-test-credential")
	receiverStatus.Store(500)
	failed := use.Post(path+"/test-destination", input).Want(200)
	if got := f.c.Get("/effects/" + failed.Str("id") + "/diagnostic").Want(200); got.Str("result") != "receiver_error" || got.Map()["http_status"] != float64(500) {
		t.Fatal("receiver failure was not classified")
	}
	if got := use.Post(path+"/test-destination", input).Want(200); got.Str("id") != failed.Str("id") {
		t.Fatal("receiver failure recovery repeated the effect")
	}
	f.c.Post(path+"/revoke", map[string]int{"revision": 2}).Want(200)
	input["revision"] = 3
	use.Headers["Idempotency-Key"] = "profile-fixture-request-3"
	use.Post(path+"/test-destination", input).Want(404)
	if requests.Load() != 2 {
		t.Fatalf("received %d scoped requests, expected two", requests.Load())
	}
	if countRows(f, `SELECT count(*) FROM destination_state WHERE destination_id=$1 AND last_success_at IS NOT NULL`, destination) != 0 {
		t.Fatal("protected profile diagnostics changed production destination health")
	}
}

func TestPortableLiteralCredentialReferences(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	env := f.c.Post("/environments", map[string]string{"name": "Portable staging"}).Want(201).Str("id")
	const privateValue = "fixture-portable-excluded-literal"
	ref := f.c.Post("/environment-secrets", map[string]any{"name": "Receiver", "environment_id": env,
		"auth": map[string]string{"type": "header", "header": "X-Key", "value": privateValue}}).Want(201).Str("id")
	url := newSink(t).URL
	p := f.c.Post("/auth-profiles", map[string]any{"name": "Receiver profile", "origin": url, "environment_id": env,
		"secret_id": ref, "secret_revision": 1}).Want(201).Str("id")
	f.destination("Legacy receiver", url+"/hook?private="+privateValue, nil)
	mock := f.c.Post("/mocks", map[string]string{"name": "Legacy mock"}).Want(201).Str("id")
	f.c.Post("/mocks/"+mock+"/rules", map[string]any{"name": "Legacy template", "method": "GET", "path": "/",
		"responses": []map[string]any{{"status": 200, "body": privateValue}}}).Want(201)
	raw := f.c.Get("/export?type=portable_credentials").Want(200).Raw
	for _, expected := range []string{`"credential_reference"`, `"auth_profile"`, env, ref, p, `"complete":true`} {
		if !bytes.Contains(raw, []byte(expected)) {
			t.Fatalf("portable export missing %s", expected)
		}
	}
	if bytes.Contains(raw, []byte(privateValue)) || bytes.Contains(raw, []byte("Legacy receiver")) || bytes.Contains(raw, []byte("Legacy template")) {
		t.Fatal("an unreviewed literal entered the portable export")
	}
}

func TestPortableLiteralReviewBindsExportToExactConfiguration(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	mock := f.c.Post("/mocks", map[string]string{"name": "Portable mock"}).Want(201)
	mockID := mock.Str("id")
	rules := "/mocks/" + mockID + "/rules"
	rule := f.c.Post(rules, map[string]any{"name": "catalog", "method": "GET", "path": "/records/{id}",
		"responses": []map[string]any{{"status": 203, "body": "public-{{ params.id }}", "template": true}}}).Want(201).Str("id")
	path := "/portable-reviews/mock_rule/" + rule + "?parent_id=" + mockID
	preview := f.c.Get(path).Want(200)
	grant := map[string]string{"fingerprint": preview.Str("fingerprint")}
	reviewer := f.c.Post("/tokens", map[string]any{"name": "unscoped reviewer", "scopes": []string{"portable:review"}}).Want(201).Str("secret")
	f.c.WithToken(reviewer).Get(path).Want(403)
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT deny_portable_audit CHECK(action<>'portable.approve') NOT VALID`)
	f.c.Do(http.MethodPut, path, grant).Want(503)
	if countRows(f, `SELECT count(*) FROM portable_reviews`) != 0 {
		t.Fatal("configuration was approved without audit")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT deny_portable_audit`)
	f.c.Do(http.MethodPut, path, grant).Want(204)
	approved := f.c.Get("/export?type=portable_credentials").Want(200).Raw
	var restored api.MockRuleInput
	for _, line := range bytes.Split(bytes.TrimSpace(approved), []byte("\n")) {
		var rec struct {
			Kind string          `json:"kind"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Kind == "mock_rule" {
			if err := json.Unmarshal(rec.Data, &restored); err != nil {
				t.Fatal(err)
			}
		}
	}
	if restored.Path == "" || bytes.Contains(approved, []byte(mock.Str("token"))) {
		t.Fatal("reviewed configuration was absent or included a capture credential")
	}
	f.c.Patch(rules+"/"+rule, map[string]any{"responses": []map[string]any{{"status": 203, "body": "unreviewed-private-replacement"}}}).Want(200)
	f.c.Do(http.MethodPut, path, grant).Want(409)
	changed := f.c.Get("/export?type=portable_credentials").Want(200).Raw
	if bytes.Contains(changed, []byte("mock_rule")) || bytes.Contains(changed, []byte("unreviewed-private-replacement")) {
		t.Fatal("changed literals entered export using stale approval")
	}
	f.c.Delete(path).Want(204)
	f.c.Workspace = f.c.Post("/workspaces", map[string]string{"name": "Portable restore"}).Want(201).Str("id")
	other := f.c.Post("/mocks", map[string]string{"name": "Restored"}).Want(201)
	f.c.Post("/mocks/"+other.Str("id")+"/rules", restored).Want(201)
	resp, body := raw(t, "GET", other.Str("url")+"/records/item", nil, nil)
	if resp.StatusCode != 203 || string(body) != "public-item" {
		t.Fatal("reviewed mock template did not survive actual export and restore")
	}
}
