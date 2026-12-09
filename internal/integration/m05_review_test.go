package integration

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestMockResourceCanonicalOperations(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	m := f.c.Post("/mocks", map[string]string{"name": "Orders"}).Want(201)
	path := "/mocks/" + m.Str("id")
	for method, pattern := range map[string]string{"GET": "/orders/{id}", "POST": "/orders/{order_id}"} {
		rule := mockRule(pattern, method)
		rule["method"] = method
		f.c.Post(path+"/rules", rule).Want(201)
		r, b := raw(t, method, m.Str("url")+"/orders/42", nil, nil)
		if r.StatusCode != 200 || string(b) != method {
			t.Fatalf("the working %s operation did not match", method)
		}
	}
	doc := f.c.Get(path + "/openapi").Want(200).Map()["document"].(map[string]any)
	paths := doc["paths"].(map[string]any)
	for _, raw := range paths {
		item := raw.(map[string]any)
		if item["get"] == nil || item["post"] == nil {
			t.Fatalf("one working method was dropped: %v", item)
		}
		for _, method := range []string{"get", "post"} {
			parameter := item[method].(map[string]any)["parameters"].([]any)[0].(map[string]any)
			if parameter["required"] != true || parameter["in"] != "path" ||
				(paths["/orders/{"+parameter["name"].(string)+"}"] == nil) {
				t.Fatalf("invalid canonical path parameter: %v", parameter)
			}
		}
	}
	if len(paths) != 1 {
		t.Fatal("export must use one path template for the shared shape")
	}
}

func TestMockScenarioInformationalReplyRejected(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	m := f.c.Post("/mocks", map[string]string{"name": "Strict", "profile": "strict"}).Want(201)
	rule := mockRule("/step", "")
	rule["transition"] = map[string]string{"scenario": "checkout", "from": "started", "to": "done"}
	rule["responses"] = []map[string]any{{"status": 103}}
	path := "/mocks/" + m.Str("id")
	f.c.Post(path+"/rules", rule).Want(422)
	rule["responses"] = []map[string]any{{"status": 200}}
	id := f.c.Post(path+"/rules", rule).Want(201).Str("id")
	sqlExec(f, `UPDATE mock_rules SET responses='[{"status":103}]' WHERE id=$1`, id)
	res, _ := raw(t, "POST", m.Str("url")+"/step", nil, nil)
	state := f.c.Get(path + "/fixtures/" + m.Str("id")).Want(200).Map()["scenarios"].(map[string]any)
	if res.StatusCode != 404 || len(state) != 0 {
		t.Fatal("a legacy informational reply advanced the scenario")
	}
}

func TestMockResourceEditTagIgnoresTraffic(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	m := f.c.Post("/mocks", map[string]string{"name": "Fixed"}).Want(201)
	base := "/mocks/" + m.Str("id") + "/rules"
	rule := f.c.Post(base, mockRule("/fixed", "fixed")).Want(201)
	path := base + "/" + rule.Str("id")
	editor := *f.c
	editor.Headers = map[string]string{"If-Match": f.c.Get(path).Want(200).Header.Get("ETag")}
	r, _ := raw(t, "POST", m.Str("url")+"/fixed", nil, nil)
	if r.StatusCode != 200 {
		t.Fatal("fixed rule did not answer")
	}
	saved := editor.Patch(path, map[string]string{"name": "edited"}).Want(200)
	editor.Patch(path, map[string]string{"name": "stale"}).Want(412)
	editor.Headers["If-Match"] = saved.Header.Get("ETag")
	raw(t, "POST", m.Str("url")+"/fixed", nil, nil)
	editor.Delete(path).Want(204)
}

func TestProxyInlineDisclosureStripsConnectionNominations(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	d, _ := proxyReceiver(t, f, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Connection", "keep-alive, X-Private")
		w.Header().Add("Connection", "x-internal-trailer")
		w.Header().Set("X-Private", "connection field")
		w.Header().Set("Trailer", "X-Internal-Trailer, X-Public-Trailer")
		w.Header().Add("X-Public", "one")
		w.Header().Add("X-Public", "two")
		w.WriteHeader(201)
		_, _ = io.WriteString(w, "response")
		w.Header().Set("X-Internal-Trailer", "connection trailer")
		w.Header().Set("X-Public-Trailer", "visible")
	})
	route := createProxy(f, api.ProxySettings{DestinationID: d})
	token := proxyToken(f, "proxy:forward", "proxy:raw")
	r, b := raw(t, "POST", route.Str("url"), nil, proxyHeaders(token, "connection-fields", "raw"))
	if r.StatusCode != 201 || string(b) != "response" || r.Header.Get("X-Private") != "" || r.Trailer.Get("X-Internal-Trailer") != "" ||
		strings.Join(r.Header.Values("X-Public"), ",") != "one,two" || r.Trailer.Get("X-Public-Trailer") != "visible" {
		t.Fatal("the raw response applied the wrong connection-field policy")
	}
}

func TestMockFixtureCanonicalHeadersAcrossResetAndRestart(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	m := f.c.Post("/mocks", map[string]string{"name": "Headers", "profile": "strict"}).Want(201)
	path := "/mocks/" + m.Str("id")
	rule := mockRule("/headers", "ok")
	rule["responses"] = []map[string]any{{"status": 200, "headers": map[string]string{"X-Answer": "first", "x-answer": "second"}}}
	f.c.Post(path+"/rules", rule).Want(422)
	saved := f.c.Post(path+"/rules", mockRule("/headers", "ok")).Want(201)
	// Preserve a reviewable legacy rule while projecting its ambiguous field deterministically.
	sqlExec(f, `UPDATE mock_rules SET responses='[{"status":200,"headers":{"X-Answer":"first","x-answer":"second"}}]' WHERE id=$1`, saved.Str("id"))
	named := f.c.Post(path+"/fixtures", map[string]any{"name": "QA", "pinned_clock": "2025-01-02T03:04:05Z", "pinned_id": "stable", "seed": 0}).Want(201)
	res, _ := raw(t, "POST", named.Str("url")+"/headers", nil, nil)
	if res.StatusCode != 200 || res.Header.Get("X-Answer") != "first" {
		t.Fatal("ambiguous legacy field did not use the stable spelling")
	}
	f.c.Post(path+"/fixtures/"+named.Str("id")+"/reset", nil).Want(204)
	second := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL})
	res, _ = raw(t, "POST", strings.Replace(named.Str("url"), f.env.BaseURL, second.BaseURL, 1)+"/headers", nil, nil)
	if res.StatusCode != 200 || res.Header.Get("X-Answer") != "first" || len(res.Header.Values("X-Answer")) != 1 {
		t.Fatal("reset or restart changed a strict fixture response header")
	}
}

func TestMockFixtureCompiledCacheAndStateLock(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	m := f.c.Post("/mocks", map[string]string{"name": "Large receiver", "profile": "strict"}).Want(201)
	id, path := m.Str("id"), "/mocks/"+m.Str("id")
	sqlExec(f, `INSERT INTO mock_rules(id,mock_id,workspace_id,method,path,responses)
		SELECT gen_random_uuid(),$1,$2,'POST','/large/'||g,
			jsonb_build_array(jsonb_build_object('status',200,'body',repeat('z',240000))) FROM generate_series(1,34) g`, id, f.c.Workspace)
	rule := mockRule("/oversize", strings.Repeat("a", 240000))
	f.c.Post(path+"/rules", rule).Want(422)
	a := f.c.Post(path+"/fixtures", map[string]any{"name": "A", "pinned_clock": "2025-01-02T03:04:05Z", "pinned_id": "a", "seed": 0}).Want(201)
	b := f.c.Post(path+"/fixtures", map[string]any{"name": "B", "pinned_clock": "2025-01-02T03:04:05Z", "pinned_id": "b", "seed": 1}).Want(201)
	res, body := raw(t, "POST", a.Str("url")+"/large/1", nil, nil)
	if res.StatusCode != 200 || len(body) != 240000 {
		t.Fatal("large configuration failed to warm")
	}
	tx, err := f.env.App.Store.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), `LOCK TABLE mock_rules IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `SELECT id FROM mock_environments WHERE id=$1 FOR UPDATE`, a.Str("id")); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		res, body := raw(t, "POST", b.Str("url")+"/large/1", nil, nil)
		if res.StatusCode != 200 || len(body) != 240000 {
			t.Fatal("warm requests depended on reading the rule table or locking another fixture")
		}
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	sqlExec(f, `UPDATE mock_rules SET responses='[{"status":202,"body":"new configuration"}]' WHERE mock_id=$1 AND path='/large/1'`, id)
	res, body = raw(t, "POST", b.Str("url")+"/large/1", nil, nil)
	if res.StatusCode != 202 || string(body) != "new configuration" {
		t.Fatal("mock reused compiled rules from a stale persisted revision")
	}
}

func TestProxyInlineDisclosureProtectsRetainedCredentials(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	control := ids.APIToken()
	const opaque = "opaque-synthetic-session-value"
	d, _ := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Credential", control)
		w.Header().Set("X-Session-Alias", opaque)
		w.Header().Set("X-Visible", "ordinary profile echo")
		w.Header().Set("Trailer", "X-Token-Trailer, X-Session-Trailer, X-Visible-Trailer")
		w.WriteHeader(201)
		_, _ = io.WriteString(w, "echo "+control+" "+opaque)
		w.Header().Set("X-Token-Trailer", control)
		w.Header().Set("X-Session-Trailer", opaque)
		w.Header().Set("X-Visible-Trailer", "visible")
	})
	route := createProxy(f, api.ProxySettings{DestinationID: d})
	token := proxyToken(f, "proxy:forward", "proxy:raw")
	headers := proxyHeaders(token, "credential-retention", "raw")
	headers["Cookie"] = "we_session=" + opaque
	res, _ := raw(t, "POST", route.Str("url"), nil, headers)
	if res.StatusCode != 502 {
		t.Fatal("inline body with a platform credential escaped")
	}
	id := proxyOperation(res)
	evidence := decodeProxyEvidence(t, f, id)
	output := evidence.Upstream
	if output == nil || !output.BodyOmitted || len(output.Body) != 0 {
		t.Fatal("retained body was not protected")
	}
	seen := map[string]string{}
	for _, fields := range [][]api.Header{output.Headers, output.Trailers} {
		for _, h := range fields {
			if strings.Contains(h.Value, control) || strings.Contains(h.Value, opaque) {
				t.Fatal("retained credentials escaped")
			}
			seen[h.Name] = h.Value
		}
	}
	if seen["X-Visible"] != "ordinary profile echo" || seen["X-Visible-Trailer"] != "visible" {
		t.Fatal("ordinary approved receiver evidence was lost")
	}
	sqlExec(f, `UPDATE proxy_exchanges SET platform_filtered=false WHERE id=$1`, id)
	f.c.Post("/proxy/exchanges/"+id+"/reveal", nil).Want(404)
}

func TestRecordingProxyTrailerFlushDoesNotConfirmCompletion(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	d, _ := proxyReceiver(t, f, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Trailer", "X-Final")
		w.WriteHeader(201)
		_, _ = io.WriteString(w, "body flushed")
		w.Header().Set("X-Final", "trailer")
	})
	sqlExec(f, `CREATE FUNCTION pause_proxy_finalization() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN
		IF OLD.client_state='writing' AND NEW.client_body_flushed THEN
			PERFORM pg_advisory_xact_lock(6927513);
		END IF;
		RETURN NEW;
	END;
	$$;
	CREATE TRIGGER pause_proxy_finalization BEFORE UPDATE ON proxy_exchanges
	FOR EACH ROW EXECUTE FUNCTION pause_proxy_finalization()`)
	gate, err := f.env.App.Store.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback(t.Context())
	if _, err := gate.Exec(t.Context(), `SELECT pg_advisory_xact_lock(6927513)`); err != nil {
		t.Fatal(err)
	}
	route := createProxy(f, api.ProxySettings{DestinationID: d})
	token := proxyToken(f, "proxy:forward", "proxy:raw")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", route.Str("url"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range proxyHeaders(token, "incomplete-trailer", "raw") {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body := make([]byte, len("body flushed"))
	_, err = io.ReadFull(res.Body, body)
	if err != nil || string(body) != "body flushed" || res.Trailer.Get("X-Final") != "" {
		res.Body.Close()
		t.Fatal("could not isolate body flush from final framing")
	}
	res.Body.Close()
	if err := gate.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	id := proxyOperation(res)
	testutil.Eventually(t, 3*time.Second, "body flush observed", func() bool {
		return countRows(f, `SELECT count(*) FROM proxy_exchanges WHERE id=$1 AND client_body_flushed AND client_confirmed_at IS NULL`, id) == 1
	})
	if f.c.Get("/proxy/exchanges/"+id).Want(200).Str("client_state") != "unknown" {
		t.Fatal("the exchange claimed trailer completion after the client closed")
	}
}

func TestRecordingProxySharesPrimaryAndShadowDeadline(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var primary, shadow atomic.Int32
	first, _ := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
		primary.Add(1)
		select {
		case <-time.After(350 * time.Millisecond):
			w.WriteHeader(201)
		case <-r.Context().Done():
		}
	}, map[string]any{"timeout_ms": 1700})
	second, _ := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
		shadow.Add(1)
		select {
		case <-time.After(4500 * time.Millisecond):
			w.WriteHeader(201)
		case <-r.Context().Done():
		}
	}, map[string]any{"timeout_ms": 5000})
	route := createProxy(f, api.ProxySettings{DestinationID: first, ShadowDestinationID: second})
	token := proxyToken(f, "proxy:forward", "proxy:mirror")
	begin := time.Now()
	r, _ := raw(t, "POST", route.Str("url"), nil, proxyHeaders(token, "shared-deadline", "mirror"))
	elapsed := time.Since(begin)
	if r.StatusCode != 202 || primary.Load() != 1 || shadow.Load() != 1 || elapsed > 3300*time.Millisecond {
		t.Fatalf("shared wire deadline: HTTP %d after %v, saw %d primary and %d shadow sends", r.StatusCode, elapsed, primary.Load(), shadow.Load())
	}
	id := proxyOperation(r)
	testutil.Eventually(t, 3*time.Second, "complete client response", func() bool {
		return countRows(f, `SELECT count(*) FROM proxy_exchanges WHERE id=$1 AND client_confirmed_at IS NOT NULL`, id) == 1
	})
	exchange := f.c.Get("/proxy/exchanges/" + id).Want(200)
	result := f.c.Get("/proxy/exchanges/" + exchange.Str("shadow_id")).Want(200)
	if exchange.Str("client_state") != "complete" || result.Str("upstream_state") != "unknown" {
		t.Fatal("deadline lost the caller reply or invented a shadow response")
	}
}

func TestProxyInlineDisclosureClassifiesBeforeFieldLimit(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	const opaque = "opaque-receiver-cookie-synthetic-value"
	for _, variant := range []string{"header-cookie", "header-alias", "trailer-cookie", "encoding"} {
		t.Run(variant, func(t *testing.T) {
			dest, _ := proxyReceiver(t, f, func(w http.ResponseWriter, _ *http.Request) {
				switch variant {
				case "header-cookie", "header-alias":
					for range 100 {
						w.Header().Add("A-Filler", "short")
					}
					w.Header().Set("Set-Cookie", "we_session="+opaque)
					w.Header().Set("A-Alias", opaque)
				case "trailer-cookie":
					w.Header().Set("Trailer", "A-Filler, Set-Cookie")
					w.Header().Set("A-Alias", opaque)
				case "encoding":
					w.Header().Set("Content-Encoding", "gzip"+strings.Repeat(" ", 4100)+", identity")
				}
				w.WriteHeader(201)
				if variant == "header-alias" {
					_, _ = io.WriteString(w, "safe receiver output")
				} else {
					_, _ = io.WriteString(w, "receiver output: "+opaque)
				}
				if variant == "trailer-cookie" {
					for range 100 {
						w.Header().Add("A-Filler", "short")
					}
					w.Header().Set("Set-Cookie", "we_oidc_browser="+opaque)
				}
			})
			route := createProxy(f, api.ProxySettings{DestinationID: dest})
			token := proxyToken(f, "proxy:forward", "proxy:raw")
			res, body := raw(t, "POST", route.Str("url"), nil, proxyHeaders(token, variant, "raw"))
			hideBody := variant != "header-alias"
			status := 502
			if !hideBody {
				status = 201
			}
			if res.StatusCode != status || strings.Contains(string(body), opaque) || res.Header.Get("A-Alias") != "" {
				t.Fatalf("unprojected receiver output escaped inline, status %d", res.StatusCode)
			}
			evidence := decodeProxyEvidence(t, f, proxyOperation(res)).Upstream
			if evidence == nil || evidence.BodyOmitted != hideBody || evidence.OmittedFields == 0 ||
				(hideBody && len(evidence.Body) != 0) || (!hideBody && string(evidence.Body) != "safe receiver output") {
				t.Fatal("unprojected receiver output escaped retained evidence")
			}
			for _, field := range append(evidence.Headers, evidence.Trailers...) {
				if strings.Contains(field.Value, opaque) {
					t.Fatal("receiver cookie alias escaped retained evidence")
				}
			}
			// Retained receipts from the earlier projection remain inspectable.
			id := proxyOperation(res)
			sqlExec(f, `UPDATE proxy_exchanges SET receiver_fields_classified=false WHERE id=$1`, id)
			if f.c.Get("/proxy/exchanges/" + id).Want(200).Map()["evidence_available"] != false {
				t.Fatal("the legacy receipt claimed unclassified evidence was revealable")
			}
			f.c.Post("/proxy/exchanges/"+id+"/reveal", nil).Want(404)
		})
	}
}

func TestRecordingProxyRejectsGetAndHeadBodies(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var sends atomic.Int32
	dest, _ := proxyReceiver(t, f, func(w http.ResponseWriter, _ *http.Request) {
		sends.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	token := proxyToken(f, "proxy:forward", "proxy:raw")
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		route := createProxy(f, api.ProxySettings{Method: method, DestinationID: dest})
		headers := proxyHeaders(token, "empty-"+method, "raw")
		res, _ := raw(t, method, route.Str("url"), []byte("body not permitted"), headers)
		if res.StatusCode != 422 || proxyOperation(res) != "" || sends.Load() != 0 {
			t.Fatalf("%s with a body reached proxy admission or the receiver: %d", method, res.StatusCode)
		}
	}
}

func TestProxyInlineDisclosureWithholdsUnreadTrailerAliases(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	const opaque = "opaque-synthetic-unread-trailer-value"
	for _, variant := range []string{"declared", "undeclared", "interrupted"} {
		t.Run(variant, func(t *testing.T) {
			dest, _ := proxyReceiver(t, f, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Echo", opaque)
				trailer := "Set-Cookie"
				if variant == "undeclared" {
					trailer = http.TrailerPrefix + trailer
				} else {
					w.Header().Set("Trailer", trailer)
				}
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, opaque)
				w.(http.Flusher).Flush()
				if variant == "interrupted" {
					panic(http.ErrAbortHandler)
				}
				_, _ = io.WriteString(w, strings.Repeat("x", 64<<10))
				w.Header().Set(trailer, "we_session="+opaque)
			})
			route := createProxy(f, api.ProxySettings{DestinationID: dest})
			token := proxyToken(f, "proxy:forward", "proxy:raw")
			res, body := raw(t, "POST", route.Str("url"), nil, proxyHeaders(token, variant, "raw"))
			if res.StatusCode != http.StatusBadGateway || strings.Contains(string(body), opaque) || res.Header.Get("X-Echo") != "" {
				t.Fatal("partial upstream bytes escaped inline")
			}
			id := proxyOperation(res)
			if f.c.Get("/proxy/exchanges/"+id).Want(200).Str("upstream_state") != "incomplete" {
				t.Fatal("the exchange lost its incomplete observation")
			}
			upstream := decodeProxyEvidence(t, f, id).Upstream
			if upstream == nil || upstream.Status != http.StatusCreated || !upstream.Incomplete || upstream.Truncated != (variant != "interrupted") {
				t.Fatal("the partial receiver observation was lost")
			}
			if !upstream.BodyOmitted || len(upstream.Body) != 0 || len(upstream.Headers) != 0 || len(upstream.Trailers) != 0 || upstream.OmittedFields == 0 {
				t.Fatal("retained evidence exposed bytes without complete trailer classification")
			}
			// The prior writer had no way to attest the partial-body projection.
			sqlExec(f, `UPDATE proxy_exchanges SET incomplete_response_projected=false WHERE id=$1`, id)
			receipt := f.c.Get("/proxy/exchanges/" + id).Want(200)
			if receipt.Str("upstream_state") != "incomplete" || receipt.Map()["evidence_available"] != false {
				t.Fatal("legacy receipt lost its disposition or offered unsafe evidence")
			}
			if f.c.Post("/proxy/exchanges/"+id+"/reveal", nil).Want(404).Str("code") != "evidence_unavailable" {
				t.Fatal("legacy incomplete evidence was not blocked")
			}
		})
	}
}
