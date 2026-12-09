package integration

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/configuration"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

const portableFixture = `version: 1
auth_profiles:
  - {name: shared, destination: Orders, credential: Receiver, action: http_client.run}
http_requests:
  - {name: List, destination: Orders, method: GET, auth_profile: shared}
  - {name: Probe, destination: Orders, method: HEAD, auth_profile: shared}
`

const portableSecret = "m10-credential-canary"

func createConfigEnvironment(f *fixture, name string) (env, secret string) {
	env = f.c.Post("/environments", map[string]string{"name": name}).Want(201).Str("id")
	secret = f.c.Post("/environment-secrets", map[string]any{"environment_id": env, "name": "Receiver",
		"auth": map[string]string{"type": "bearer", "token": portableSecret + "-" + name}}).Want(201).Str("id")
	return
}

func configBase(env string) string { return "/environments/" + env + "/configuration" }

func reviewedConfig(c *testutil.Client, path string, input map[string]any) map[string]any {
	r := c.Post(path+"/plan", input).Want(200)
	body := map[string]any{"digest": r.Str("digest"), "approval": r.Str("approval")}
	for k, v := range input {
		body[k] = v
	}
	return body
}

func configApplyClient(c *testutil.Client, key string) *testutil.Client {
	copy := *c
	copy.Headers = map[string]string{"Idempotency-Key": key}
	return &copy
}

func TestConfigPlanAndAuthProfilePortability(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	sink := newSink(t)
	f.destination("Orders", sink.URL+"/local-only-query?value="+portableSecret, nil)
	env, _ := createConfigEnvironment(f, "Sandbox")
	path := configBase(env)
	d, err := configuration.Parse(portableFixture)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	yaml := f.c.Post(path+"/plan", map[string]string{"document": portableFixture}).Want(200)
	jsonPlan := f.c.Post(path+"/plan", map[string]string{"document": string(canonical)}).Want(200)
	if yaml.Str("digest") != jsonPlan.Str("digest") || len(yaml.Map()["changes"].([]any)) != 3 {
		t.Fatal("equivalent plans disagree")
	}
	token := f.c.Post("/tokens", map[string]any{"name": "configuration without resource access", "scopes": []string{"workspace:admin"}}).Want(201).Str("secret")
	f.c.WithToken(token).Post(path+"/plan", map[string]string{"document": portableFixture}).Want(403)
	f.c.Post(path+"/plan", map[string]string{"document": strings.Replace(portableFixture, "credential: Receiver", "credential: Missing", 1)}).Want(422)
	f.c.Post(path+"/plan", map[string]string{"document": strings.Replace(portableFixture, "auth_profile: shared", "auth_profile: List", 1)}).Want(422)
	body := reviewedConfig(f.c, path, map[string]any{"document": portableFixture})
	configApplyClient(f.c, "first").Post(path+"/apply", body).Want(200)
	if countRows(f, `SELECT count(DISTINCT profile_id) FROM client_requests WHERE definition->>'environment_id'=$1`, env) != 1 ||
		countRows(f, `SELECT count(*) FROM client_requests WHERE definition->>'environment_id'=$1 AND profile_id IS NOT NULL`, env) != 2 {
		t.Fatal("saved requests did not share one live profile reference")
	}
	repeat := f.c.Post(path+"/plan", map[string]string{"document": portableFixture}).Want(200)
	if len(repeat.Map()["changes"].([]any)) != 0 {
		t.Fatal("unchanged resource has a nonempty plan")
	}
	history := f.c.Get(path + "/history").Want(200)
	for _, b := range [][]byte{yaml.Raw, history.Raw} {
		if bytes.Contains(b, []byte(portableSecret)) || bytes.Contains(b, []byte(sink.URL)) {
			t.Fatal("portable surface exposed installation values")
		}
	}
	if sink.Count() != 0 {
		t.Fatal("offline plan or apply contacted receiver")
	}
}

func TestConfigApplyAtomicAndRetry(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	f.destination("Orders", newSink(t).URL, nil)
	env, _ := createConfigEnvironment(f, "Sandbox")
	path := configBase(env)
	body := reviewedConfig(f.c, path, map[string]any{"document": portableFixture})
	// Sign an expired review with the fixture's installation key to exercise
	// the database clock branch independently of invalid-signature handling.
	expiry := strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)
	actor := f.c.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	mac := hmac.New(sha256.New, f.env.Cfg.SecretKey)
	mac.Write([]byte(strings.Join([]string{"wrongendpoint.configuration.plan.v1", f.c.Workspace, env, actor, body["digest"].(string), expiry}, "\x00")))
	expired := map[string]any{"document": portableFixture, "digest": body["digest"], "approval": expiry + "." + hex.EncodeToString(mac.Sum(nil))}
	configApplyClient(f.c, "expired").Post(path+"/apply", expired).Want(409)
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT deny_configuration_audit CHECK(action<>'configuration.apply') NOT VALID`)
	configApplyClient(f.c, "same").Post(path+"/apply", body).Want(503)
	if countRows(f, `SELECT count(*) FROM configuration_versions`) != 0 || countRows(f, `SELECT count(*) FROM auth_profiles`) != 0 {
		t.Fatal("configuration survived mandatory audit failure")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT deny_configuration_audit`)
	var concurrent sync.WaitGroup
	for range 4 {
		concurrent.Go(func() {
			configApplyClient(f.c, "same").Post(path+"/apply", body).Want(200)
		})
	}
	concurrent.Wait()
	recovered := configApplyClient(f.c, "same").Post(path+"/apply", body).Want(200)
	if recovered.Map()["version"] != float64(1) || countRows(f, `SELECT count(*) FROM audit_log WHERE action='configuration.apply'`) != 1 {
		t.Fatal("retries did not recover exactly one audited version")
	}
	configApplyClient(f.c, "different").Post(path+"/apply", body).Want(409)
	f.c.Post(path+"/apply", body).Want(http.StatusUnprocessableEntity)
}

func TestConfigApplyRecoversDiscardedResponse(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	f.destination("Orders", newSink(t).URL, nil)
	env, _ := createConfigEnvironment(f, "Sandbox")
	path := configBase(env)
	body := reviewedConfig(f.c, path, map[string]any{"document": portableFixture})
	wire, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.env.BaseURL+"/api/v1"+path+"/apply", bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "lost-configuration-response")
	req.Header.Set("X-WrongEndpoint-Workspace", f.c.Workspace)
	response, err := f.c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if countRows(f, `SELECT count(*) FROM configuration_versions WHERE environment_id=$1`, env) != 1 {
		t.Fatal("response was lost before commit")
	}
	got := configApplyClient(f.c, "lost-configuration-response").Post(path+"/apply", body).Want(200)
	if got.Map()["version"] != float64(1) || countRows(f, `SELECT count(*) FROM audit_log WHERE action='configuration.apply'`) != 1 {
		t.Fatal("a discarded response produced a second version or audit")
	}
}

func TestConfigurationPromotionAndRollback(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	f.destination("Orders", newSink(t).URL, nil)
	staging, _ := createConfigEnvironment(f, "Staging")
	prod, prodSecret := createConfigEnvironment(f, "Production")
	source, target := configBase(staging), configBase(prod)
	first := map[string]any{"document": portableFixture}
	configApplyClient(f.c, "source-1").Post(source+"/apply", reviewedConfig(f.c, source, first)).Want(200)
	promote := map[string]any{"source_environment_id": staging, "source_version": 1}
	configApplyClient(f.c, "promote-1").Post(target+"/apply", reviewedConfig(f.c, target, promote)).Want(200)
	if countRows(f, `SELECT count(*) FROM auth_profiles WHERE environment_id=$1 AND secret_id=$2 AND revoked_at IS NULL`, prod, prodSecret) != 1 {
		t.Fatal("promotion did not rebind the shared profile in the destination environment")
	}
	changed := map[string]any{"document": strings.Replace(portableFixture, "method: HEAD", "method: OPTIONS", 1)}
	configApplyClient(f.c, "target-2").Post(target+"/apply", reviewedConfig(f.c, target, changed)).Want(200)
	rollback := map[string]any{"source_version": 1}
	configApplyClient(f.c, "target-3").Post(target+"/apply", reviewedConfig(f.c, target, rollback)).Want(200)
	sqlExec(f, `UPDATE client_requests SET definition=jsonb_set(definition,'{method}','"OPTIONS"'),revision=revision+1
		WHERE definition->>'environment_id'=$1 AND definition->>'name'='Probe'`, staging)
	f.c.Post(target+"/plan", promote).Want(409)
	cookieURL, _ := url.Parse(f.env.BaseURL)
	cookies := f.c.HTTP.Jar.Cookies(cookieURL)
	f.env.Stop()
	env := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL})
	newURL, _ := url.Parse(env.BaseURL)
	client := env.NewClient()
	client.Workspace = f.c.Workspace
	client.HTTP.Jar.SetCookies(newURL, cookies)
	plan := client.Post(target+"/plan", first).Want(200)
	if got := plan.Map()["changes"]; !reflect.DeepEqual(got, []any{}) {
		t.Fatal("the active definition did not survive rollback and restart")
	}
	if countRows(&fixture{t: t, env: env, c: client}, `SELECT count(*) FROM client_requests
		WHERE definition->>'environment_id'=$1 AND definition->>'name'='Probe' AND definition->>'method'='HEAD'`, prod) != 1 {
		t.Fatal("persisted configuration differs from the rollback version")
	}
}

func TestConfigPlanRejectsDecodedInstallationCredential(t *testing.T) {
	const canary = "m10-escaped-installation-canary"
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.MetricsToken = canary }})
	f.destination("Orders", newSink(t).URL, nil)
	env, _ := createConfigEnvironment(f, "Encoded")
	path := configBase(env)
	d := strings.Replace(portableFixture, "name: List", `name: "\x6d10-escaped-installation-canary"`, 1)
	r := f.c.Post(path+"/plan", map[string]string{"document": d}).Want(422)
	if bytes.Contains(r.Raw, []byte(canary)) || countRows(f, "SELECT count(*) FROM configuration_versions") != 0 ||
		countRows(f, "SELECT count(*) FROM client_requests") != 0 {
		t.Fatal("decoded installation credential reached a public response or PostgreSQL")
	}
	structured, err := json.Marshal(map[string]any{
		"version": 1,
		"mocks": []map[string]any{{"name": "Structured", "rules": []map[string]any{{
			"name": "Duplicate members", "method": "GET", "path": "/", "status": 200, "content_type": "application/json",
			"body": `{"nested":[{"example":"\u006d10-escaped-installation-canary","example":"safe"}]}`,
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	r = f.c.Post(path+"/plan", map[string]string{"document": string(structured)}).Want(422)
	if bytes.Contains(r.Raw, []byte(canary)) || countRows(f, "SELECT count(*) FROM configuration_versions") != 0 ||
		countRows(f, "SELECT count(*) FROM mock_rules") != 0 {
		t.Fatal("overwritten JSON member disclosed or persisted a decoded installation credential")
	}
}

func TestConfigPlanReviewedMockProducerPromotionRollback(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	source, _ := createConfigEnvironment(f, "Producer source")
	target, _ := createConfigEnvironment(f, "Producer target")
	m := f.c.Post("/mocks", map[string]any{"name": "Reviewed receiver", "record_requests": false}).Want(201).Str("id")
	r := f.c.Post("/mocks/"+m+"/rules", map[string]any{"name": "Products", "method": "GET", "path": "/products",
		"responses": []map[string]any{{"status": 200, "body": "static example", "headers": map[string]string{"Content-Type": "text/plain"}}}}).Want(201).Str("id")
	head := f.c.Post("/mocks/"+m+"/rules", map[string]any{"name": "Head response", "method": "HEAD", "path": "/products", "priority": -8,
		"responses": []map[string]any{{"status": 204, "headers": map[string]string{"Content-Type": "text/plain"}}}}).Want(201).Str("id")
	verifyResponse := func(id string, headStatus int) {
		t.Helper()
		public := f.c.Get("/mocks/"+id).Want(200).Str("url") + "/products"
		resp, body := raw(t, "GET", public, nil, nil)
		if resp.StatusCode != 200 || string(body) != "static example" {
			t.Fatalf("portable GET returned %d %q", resp.StatusCode, body)
		}
		if resp, body := raw(t, "HEAD", public, nil, nil); resp.StatusCode != headStatus || len(body) != 0 {
			t.Fatalf("portable HEAD returned %d %q, wanted %d", resp.StatusCode, body, headStatus)
		}
	}
	verifyResponse(m, 200)
	for _, path := range []string{"/portable-reviews/mock/" + m, "/portable-reviews/mock_rule/" + r + "?parent_id=" + m,
		"/portable-reviews/mock_rule/" + head + "?parent_id=" + m} {
		preview := f.c.Get(path).Want(200)
		f.c.Do("PUT", path, map[string]string{"fingerprint": preview.Str("fingerprint")}).Want(204)
	}
	var document string
	for _, line := range bytes.Split(f.c.Get("/export?type=portable_credentials").Want(200).Raw, []byte{'\n'}) {
		var exported struct {
			Kind string
			Data json.RawMessage
		}
		if json.Unmarshal(line, &exported) == nil && exported.Kind == "configuration_document" {
			document = string(exported.Data)
		}
	}
	if document == "" || strings.Contains(document, m) || strings.Contains(document, r) || !strings.Contains(document, "static example") {
		t.Fatal("producer did not export its symbolic reviewed definition")
	}
	src, dst := configBase(source), configBase(target)
	configApplyClient(f.c, "apply-reviewed-producer").Post(src+"/apply", reviewedConfig(f.c, src, map[string]any{"document": document})).Want(200)
	managed := func(environment string) (string, string) {
		t.Helper()
		var mockID, ruleID string
		err := f.env.App.Pool.QueryRow(t.Context(), `SELECT m.id,r.id FROM configuration_versions v
			JOIN mocks m ON m.id::text=v.bindings->'mocks'->>'Reviewed receiver'
			JOIN mock_rules r ON r.mock_id=m.id AND r.method='HEAD'
			WHERE v.environment_id=$1 ORDER BY v.version DESC LIMIT 1`, environment).Scan(&mockID, &ruleID)
		if err != nil {
			t.Fatal(err)
		}
		return mockID, ruleID
	}
	sourceMock, sourceHead := managed(source)
	verifyResponse(sourceMock, 200)
	promote := map[string]any{"source_environment_id": source, "source_version": 1}
	configApplyClient(f.c, "promote-reviewed-producer").Post(dst+"/apply", reviewedConfig(f.c, dst, promote)).Want(200)
	promotedMock, promotedHead := managed(target)
	verifyResponse(promotedMock, 200)
	verify := func(count int) {
		t.Helper()
		if n := countRows(f, `SELECT count(*) FROM mock_rules WHERE name='Products' AND responses->0->>'body'='static example'`); n != count {
			t.Fatalf("expected %d real producer rules, got %d", count, n)
		}
	}
	verify(3)
	f.c.Do("PATCH", "/mocks/"+promotedMock+"/rules/"+promotedHead, map[string]int{"priority": 9}).Want(200)
	verifyResponse(promotedMock, 204)
	if changes := f.c.Post(dst+"/plan", map[string]any{"source_version": 1}).Want(200).Map()["changes"].([]any); len(changes) != 1 {
		t.Fatalf("priority-only drift was missed: %v", changes)
	}
	empty := map[string]any{"document": "version: 1"}
	configApplyClient(f.c, "remove-reviewed-producer").Post(dst+"/apply", reviewedConfig(f.c, dst, empty)).Want(200)
	verify(2)
	rollback := map[string]any{"source_version": 1}
	configApplyClient(f.c, "restore-reviewed-producer").Post(dst+"/apply", reviewedConfig(f.c, dst, rollback)).Want(200)
	verify(3)
	rolledBack, _ := managed(target)
	verifyResponse(rolledBack, 200)
	f.c.Do("PATCH", "/mocks/"+sourceMock+"/rules/"+sourceHead, map[string]int{"priority": 9}).Want(200)
	f.c.Post(dst+"/plan", promote).Want(409)
	tied := strings.Replace(document, `"priority":-8,`, "", 1)
	f.c.Post(dst+"/plan", map[string]any{"document": tied}).Want(422)
	// Earlier version-1 documents could persist a priority-less overlap.
	// Loading one from history must not bypass the same apply validation.
	sqlExec(f, "UPDATE configuration_versions SET definition=$2::jsonb WHERE environment_id=$1 AND version=1", target, tied)
	f.c.Post(dst+"/plan", rollback).Want(422)
}
