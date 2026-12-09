package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func proxyReceiver(t *testing.T, f *fixture, peer http.HandlerFunc, options ...map[string]any) (string, string) {
	t.Helper()
	var proof atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", proof.Load().(string))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		peer(w, r)
	}))
	t.Cleanup(server.Close)
	var settings map[string]any
	if len(options) > 0 {
		settings = options[0]
	}
	d := f.destination("Proxy receiver", server.URL+"/exact?pin=1", settings)
	path := "/destinations/" + d
	proof.Store(f.c.Get(path).Want(200).Str("verification_code"))
	if got := f.c.Post(path+"/verify", nil).Want(200).Str("method"); got != "challenge" {
		t.Fatalf("unexpected receiver proof %s", got)
	}
	return d, server.URL
}

func proxyToken(f *fixture, scope ...string) string {
	return f.c.Post("/tokens", map[string]any{"name": "Proxy API caller", "scopes": scope}).Want(201).Str("secret")
}

func createProxy(f *fixture, b api.ProxySettings) *testutil.Resp {
	b.Name = "Recording route"
	b.Enabled = true
	if b.Method == "" {
		b.Method = "POST"
	}
	return f.c.Post("/proxy/routes", b).Want(201)
}

func proxyHeaders(token, key string, options ...string) map[string]string {
	h := map[string]string{"Authorization": "Bearer " + token, "Idempotency-Key": key}
	for _, opt := range options {
		h["X-WrongEndpoint-Proxy-"+opt] = "true"
	}
	return h
}

func proxyOperation(r *http.Response) string { return r.Header.Get("X-WrongEndpoint-Operation-Id") }

func decodeProxyEvidence(t *testing.T, f *fixture, id string) api.ProxyEvidence {
	t.Helper()
	v := f.c.Post("/proxy/exchanges/"+id+"/reveal", nil).Want(200)
	var e api.ProxyEvidence
	if err := json.Unmarshal(v.Raw, &e); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestRecordingProxyPersistsBeforeReceiver(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	observed := make(chan received, 1)
	d, _ := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		id, attempt := r.Header.Get("X-Wrongendpoint-Effect-Id"), r.Header.Get("X-Wrongendpoint-Transmission-Id")
		if countRows(f, `SELECT count(*) FROM proxy_exchanges e JOIN deliveries d USING(workspace_id,id)
			JOIN delivery_attempts a ON (a.workspace_id,a.delivery_id)=(e.workspace_id,e.id)
			WHERE e.id=$1 AND a.id=$2 AND e.route_revision=1 AND d.status='running' AND a.transmission_reserved_at IS NOT NULL
			AND e.upstream_state='pending' AND e.evidence IS NOT NULL`, id, attempt) != 1 {
			t.Error("exchange and fenced transmission were not committed before receiver acceptance")
		}
		observed <- received{Method: r.Method, Path: r.URL.RequestURI(), Header: r.Header.Clone(), Body: body}
		w.Header().Add("X-Receiver", "one")
		w.Header().Add("X-Receiver", "two")
		w.Header().Add("Trailer", "X-Proof")
		w.WriteHeader(201)
		_, _ = io.WriteString(w, "upstream body")
		w.Header().Add("X-Proof", "upstream trailer")
	})
	route := createProxy(f, api.ProxySettings{DestinationID: d})
	bearer := proxyToken(f, "proxy:read", "proxy:forward", "proxy:raw")
	header := proxyHeaders(bearer, "record-pinned", "raw")
	header["Cookie"] = "application=a; we_session=fixture-session-control-cookie"
	header["X-Wrongendpoint-Workspace"] = f.c.Workspace
	header["Connection"] = "X-Hop"
	header["X-Hop"] = "do-not-forward"
	header["X-Record"] = "visible"
	resp, data := raw(t, "POST", route.Str("url"), []byte("input body"), header)
	if resp.StatusCode != 201 || string(data) != "upstream body" || !slices.Equal(resp.Header.Values("X-Receiver"), []string{"one", "two"}) ||
		resp.Trailer.Get("X-Proof") != "upstream trailer" {
		t.Fatalf("client wire differs: %d %q %v %v", resp.StatusCode, data, resp.Header, resp.Trailer)
	}
	input := <-observed
	if input.Method != "POST" || input.Path != "/exact?pin=1" || string(input.Body) != "input body" || input.Header.Get("X-Record") != "visible" ||
		input.Header.Get("Cookie") != "application=a" || input.Header.Get("Authorization") != "" || input.Header.Get("X-Hop") != "" ||
		input.Header.Get("Idempotency-Key") != "" {
		t.Fatalf("upstream request had unexpected representation: %s %s %q", input.Method, input.Path, input.Body)
	}
	id := proxyOperation(resp)
	receipt := f.c.Get("/proxy/exchanges/" + id).Want(200)
	if receipt.Str("client_state") != "unknown" || receipt.Map()["client_body_flushed"] != true || receipt.Str("upstream_state") != "complete" || receipt.Str("client_outcome") != "raw" ||
		bytes.Contains(receipt.Raw, []byte("upstream body")) {
		t.Fatalf("unexpected receipt %s", receipt.Raw)
	}
	e := decodeProxyEvidence(t, f, id)
	if e.Upstream == nil || e.Client == nil || string(e.Upstream.Body) != "upstream body" || string(e.Client.Body) != "upstream body" ||
		len(e.Upstream.Trailers) != 1 || len(e.Client.Trailers) != 1 || string(e.RequestBody) != "input body" || e.OmittedFields < 3 {
		t.Fatalf("bad protected evidence: %+v", e)
	}
	f.c.Get("/proxy/routes/" + route.Str("id") + "/exchanges").Want(200)
	if countRows(f, `SELECT count(*) FROM audit_log WHERE target_id=$1 AND action IN ('proxy_exchange.dispatch','proxy_exchange.inline_reveal','proxy_exchange.reveal')`, id) != 3 {
		t.Fatal("dispatch and both disclosures were not audited")
	}
}

func TestProxyCallerAuthority(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Registration = "open" }})
	var seen atomic.Int32
	d, peer := proxyReceiver(t, f, func(w http.ResponseWriter, _ *http.Request) { seen.Add(1); w.WriteHeader(204) })
	route := createProxy(f, api.ProxySettings{DestinationID: d})
	target := route.Str("url")
	use := proxyToken(f, "proxy:forward")
	deny := proxyToken(f, "proxy:read")
	for _, tc := range []struct {
		method, bearer string
		want           int
	}{
		{"POST", "", 401}, {"POST", deny, 403}, {"CONNECT", use, 405},
	} {
		r, _ := raw(t, tc.method, target, nil, proxyHeaders(tc.bearer, ids.New()))
		if r.StatusCode != tc.want && !(tc.method == "CONNECT" && r.StatusCode == 404) {
			t.Fatalf("expected HTTP %d, got %d", tc.want, r.StatusCode)
		}
	}
	other := f.env.NewClient()
	who := other.Post("/auth/register", map[string]string{"email": "other-proxy@example.com", "name": "Other owner", "password": "correct horse battery staple"}).Want(200).Map()
	other.Workspace = who["workspaces"].([]any)[0].(map[string]any)["id"].(string)
	otherKey := other.Post("/tokens", map[string]any{"name": "Other", "scopes": []string{"proxy:forward"}}).Want(201).Str("secret")
	r, _ := raw(t, "POST", target, nil, proxyHeaders(otherKey, ids.New()))
	if r.StatusCode != 404 {
		t.Fatalf("cross tenant request got %d", r.StatusCode)
	}
	old := f.destination("Verification disabled", peer+"/legacy", nil)
	f.c.Post("/proxy/routes", api.ProxySettings{Name: "Legacy", Enabled: true, Method: "POST", DestinationID: old}).Want(409)
	f.c.Patch("/destinations/"+d, map[string]string{"url": peer + "/changed"}).Want(200)
	r, _ = raw(t, "POST", target, nil, proxyHeaders(use, "stale-proof"))
	if r.StatusCode != 409 || seen.Load() != 0 {
		t.Fatalf("denied routes sent %d requests, final HTTP %d", seen.Load(), r.StatusCode)
	}
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT proxy_dispatch_must_commit CHECK(action<>'proxy_exchange.dispatch') NOT VALID`)
	rebound, _ := proxyReceiver(t, f, func(w http.ResponseWriter, _ *http.Request) { seen.Add(1); w.WriteHeader(204) })
	valid := createProxy(f, api.ProxySettings{DestinationID: rebound})
	r, _ = raw(t, "POST", valid.Str("url"), nil, proxyHeaders(use, "audit-failure"))
	if r.StatusCode != 503 || seen.Load() != 0 || countRows(f, `SELECT count(*) FROM proxy_exchanges`) != 0 {
		t.Fatal("dispatch survived a mandatory audit failure")
	}
}

func TestProxyInlineDisclosure(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	const credential = "echoable-private-profile-fixture"
	var calls atomic.Int32
	d, origin := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		value := r.Header.Get("X-Receiver-Key")
		if value != credential {
			t.Error("destination did not receive bound profile")
		}
		w.Header().Set("X-Opaque", value)
		w.Header().Set("Trailer", "X-End")
		w.Header().Set("Set-Cookie", "will-not-be-installed="+value)
		w.WriteHeader(418)
		_, _ = io.WriteString(w, "echo "+value)
		w.Header().Set("X-End", value)
	})
	env := f.c.Post("/environments", map[string]string{"name": "Proxy test"}).Want(201).Str("id")
	ref := f.c.Post("/environment-secrets", map[string]any{"environment_id": env, "name": "Echo credential", "auth": map[string]string{
		"type": "header", "header": "X-Receiver-Key", "value": credential}}).Want(201).Str("id")
	profile := f.c.Post("/auth-profiles", map[string]any{"name": "Echo profile", "origin": origin, "environment_id": env, "secret_id": ref,
		"secret_revision": 1, "action": "proxy.forward"}).Want(201).Str("id")
	route := createProxy(f, api.ProxySettings{DestinationID: d, ProfileID: profile})
	use := proxyToken(f, "proxy:forward", "proxy:read", "auth-profiles:use")
	reveal := proxyToken(f, "proxy:forward", "proxy:raw", "proxy:read", "auth-profiles:use")
	target := route.Str("url")
	r, b := raw(t, "POST", target, nil, proxyHeaders(use, "use"))
	if r.StatusCode != 202 || string(b) != "Proxy request recorded.\n" || r.Header.Get("X-Opaque") != "" || len(r.Trailer) != 0 {
		t.Fatal("use-only response exposed receiver result")
	}
	f.c.WithToken(use).Post("/proxy/exchanges/"+proxyOperation(r)+"/reveal", nil).Want(403)
	r, b = raw(t, "POST", target, nil, proxyHeaders(use, "use-raw", "raw"))
	if r.StatusCode != 403 || calls.Load() != 1 || bytes.Contains(b, []byte(credential)) {
		t.Fatal("raw flag substituted for caller authority")
	}
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT proxy_inline_must_commit CHECK(action<>'proxy_exchange.inline_reveal') NOT VALID`)
	r, b = raw(t, "POST", target, nil, proxyHeaders(reveal, "audit-rejected", "raw"))
	if r.StatusCode != 503 || bytes.Contains(b, []byte(credential)) || r.Header.Get("X-Opaque") != "" || len(r.Trailer) != 0 {
		t.Fatal("audit failure disclosed protected receiver status, headers, body or trailers")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT proxy_inline_must_commit`)
	r, b = raw(t, "POST", target, nil, proxyHeaders(reveal, "raw-allowed", "raw"))
	if r.StatusCode != 418 || string(b) != "echo "+credential || r.Header.Get("X-Opaque") != credential ||
		r.Trailer.Get("X-End") != credential || len(r.Cookies()) != 0 || calls.Load() != 3 {
		t.Fatalf("raw result was not policy-filtered and audited: %d", r.StatusCode)
	}
	e := decodeProxyEvidence(t, f, proxyOperation(r))
	if e.ProfileRevision == nil || *e.ProfileRevision != 1 || e.Client == nil || e.Upstream == nil ||
		len(e.Upstream.Headers) <= len(e.Client.Headers) {
		t.Fatal("profile provenance or distinct representations absent")
	}
}

func TestRecordingProxyBehavior(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var primary, shadow atomic.Value
	var sends, mirrors atomic.Int32
	observe := func(out *atomic.Value, count *atomic.Int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			out.Store(string(data) + "/" + r.Header.Get("X-Mutation"))
			count.Add(1)
			w.WriteHeader(201)
		}
	}
	d, _ := proxyReceiver(t, f, observe(&primary, &sends))
	s, _ := proxyReceiver(t, f, observe(&shadow, &mirrors))
	body := "transformed"
	def := api.ProxySettings{Name: "Behavior", DestinationID: d, ShadowDestinationID: s, Enabled: true, Method: "POST",
		RequestBody: &body, RequestHeaders: map[string]string{"X-Mutation": "canonical"}, Reply: &api.ProxyOverride{Status: 209, Body: "local override"}, DelayMs: 120}
	route := createProxy(f, def)
	target := route.Str("url")
	forward := proxyToken(f, "proxy:forward")
	modify := proxyToken(f, "proxy:forward", "proxy:mutate", "proxy:mirror")
	for _, opt := range []string{"mutate", "mirror"} {
		r, _ := raw(t, "POST", target, []byte("original"), proxyHeaders(forward, ids.New(), opt))
		if r.StatusCode != 403 || sends.Load() != 0 || mirrors.Load() != 0 {
			t.Fatal("privileged proxy behavior reached a receiver")
		}
	}
	r, _ := raw(t, "POST", target, []byte("original"), proxyHeaders(forward, "baseline"))
	if r.StatusCode != 202 || primary.Load() != "original/" || mirrors.Load() != 0 {
		t.Fatal("unrequested behavior applied")
	}
	start := time.Now()
	r, b := raw(t, "POST", target, []byte("original"), proxyHeaders(modify, "both", "mutate", "mirror"))
	if r.StatusCode != 209 || string(b) != "local override" || time.Since(start) < 120*time.Millisecond ||
		primary.Load() != "transformed/canonical" || shadow.Load() != "original/" {
		t.Fatal("override, latency, transform or mirror failed")
	}
	receipt := f.c.Get("/proxy/exchanges/" + proxyOperation(r)).Want(200)
	mirror := f.c.Get("/proxy/exchanges/" + receipt.Str("shadow_id")).Want(200)
	if mirror.Str("parent_id") != proxyOperation(r) || mirror.Str("upstream_state") != "complete" || mirror.Str("client_state") != "not_applicable" ||
		countRows(f, `SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL`) != 3 {
		t.Fatal("shadow did not reserve a separate bounded effect")
	}
	def.Fault = "unavailable"
	f.c.Do("PUT", "/proxy/routes/"+route.Str("id")+"?revision=1", def).Want(200)
	r, b = raw(t, "POST", target, []byte("original"), proxyHeaders(modify, "fault", "mutate"))
	if r.StatusCode != 503 || string(b) != "Proxy fault configured.\n" {
		t.Fatal("configured fault did not apply")
	}
	rec := f.c.Get("/proxy/exchanges/" + proxyOperation(r)).Want(200)
	if rec.Str("upstream_state") != "complete" || rec.Str("client_outcome") != "fault" {
		t.Fatal("fault replaced upstream evidence")
	}
	f.c.Delete("/proxy/routes/" + route.Str("id") + "?revision=2").Want(204)
	f.c.Get("/proxy/exchanges/" + proxyOperation(r)).Want(200)
}

func TestRecordingProxyPartialAndCancellation(t *testing.T) {
	for _, partial := range []bool{true, false} {
		t.Run(fmt.Sprint(partial), func(t *testing.T) {
			f := newFixture(t, testutil.Options{})
			accepted := make(chan struct{})
			var id atomic.Value
			d, _ := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				id.Store(r.Header.Get("X-Wrongendpoint-Effect-Id"))
				if partial {
					w.Header().Set("Content-Length", "200")
					w.WriteHeader(201)
					_, _ = io.WriteString(w, "a partial protected receiver body")
					w.(http.Flusher).Flush()
					close(accepted)
					return
				}
				close(accepted)
				<-r.Context().Done()
			})
			route := createProxy(f, api.ProxySettings{DestinationID: d})
			token := proxyToken(f, "proxy:forward", "proxy:raw")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "POST", route.Str("url"), strings.NewReader("accepted"))
			for k, v := range proxyHeaders(token, "incomplete", "raw") {
				req.Header.Set(k, v)
			}
			done := make(chan error, 1)
			go func() {
				res, err := http.DefaultClient.Do(req)
				if res != nil {
					payload, _ := io.ReadAll(res.Body)
					res.Body.Close()
					if res.StatusCode != 502 || bytes.Contains(payload, []byte("protected receiver body")) {
						err = fmt.Errorf("an incomplete result was released: HTTP %d", res.StatusCode)
					}
				}
				done <- err
			}()
			select {
			case <-accepted:
			case err := <-done:
				t.Fatalf("upstream did not receive request: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("upstream did not receive request")
			}
			if !partial {
				cancel()
			}
			if err := <-done; partial && err != nil {
				t.Fatal(err)
			}
			op := id.Load().(string)
			testutil.Eventually(t, 5*time.Second, "held receiver", func() bool {
				return countRows(f, `SELECT count(*) FROM deliveries WHERE id=$1 AND status='held'`, op) == 1
			})
			v := decodeProxyEvidence(t, f, op)
			if partial && (v.Upstream == nil || string(v.Upstream.Body) != "a partial protected receiver body" || !v.Upstream.Incomplete) {
				t.Fatal("partial upstream evidence disappeared")
			}
			if !partial && v.Upstream != nil {
				t.Fatal("cancelled upstream request invented response evidence")
			}
		})
	}
}

func TestProxyWireRetry(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	var sends atomic.Int32
	observed := make(chan struct {
		peer   string
		header http.Header
	}, 8)
	// The approved receiver is a gateway with its own pooled connection to
	// the final receiver. Lose the actual response on that reused connection
	// while the API continues to enforce a fresh send to the approved peer.
	final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		observed <- struct {
			peer   string
			header http.Header
		}{r.RemoteAddr, r.Header.Clone()}
		if sends.Add(1) == 1 {
			w.WriteHeader(204)
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	}))
	defer final.Close()
	origin, _ := url.Parse(final.URL)
	relay := httputil.NewSingleHostReverseProxy(origin)
	pool := &http.Transport{}
	defer pool.CloseIdleConnections()
	relay.Transport = pool
	relay.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	}
	hops := make(chan string, 4)
	d, _ := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
		hops <- r.RemoteAddr
		relay.ServeHTTP(w, r)
	})
	route := createProxy(f, api.ProxySettings{DestinationID: d})
	token := proxyToken(f, "proxy:forward", "proxy:raw")
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 8 * time.Second}
	send := func(key string) (*http.Response, bool) {
		t.Helper()
		var reused atomic.Bool
		ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			reused.Store(info.Reused)
		}})
		req, err := http.NewRequestWithContext(ctx, "POST", route.Str("url"), nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range proxyHeaders(token, key, "raw") {
			req.Header.Set(k, v)
		}
		req.Header.Set("X-Idempotency-Key", "caller claims replayable")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return resp, reused.Load()
	}
	if prime, _ := send("prime"); prime.StatusCode != 204 {
		t.Fatalf("could not prime the reused connection: HTTP %d", prime.StatusCode)
	}
	first := <-observed
	firstHop := <-hops
	r, reused := send("wire-unsafe")
	if !reused {
		t.Fatal("the response-loss request did not use the primed client connection")
	}
	if r.StatusCode != 502 {
		t.Fatalf("lost upstream response returned HTTP %d", r.StatusCode)
	}
	second := <-observed
	secondHop := <-hops
	if first.peer != second.peer || firstHop == secondHop || sends.Load() != 2 || second.header.Get("X-Idempotency-Key") != "" {
		t.Fatal("the gateway reuse, fresh proxy sends or exactly-once receiver observation failed")
	}
	effect := proxyOperation(r)
	verifyHeldProxy(t, f, effect, second.header, route.Str("url"), token, "wire-unsafe", nil, 2, &sends, nil)
}

func TestHeldProxyHousekeeping(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.EffectReceiptKey = pub }})
	var calls atomic.Int32
	got := make(chan http.Header, 2)
	d, _ := proxyReceiver(t, f, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		got <- r.Header.Clone()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	})
	target := createProxy(f, api.ProxySettings{DestinationID: d}).Str("url")
	token := proxyToken(f, "proxy:forward", "proxy:raw")
	r, _ := raw(t, "POST", target, []byte("irreversible"), proxyHeaders(token, "janitor", "raw"))
	if r.StatusCode != 502 {
		t.Fatalf("lost response returned %d", r.StatusCode)
	}
	verifyHeldProxy(t, f, proxyOperation(r), <-got, target, token, "janitor", []byte("irreversible"), 1, &calls, priv)
}

func verifyHeldProxy(t *testing.T, f *fixture, id string, wire http.Header, target, token, key string, body []byte, total int, calls *atomic.Int32, signing ed25519.PrivateKey) {
	t.Helper()
	if id == "" || wire.Get("X-Wrongendpoint-Effect-Id") != id {
		t.Fatal("effect and exchange identity diverged")
	}
	p := "/proxy/exchanges/" + id
	var expected api.ProxyExchange
	receipt := f.c.Get(p).Want(200)
	if err := json.Unmarshal(receipt.Raw, &expected); err != nil || expected.UpstreamState != "unknown" || expected.Operation.Status != "held" {
		t.Fatalf("lost wire result was not held: %s", receipt.Raw)
	}
	sqlExec(f, `UPDATE proxy_exchanges SET expires_at=now()-interval '1 hour' WHERE id=$1`, id)
	sqlExec(f, `UPDATE idempotency_keys SET created_at=now()-interval '25 hours',finished_at=now()-interval '25 hours' WHERE effect_id=$1`, id)
	if _, err := f.env.App.Store.Housekeeping(t.Context(), 72*time.Hour, 72*time.Hour); err != nil {
		t.Fatal(err)
	}
	if countRows(f, `SELECT count(*) FROM proxy_exchanges WHERE id=$1 AND evidence IS NULL AND retained_bytes=0`, id) != 1 {
		t.Fatal("janitor retained expired proxy evidence")
	}
	f.c.Post(p+"/reveal", nil).Want(404)
	retry, _ := raw(t, "POST", target, body, proxyHeaders(token, key, "raw"))
	conflict, _ := raw(t, "POST", target, append(slices.Clone(body), '!'), proxyHeaders(token, key, "raw"))
	if retry.StatusCode != 202 || proxyOperation(retry) != id || conflict.StatusCode != 409 || calls.Load() != int32(total) ||
		countRows(f, `SELECT count(*) FROM delivery_attempts WHERE delivery_id=$1 AND transmission_reserved_at IS NOT NULL`, id) != 1 ||
		countRows(f, `SELECT transmissions FROM workspace_transmission_budget WHERE workspace_id=$1`, f.c.Workspace) != total {
		t.Fatal("aged held retry changed identity or applied a second effect")
	}
	if signing == nil {
		return
	}
	payload, err := json.Marshal(store.EffectReceipt{WorkspaceID: f.c.Workspace, EffectID: id, Action: "proxy.forward", Disposition: "applied",
		Generation: wire.Get("X-Wrongendpoint-Effect-Generation"), TransmissionID: wire.Get("X-Wrongendpoint-Transmission-Id"), ExpiresAt: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	document, _ := json.Marshal(map[string][]byte{"payload": payload, "signature": ed25519.Sign(signing, payload)})
	f.c.Post("/effects/"+id+"/reconcile", map[string]string{"evidence": string(document)}).Want(200)
	if r := f.c.Get(p).Want(200); r.Str("upstream_state") != "unknown" || countRows(f, `SELECT count(*) FROM audit_log WHERE target_id=$1 AND action='effect.reconcile'`, id) != 1 {
		t.Fatal("reconciliation manufactured receiver bytes or skipped audit")
	}
	f.c.Post(p+"/reveal", nil).Want(404)
}

func TestProxySelfMirror(t *testing.T) {
	var backend atomic.Pointer[httputil.ReverseProxy]
	seen := make(chan http.Header, 4)
	alias := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		backend.Load().ServeHTTP(w, r)
	}))
	defer alias.Close()
	u, _ := url.Parse(alias.URL)
	f := newFixture(t, testutil.Options{Config: func(c *config.Config) {
		c.DestinationVerification = "required"
		c.SelfReturnOrigins = []*url.URL{c.IngestBaseURL, u}
	}})
	appURL, _ := url.Parse(f.env.BaseURL)
	backend.Store(httputil.NewSingleHostReverseProxy(appURL))
	primary, _ := proxyReceiver(t, f, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	ep, _ := f.endpoint(nil)
	shadowURL := alias.URL + config.SelfReturnPath + ep
	shadow := f.destination("Internal diagnostic shadow", shadowURL, nil)
	if f.c.Post("/destinations/"+shadow+"/verify", nil).Want(200).Str("method") != "local_enrollment" {
		t.Fatal("local enrollment was not confirmed")
	}
	f.route(ep, []string{primary}, nil)
	route := createProxy(f, api.ProxySettings{DestinationID: primary, ShadowDestinationID: shadow})
	token := proxyToken(f, "proxy:forward", "proxy:mirror")
	req := []byte("one diagnostic return")
	h := proxyHeaders(token, "finite", "mirror")
	h["Content-Type"] = "text/plain"
	r, _ := raw(t, "POST", route.Str("url"), req, h)
	if r.StatusCode != 202 {
		t.Fatalf("forward returned %d", r.StatusCode)
	}
	p := f.c.Get("/proxy/exchanges/" + proxyOperation(r)).Want(200)
	if p.Str("shadow_id") == "" {
		t.Fatal("approved shadow never reserved a transmission")
	}
	var wire http.Header
	select {
	case wire = <-seen:
	case <-time.After(3 * time.Second):
		t.Fatal("self return was not sent")
	}
	envelope := wire.Get(outbound.HeaderSelfReturn)
	if envelope == "" || countRows(f, `SELECT count(*) FROM events WHERE execution_root_origin='proxy' AND execution_root_id=$1
		AND execution_parent_id=$2 AND origin='self_return'`, proxyOperation(r), p.Str("shadow_id")) != 1 {
		t.Fatal("self return lacks its finite authenticated lineage")
	}
	for _, value := range []string{"", envelope} {
		h := map[string]string{"Content-Type": "text/plain"}
		if value != "" {
			h[outbound.HeaderSelfReturn] = value
		}
		rep, _ := raw(t, "POST", shadowURL, req, h)
		if rep.StatusCode != 404 {
			t.Fatalf("spent or missing authority received %d", rep.StatusCode)
		}
	}
	sqlExec(f, `UPDATE workspaces SET outbound_root_limit=1 WHERE id=$1`, f.c.Workspace)
	h["Idempotency-Key"] = "one-send"
	restricted, _ := raw(t, "POST", route.Str("url"), req, h)
	if f.c.Get("/proxy/exchanges/" + proxyOperation(restricted)).Want(200).Map()["shadow_id"] != nil ||
		countRows(f, `SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL`) != 3 ||
		countRows(f, `SELECT count(*) FROM self_return_envelopes`) != 0 {
		t.Fatal("recursive returns or shadow exceeded the finite budget")
	}
}
