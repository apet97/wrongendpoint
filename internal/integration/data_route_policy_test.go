package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/db"
	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/httpapi"
	"github.com/apet97/wrongendpoint/internal/ids"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/rules"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
)

func TestDataPlaneCredentialBoundary(t *testing.T) {
	for _, separate := range []bool{false, true} {
		name := "shared"
		if separate {
			name = "separate"
		}
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			f := newFixture(t, testutil.Options{
				Log: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
				Config: func(cfg *config.Config) {
					if separate {
						u := *cfg.BaseURL
						u.Host = "ingest.localhost:" + u.Port()
						cfg.IngestBaseURL = &u
					}
				},
			})
			session := f.c.HTTP.Jar.Cookies(f.env.Cfg.BaseURL)[0].Value
			token := f.c.Post("/tokens", map[string]any{"name": "boundary", "scopes": []string{"events:read"}}).Want(201).Str("secret")
			secrets := []string{session, token, "oidc-private-marker", "invitation-private-marker", "forged-internal-marker"}
			check := func(surface string, data []byte) {
				t.Helper()
				for _, secret := range secrets {
					if bytes.Contains(data, []byte(secret)) {
						t.Fatalf("credential reached %s", surface)
					}
				}
			}
			ep, capture := f.endpoint(nil)
			sink := newSink(t)
			f.route(ep, []string{f.destination("receiver", sink.URL, nil)}, nil)
			mock := f.c.Post("/mocks", map[string]string{"name": "echo"}).Want(201)
			f.c.Post("/mocks/"+mock.Str("id")+"/rules", map[string]any{"name": "echo headers", "path": "/echo", "responses": []map[string]any{
				{"status": 200, "template": true, "body": `{{ headers.cookie }}|{{ headers.authorization }}|{{ has(headers.referer) ? headers.referer : 'absent' }}`},
			}}).Want(201)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			sreq, _ := http.NewRequestWithContext(ctx, "GET", f.env.BaseURL+"/api/v1/stream?endpoint_id="+ep, nil)
			sreq.Header.Set("X-Wrongendpoint-Workspace", f.c.Workspace)
			stream, err := f.c.HTTP.Do(sreq)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Body.Close()
			if stream.StatusCode != 200 {
				t.Fatal("could not subscribe")
			}

			shippingNotes := []string{"packed", "we_received 2 parcels", "dispatched"}
			wantCookies := []string{"trace=a", "team=we_design-v2", "trace=b"}
			checkFields := func(surface string, fields http.Header) {
				t.Helper()
				if !slices.Equal(fields.Values("X-Shipping-Note"), shippingNotes) ||
					!slices.Equal(fields.Values("Cookie"), wantCookies) {
					t.Errorf("%s lost or reordered producer fields", surface)
				}
			}
			sendBrowser := func(target string) (string, []byte) {
				t.Helper()
				u, err := url.Parse(target)
				if err != nil {
					t.Fatal("invalid fixture URL")
				}
				req, _ := http.NewRequest("GET", f.env.BaseURL+u.RequestURI(), nil)
				req.Host = u.Host
				req.Header["Cookie"] = []string{"alias=" + session, "we_session=" + session + "; trace=a", "team=we_design-v2", "trace=b; we_oidc_browser=oidc-private-marker"}
				req.Header["Authorization"] = []string{"bEaReR\t" + token, "Bearer producer"}
				req.Header["X-Shipping-Note"] = shippingNotes
				req.Header.Add("X-Shipping-Note", token)
				req.Header.Add("X-Shipping-Note", "copy "+session)
				req.Header.Add("Cookie", "alias="+token)
				req.Header["X-Repeat"] = []string{"first", "second"}
				req.Header.Set("Referer", f.env.BaseURL+"/invite/invitation-private-marker")
				req.Header.Set("X-Wrongendpoint-Workspace", f.c.Workspace)
				req.Header.Set("X-Wrongendpoint-Origin", "forged-internal-marker")
				req.Header.Set("X-Request-Id", token)
				resp, err := http.DefaultTransport.RoundTrip(req)
				if err != nil {
					t.Fatal("data request failed")
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != 200 {
					t.Fatalf("data request returned %d", resp.StatusCode)
				}
				check("inline response", data)
				headers, _ := json.Marshal(resp.Header)
				check("response headers", headers)
				if resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("Cache-Control") != "no-store" {
					t.Fatal("unprotected public response")
				}
				return resp.Header.Get("X-Wrongendpoint-Event-Id"), data
			}
			event, _ := sendBrowser(capture + "/sample?a=1&a=2")
			mockEvent, body := sendBrowser(mock.Str("url") + "/echo")
			if string(body) != "trace=a|Bearer producer|absent" {
				t.Fatal("mock evaluated the wrong header projection")
			}
			for _, id := range []string{event, mockEvent} {
				var original []byte
				if err := f.env.App.Pool.QueryRow(ctx, "SELECT to_jsonb(e) FROM events e WHERE id=$1 AND workspace_id=$2", id, f.c.Workspace).Scan(&original); err != nil {
					t.Fatal(err)
				}
				check("PostgreSQL original", original)
				var row struct{ Headers []api.Header }
				if err := json.Unmarshal(original, &row); err != nil {
					t.Fatal(err)
				}
				stored := make(http.Header)
				for _, field := range row.Headers {
					stored.Add(field.Name, field.Value)
				}
				checkFields("PostgreSQL original", stored)
				detail := f.c.Get("/events/" + id + "?reveal=true").Want(200)
				check("revealed original", detail.Raw)
				if detail.Str("origin") != "ingest" {
					t.Fatal("public provenance changed")
				}
			}
			reader := bufio.NewScanner(stream.Body)
			var found bool
			for reader.Scan() {
				check("live stream", reader.Bytes())
				if strings.HasPrefix(reader.Text(), "data: ") && strings.Contains(reader.Text(), event) {
					found = true
					break
				}
			}
			if !found {
				t.Fatal("missing captured event on stream")
			}
			stream.Body.Close()
			f.waitDeliveries("&event_id="+event, "succeeded", 1, 10*time.Second)
			recs := sink.Requests()
			if len(recs) != 1 {
				t.Fatal("missing receiver observation")
			}
			wire, _ := json.Marshal(recs[0])
			check("forward", wire)
			checkFields("receiver", recs[0].Header)
			if !slices.Equal(recs[0].Header.Values("X-Repeat"), []string{"first", "second"}) ||
				!slices.Equal(recs[0].Header.Values("Authorization"), []string{"Bearer producer"}) ||
				recs[0].Header.Get("X-Wrongendpoint-Workspace") != "" {
				t.Fatal("forwarded field selection or multiplicity changed")
			}
			secrets = append(secrets, strings.TrimPrefix(capture, f.env.Cfg.IngestBaseURL.String()+"/in/"))
			for _, path := range []string{"/invite/invitation-private-marker", "/api/v1/invitations/invitation-private-marker/accept"} {
				resp, err := f.c.HTTP.Get(f.env.BaseURL + path)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("Cache-Control") != "no-store" {
					t.Fatal("unprotected capability page")
				}
			}
			f.env.Stop()
			check("debug logs", logs.Bytes())
			var recorded bool
			for line := range strings.SplitSeq(logs.String(), "\n") {
				var record struct {
					Route   string
					Omitted int `json:"omitted_fields"`
				}
				if json.Unmarshal([]byte(line), &record) == nil && record.Route == "/in/" && record.Omitted >= 5 {
					recorded = true
				}
			}
			if !recorded {
				t.Fatal("missing data route log")
			}
		})
	}
}

func TestDataRoutePolicy(t *testing.T) {
	policy := httpapi.RoutePolicy{Origin: "data", Credentials: "strip", Caller: "public", Action: "capture", Cache: "no-store", Response: "sandbox", Log: "route-only"}
	mux := new(httpapi.RouteMux)
	mux.Handle("/extension/", policy, http.NotFoundHandler())
	for field := range reflect.TypeOf(policy).Fields() {
		t.Run("missing_"+field.Name, func(t *testing.T) {
			copy := policy
			reflect.ValueOf(&copy).Elem().FieldByName(field.Name).SetString("")
			defer func() {
				if recover() == nil {
					t.Fatal("incomplete data policy registered")
				}
			}()
			new(httpapi.RouteMux).Handle("/extension/", copy, http.NotFoundHandler())
		})
	}

	f := newFixture(t, testutil.Options{Config: func(cfg *config.Config) {
		u := *cfg.BaseURL
		u.Host = "ingest.localhost:" + u.Port()
		cfg.IngestBaseURL = &u
	}})
	_, target := f.endpoint(nil)
	u, _ := url.Parse(target)
	app, data := f.env.Cfg.BaseURL.Host, u.Host
	for _, tc := range []struct {
		host, path string
		status     int
	}{
		{app, u.Path, 404}, {data, "/api/v1/auth/me", 404}, {"unknown.invalid", "/api/v1/instance", 404}, {app + ":80", "/api/v1/instance", 404},
		{app, "/internal/return/secret", 404}, {data, "/internal/return/secret", 404}, {data, "/demo/sink/ok", 404},
		{app, "/in?setup_token=secret", 404}, {app, "/in%2fsecret", 404}, {app, "/mock//secret?token=secret", 404},
		{data, u.Path + "?%77e_session=secret", 400}, {data, u.Path + "?key=we_token", 400},
	} {
		req, _ := http.NewRequest("GET", f.env.BaseURL+tc.path, nil)
		req.Host = tc.host
		req.Header.Set("X-Wrongendpoint-Internal-Return", "claimed")
		resp, err := f.c.HTTP.Do(req)
		if err != nil {
			t.Fatal("request failed")
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != tc.status || resp.Header.Get("Location") != "" || resp.Header.Get("Set-Cookie") != "" ||
			resp.Header.Get("Cache-Control") != "no-store" || bytes.Contains(b, []byte("secret")) ||
			strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
			t.Fatalf("denial policy mismatch, status %d (wanted %d)", resp.StatusCode, tc.status)
		}
	}
	for _, value := range []string{"0", "untrusted"} {
		req, _ := http.NewRequest("POST", f.env.BaseURL+u.Path, nil)
		req.Host = data
		req.Header.Set("X-Wrongendpoint-Hops", value)
		resp, err := f.c.HTTP.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusLoopDetected {
			t.Fatal("legacy marker started a capture")
		}
	}
	if len(f.c.Get("/events").Want(200).Items()) != 0 {
		t.Fatal("denied request created an event")
	}

	// Simulate a configuration stored before these headers were restricted.
	id, target := f.endpoint(nil)
	_, err := f.env.App.Pool.Exec(t.Context(), `UPDATE endpoints SET response_headers=$2, response_status=302 WHERE id=$1`, id,
		map[string]string{"Location": "/invite/secret", "Set-Cookie": "we_session=secret", "Cache-Control": "public", "Referrer-Policy": "unsafe-url", "Refresh": "0;url=/invite/secret", "X-Keep": "yes"})
	if err != nil {
		t.Fatal(err)
	}
	u, _ = url.Parse(target)
	req, _ := http.NewRequest("GET", f.env.BaseURL+u.Path, nil)
	req.Host = data
	resp, err := f.c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "" || resp.Header.Get("Refresh") != "" || resp.Header.Get("Set-Cookie") != "" || resp.Header.Get("X-Keep") != "yes" || resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("unprotected legacy response")
	}
}

func TestDataPlaneCredentialBoundaryLegacy(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, capture := f.endpoint(nil)
	_, id := send(t, capture, "sample", nil)
	source, err := f.env.App.Store.GetEvent(t.Context(), f.c.Workspace, id)
	if err != nil {
		t.Fatal(err)
	}
	sink := newSink(t)
	dest := f.destination("legacy receiver", sink.URL, nil)
	secret := f.c.HTTP.Jar.Cookies(f.env.Cfg.BaseURL)[0].Value
	for _, seal := range []bool{false, true} {
		f.c.Patch("/workspace", map[string]bool{"encrypt_events": seal}).Want(200)
		legacy := *source
		legacy.ID = ids.New()
		legacy.RequestID = secret
		legacy.UserAgent = "agent " + secret
		legacy.Headers = []api.Header{{Name: "Cookie", Value: "alias=" + secret}, {Name: "X-Copy", Value: secret}, {Name: "Cookie", Value: "trace=keep; we_session=" + secret}, {Name: "Referer", Value: "/invite/" + secret}}
		if err := f.env.App.Store.InsertEventWithDeliveries(t.Context(), &legacy, nil); err != nil {
			t.Fatal(err)
		}
		detail := f.c.Get("/events/" + legacy.ID + "?reveal=true").Want(200)
		if bytes.Contains(detail.Raw, []byte(secret)) || !bytes.Contains(detail.Raw, []byte("trace=keep")) || detail.Map()["payload_sealed"] != seal {
			t.Fatal("legacy reveal projection mismatch")
		}
		f.c.Post("/replays", map[string]any{"event_ids": []string{legacy.ID}, "target": "destination", "release_original": true, "destination_id": dest}).Want(201)
		f.waitDeliveries("&event_id="+legacy.ID, "succeeded", 1, 10*time.Second)
		reqs := sink.Requests()
		wire := reqs[len(reqs)-1].Header
		if !slices.Equal(wire.Values("Cookie"), []string{"trace=keep"}) || wire.Get("Referer") != "" {
			t.Fatal("legacy replay exposed platform fields")
		}

		legacy.ID = ids.New()
		legacy.Query = "we_session=" + secret
		work := store.NewDelivery{ID: ids.New(), EventID: legacy.ID, DestinationID: dest, Trigger: "replay", MaxAttempts: 3, DeadlineAt: time.Now().Add(time.Minute)}
		// An unbound legacy replay must stop at claim. A reviewed replay of
		// the same event must still hit the worker's protected-target guard.
		reviewed := work
		reviewed.ID = ids.New()
		audience, err := f.env.App.Store.GetDestination(t.Context(), f.c.Workspace, dest, false)
		if err != nil {
			t.Fatal(err)
		}
		reviewed.DestinationVersion = &audience.DispatchVersion
		reviewed.ReleaseOriginal = true
		if err := f.env.App.Store.InsertEventWithDeliveries(t.Context(), &legacy, []store.NewDelivery{work, reviewed}); err != nil {
			t.Fatal(err)
		}
		f.c.Get("/events/" + legacy.ID + "?reveal=true").Want(403)
		list := f.c.Get("/events").Want(200)
		if bytes.Contains(list.Raw, []byte(secret)) || !bytes.Contains(list.Raw, []byte("[protected]")) {
			t.Fatal("legacy summary exposed its protected target")
		}
		cancelled := f.waitDeliveries("&event_id="+legacy.ID, "cancelled", 1, 10*time.Second)
		if cancelled[0]["id"] != work.ID || cancelled[0]["attempt_count"] != float64(0) {
			t.Fatal("unbound historical replay escaped the claim boundary")
		}
		dead := f.waitDeliveries("&event_id="+legacy.ID, "dead", 1, 10*time.Second)
		if dead[0]["last_error_kind"] != "config" || dead[0]["attempt_count"] != float64(1) || sink.Count() != len(reqs) {
			t.Fatal("worker did not terminally refuse a protected target")
		}

	}
}

func TestDataPlaneCredentialBoundaryProxy(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *config.Config) {
		c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
		c.MetricsToken = "https"
	}})
	ep, target := f.endpoint(nil)
	f.c.Patch("/endpoints/"+ep, map[string]any{"ip_allowlist": []string{"127.0.0.0/8"}}).Want(200)
	headers := map[string]string{"X-Forwarded-For": ids.APIToken() + ", 192.0.2.10", "X-Forwarded-Proto": "https"}
	resp, _ := raw(t, "POST", target, nil, headers)
	if resp.StatusCode != 403 || len(f.c.Get("/events").Want(200).Items()) != 0 {
		t.Fatal("filtered forwarding header changed allowlist admission")
	}
	f.c.Patch("/endpoints/"+ep, map[string]any{"ip_allowlist": []string{"192.0.2.10/32"}}).Want(200)
	resp, _ = raw(t, "POST", target, nil, headers)
	if resp.StatusCode != 200 {
		t.Fatalf("allowed sender returned %d", resp.StatusCode)
	}
	entries := f.c.Get("/events").Want(200).Items()
	if len(entries) != 1 || entries[0]["remote_addr"] != "192.0.2.10" || entries[0]["tls"] != true {
		t.Fatal("capture lost the resolved transport identity")
	}
	mock := f.c.Post("/mocks", map[string]string{"name": "proxied"}).Want(201)
	f.c.Post("/mocks/"+mock.Str("id")+"/rules", map[string]any{"name": "ok", "path": "/check", "responses": []map[string]any{{"status": 200}}}).Want(201)
	resp, _ = raw(t, "GET", mock.Str("url")+"/check", nil, headers)
	if resp.StatusCode != 200 {
		t.Fatalf("mock returned %d", resp.StatusCode)
	}
	event, err := f.env.App.Store.GetEvent(t.Context(), f.c.Workspace, resp.Header.Get("X-Wrongendpoint-Event-Id"))
	if err != nil {
		t.Fatal(err)
	}
	if event.RemoteAddr != "192.0.2.10" || !event.TLS {
		t.Fatal("mock lost the resolved transport identity")
	}
	for _, h := range event.Headers {
		if strings.HasPrefix(strings.ToLower(h.Name), "x-forwarded-") {
			t.Fatal("mock stored a protected forwarding field")
		}
	}

}

func TestDataPlaneCredentialBoundaryHistoricalAttempt(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	viewer := invite(t, f.env, f.c, "history@example.invalid", "viewer")
	ep, target := f.endpoint(nil)
	f.route(ep, []string{f.destination("receiver", newSink(t).URL, nil)}, nil)
	_, id := send(t, target, "sample", nil)
	d := f.waitDeliveries("&event_id="+id, "succeeded", 1, 10*time.Second)[0]["id"].(string)
	token := f.c.Post("/tokens", map[string]any{"name": "history", "scopes": []string{"events:read"}}).Want(201).Str("secret")
	session := f.c.HTTP.Jar.Cookies(f.env.Cfg.BaseURL)[0].Value
	_, err := f.env.App.Pool.Exec(t.Context(), "UPDATE events SET headers=$2 WHERE id=$1", id, []api.Header{{Name: "Cookie", Value: "we_session=" + session}})
	if err != nil {
		t.Fatal(err)
	}
	fields := []api.Header{
		{Name: "X-Note", Value: "first"},
		{Name: "Referer", Value: "https://app.invalid/invite/private-referrer"},
		{Name: "X-Note", Value: token},
		{Name: "Authorization", Value: "Bearer ••••••••"},
		{Name: "X-Note", Value: "last"},
		{Name: "X-Note", Value: session},
		{Name: "Cookie", Value: "••••••••"},
	}
	for _, target := range []string{"https://receiver.invalid/" + token, "https://receiver.invalid/?trace=" + token} {
		_, err := f.env.App.Pool.Exec(t.Context(), "UPDATE delivery_attempts SET request_headers=$2,request_url=$3,response_body=$4 WHERE delivery_id=$1", d, fields, target, []byte("echo private-referrer"))
		if err != nil {
			t.Fatal(err)
		}
		detail := viewer.Get("/deliveries/" + d).Want(200)
		if bytes.Contains(detail.Raw, []byte(token)) || bytes.Contains(detail.Raw, []byte(session)) || bytes.Contains(detail.Raw, []byte("private-referrer")) {
			t.Fatal("viewer received protected attempt data")
		}
		var out api.DeliveryDetail
		if err := json.Unmarshal(detail.Raw, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Attempts) != 1 || !slices.Equal(out.Attempts[0].RequestHeaders, []api.Header{fields[0], fields[3], fields[4], fields[6]}) {
			t.Fatal("safe attempt fields or destination mask changed")
		}
	}
}

func TestDataPlaneCredentialBoundaryMaskedAuthorization(t *testing.T) {
	const operator = "operator-metrics-fixture"
	f := newFixture(t, testutil.Options{Config: func(c *config.Config) { c.MetricsToken = operator }})
	viewer := invite(t, f.env, f.c, "masked@example.invalid", "viewer")
	ep, target := f.endpoint(nil)
	dest := f.destination("receiver", newSink(t).URL, nil)
	f.route(ep, []string{dest}, nil)
	_, id := send(t, target, "sample", nil)
	d := f.waitDeliveries("&event_id="+id, "succeeded", 1, 10*time.Second)[0]["id"].(string)
	ctx := t.Context()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.env.App.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	diagnostic := "receiver error while handling " + operator
	// Reproduce all three copies made by the historical completion transaction.
	exec("UPDATE events SET headers=$2 WHERE id=$1", id, []api.Header{{Name: "Authorization", Value: "Bearer " + operator}})
	exec(`UPDATE delivery_attempts SET status='failed',error_kind='http',response_status=502,
		error_message=$2,request_url='https://receiver.invalid/safe',request_headers=$3,response_headers=$4,response_body=$5
		WHERE delivery_id=$1`, d, diagnostic, []api.Header{{Name: "Authorization", Value: api.SensitiveValueMask}},
		[]api.Header{{Name: "X-Echo", Value: "operator saw " + operator}}, []byte(`{"detail":"`+operator+`"}`))
	exec("UPDATE deliveries SET status='dead',last_error=$2,last_error_kind='http',last_status_code=502 WHERE id=$1", d, diagnostic)
	exec("UPDATE destination_state SET last_error=$2,consecutive_failures=1,last_failure_at=now() WHERE destination_id=$1", dest, diagnostic)
	for _, path := range []string{"/deliveries/" + d, "/deliveries?event_id=" + id, "/destinations/" + dest, "/destinations"} {
		r := viewer.Get(path).Want(200)
		if bytes.Contains(r.Raw, []byte(operator)) || !bytes.Contains(r.Raw, []byte(api.SensitiveValueMask)) {
			t.Errorf("unprotected diagnostic at %s", path)
		}
		if strings.HasPrefix(path, "/deliveries") && (!bytes.Contains(r.Raw, []byte(`"last_status_code":502`)) || !bytes.Contains(r.Raw, []byte(`"last_error_kind":"http"`))) {
			t.Error("lost safe failure status or kind")
		}
	}
	checkAttempt := func() {
		t.Helper()
		var detail api.DeliveryDetail
		r := viewer.Get("/deliveries/" + d).Want(200)
		if err := json.Unmarshal(r.Raw, &detail); err != nil {
			t.Fatal(err)
		}
		a := detail.Attempts[0]
		if a.ResponseBody != nil || len(a.ResponseHeaders) != 0 || a.ErrorMessage != api.SensitiveValueMask || a.ErrorKind != "http" || a.ResponseStatus == nil || *a.ResponseStatus != 502 {
			t.Fatal("historical receiver evidence was not safely projected")
		}
	}
	checkAttempt()
	// Historical transformations could remove the header after deriving a
	// new field. Even an incomplete snapshot must consult its source.
	exec(`UPDATE delivery_attempts SET request_headers='[]'::jsonb, response_headers=$2,
		response_body=$3,error_message='receiver took a private branch' WHERE delivery_id=$1`, d,
		[]api.Header{{Name: "X-Result", Value: "derived"}}, []byte(`{"decision":"derived"}`))
	checkAttempt()
	// Exercise the same decision with source headers held only in the
	// authenticated sealed details.
	row, err := f.env.App.Store.GetEvent(ctx, f.c.Workspace, id)
	if err != nil {
		t.Fatal(err)
	}
	row.ID = ids.New()
	row.Headers = []api.Header{{Name: "Authorization", Value: "Bearer " + operator}}
	f.c.Patch("/workspace", map[string]bool{"encrypt_events": true}).Want(200)
	if err := f.env.App.Store.InsertEventWithDeliveries(ctx, row, nil); err != nil {
		t.Fatal(err)
	}
	exec("UPDATE deliveries SET event_id=$2 WHERE id=$1", d, row.ID)
	checkAttempt()
}

func TestDataPlaneCredentialBoundaryHistoricalTransform(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	viewer := invite(t, f.env, f.c, "transform@example.invalid", "viewer")
	ep, target := f.endpoint(nil)
	sink := newSink(t)
	sink.setHandler(func(_ int, r received) (int, string, time.Duration) {
		if ref := r.Header.Get("X-Correlation"); ref != "" {
			return 200, ref, 0
		}
		return 200, string(r.Body), 0
	})
	f.route(ep, []string{f.destination("receiver", sink.URL+"/safe", nil)}, nil)
	_, id := send(t, target, "sample", nil)
	d := f.waitDeliveries("&event_id="+id, "succeeded", 1, 10*time.Second)[0]["id"].(string)
	ctx := t.Context()
	row, err := f.env.App.Store.GetEvent(ctx, f.c.Workspace, id)
	if err != nil {
		t.Fatal(err)
	}
	safe := []api.Header{{Name: "X-Producer", Value: "first"}, {Name: "X-Producer", Value: "last"}}
	const privateURL = "https://app.invalid/invite/private-invitation"
	const session = "opaque-session-without-platform-prefix"
	for _, seal := range []bool{false, true} {
		f.c.Patch("/workspace", map[string]bool{"encrypt_events": seal}).Want(200)
		for _, protectedQuery := range []bool{false, true} {
			row.ID, row.Query, row.Headers = ids.New(), "", slices.Clone(safe)
			transform := rules.Transform{BodyExpression: "query.we_session"}
			wantEcho := session
			if protectedQuery {
				row.Query = "we_session=" + session
			} else {
				row.Headers = append(row.Headers, api.Header{Name: "Referer", Value: privateURL},
					api.Header{Name: "X-Alias", Value: "received " + privateURL})
				transform = rules.Transform{Path: `{{ headers.referer != "" ? "private-derived-path" : "public" }}`,
					SetHeaders: map[string]string{"X-Correlation": "{{ headers.referer }}",
						"X-Decision": `{{ headers.referer != "" ? "private-derived-result" : "public" }}`}}
				wantEcho = privateURL
			}
			// Reconstruct the historical worker's input before the capture
			// boundary existed. Use the real transform and local echo receiver.
			req, err := delivery.BuildRequest(ctx, row, &transform, nil, nil, sink.URL+"/safe")
			if err != nil {
				t.Fatal(err)
			}
			if protectedQuery && req.URL != sink.URL+"/safe" {
				t.Fatal("protected query reached the destination URL")
			}
			wire, fields, err := delivery.Finalize(req, delivery.DeliveryIdentity{EventID: row.ID, DeliveryID: d, Attempt: 1}, nil, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			resp, err := f.env.App.Outbound.Do(ctx, outbound.Request{Method: req.Method, URL: req.URL, Headers: wire, Body: req.Body,
				Timeout: time.Second, MaxResponseBytes: 4096})
			if err != nil || resp.Status != 200 || !bytes.Contains(resp.Body, []byte(wantEcho)) {
				t.Fatal("historical receiver failed to echo its input", err)
			}
			if err := f.env.App.Store.InsertEventWithDeliveries(ctx, row, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := f.env.App.Pool.Exec(ctx, "UPDATE deliveries SET event_id=$2,transform=$3 WHERE id=$1", d, row.ID, transform); err != nil {
				t.Fatal(err)
			}
			if _, err := f.env.App.Pool.Exec(ctx, `UPDATE delivery_attempts SET request_headers=$2, request_url=$3,
				response_body=$4, response_headers=$5, error_message=$6 WHERE delivery_id=$1`, d, fields, req.URL,
				resp.Body, []api.Header{{Name: "X-Echo", Value: wantEcho}}, "private receiver diagnostic"); err != nil {
				t.Fatal(err)
			}
			r := viewer.Get("/deliveries/" + d).Want(200)
			for _, value := range []string{session, privateURL, "private-derived", "private receiver diagnostic"} {
				if bytes.Contains(r.Raw, []byte(value)) {
					t.Fatalf("delivery exposed a derived value (sealed=%t query=%t)", seal, protectedQuery)
				}
			}
			var detail api.DeliveryDetail
			if err := json.Unmarshal(r.Raw, &detail); err != nil {
				t.Fatal(err)
			}
			a := detail.Attempts[0]
			if a.ResponseStatus == nil || *a.ResponseStatus != 200 || a.ResponseBody != nil || len(a.ResponseHeaders) != 0 ||
				a.RequestURL != api.SensitiveValueMask || a.ErrorMessage != api.SensitiveValueMask {
				t.Fatal("unexpected historical attempt projection")
			}
			if !slices.Equal(a.RequestHeaders, safe) {
				t.Fatal("historical transform lost unrelated repeated producer fields")
			}
		}
	}
}

func TestDataPlaneCredentialBoundaryGeneratedCorrelation(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, target := f.endpoint(nil)
	correlation := api.Header{Name: "X-Request-Id", Value: "downstream-correlation"}
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(correlation.Name) != correlation.Value {
			t.Error("receiver did not receive the transformed ID")
		}
		w.Header().Set(correlation.Name, r.Header.Get(correlation.Name))
		io.WriteString(w, `{"ok":true}`) //nolint:errcheck
	}))
	t.Cleanup(sink.Close)
	f.route(ep, []string{f.destination("trace", sink.URL, nil)}, map[string]any{
		"transform": map[string]any{"set_headers": map[string]string{"X-Request-Id": "downstream-correlation"}}})
	_, id := send(t, target, "sample", nil)
	d := f.waitDeliveries("&event_id="+id, "succeeded", 1, 10*time.Second)[0]["id"].(string)
	var detail api.DeliveryDetail
	if err := json.Unmarshal(f.c.Get("/deliveries/"+d).Want(200).Raw, &detail); err != nil {
		t.Fatal(err)
	}
	a := detail.Attempts[0]
	if !slices.Contains(a.RequestHeaders, correlation) || !slices.Contains(a.ResponseHeaders, correlation) ||
		a.ResponseBody == nil || a.ResponseBody.Data != `{"ok":true}` {
		t.Fatal("safe transformed request lost its receiver response")
	}
	// The previous API selects the JSON column directly into []api.Header.
	// Read the completed worker snapshot through that exact pgx conversion.
	var previous []api.Header
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT coalesce(request_headers,'[]'::jsonb)
		FROM delivery_attempts WHERE workspace_id=$1 AND delivery_id=$2`, f.c.Workspace, d).Scan(&previous); err != nil {
		t.Fatal("previous reader could not decode the current worker snapshot", err)
	}
	if !slices.Equal(previous, a.RequestHeaders) {
		t.Fatal("previous reader saw different request headers")
	}
	// An intermediate worker used an object envelope. Retained attempts in
	// that form still carry their original classification.
	if _, err := f.env.App.Pool.Exec(t.Context(), `UPDATE delivery_attempts SET request_headers=
		jsonb_build_object('headers',$2::jsonb,'policy','public-v1','protected',false) WHERE delivery_id=$1`, d, previous); err != nil {
		t.Fatal(err)
	}
	var intermediate api.DeliveryDetail
	if err := json.Unmarshal(f.c.Get("/deliveries/"+d).Want(200).Raw, &intermediate); err != nil || !reflect.DeepEqual(intermediate.Attempts, detail.Attempts) {
		t.Fatal("object-format attempt changed after upgrade", err)
	}

}

func TestDataPlaneCredentialBoundaryPreviousAttemptReader(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, target := f.endpoint(nil)
	const private = "https://app.invalid/invite/private-worker-reference"
	f.route(ep, []string{f.destination("receiver", newSink(t).URL, nil)}, map[string]any{
		"transform": map[string]any{"set_headers": map[string]string{"Referer": private, "X-Copy": private}},
	})
	_, id := send(t, target, "sample", nil)
	d := f.waitDeliveries("&event_id="+id, "succeeded", 1, 10*time.Second)[0]["id"].(string)
	// Earlier readers apply display masks but know nothing about the policy
	// marker. Their direct pgx array projection must itself be safe to read.
	var headers, response []api.Header
	var targetURL string
	var body []byte
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT coalesce(request_headers,'[]'::jsonb),request_url,
		coalesce(response_headers,'[]'::jsonb),response_body FROM delivery_attempts
		WHERE workspace_id=$1 AND delivery_id=$2`, f.c.Workspace, d).Scan(&headers, &targetURL, &response, &body); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(headers, []api.Header{{Name: "X-Wrongendpoint-Delivery-Id", Value: d}}) ||
		targetURL != api.SensitiveValueMask || len(response) != 0 || len(body) != 0 {
		t.Fatal("previous reader could open private dispatch data")
	}
	var current api.DeliveryDetail
	if err := json.Unmarshal(f.c.Get("/deliveries/"+d).Want(200).Raw, &current); err != nil {
		t.Fatal(err)
	}
	if a := current.Attempts[0]; a.ResponseBody != nil || a.ResponseStatus == nil || *a.ResponseStatus != 200 {
		t.Fatal("current reader lost the dispatch classification")
	}
}

func TestDataPlaneCredentialBoundaryProtectedObjectAttempt(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	viewer := invite(t, f.env, f.c, "object-reader@example.invalid", "viewer")
	ep, target := f.endpoint(nil)
	f.route(ep, []string{f.destination("receiver", newSink(t).URL, nil)}, nil)
	_, id := send(t, target, "sample", nil)
	d := f.waitDeliveries("&event_id="+id, "succeeded", 1, 10*time.Second)[0]["id"].(string)

	// The intermediate worker marked protected dispatches but persisted the
	// complete request alongside the mark, including transformed copies.
	const referrer = "https://app.invalid/invite/private-worker-reference"
	identity := api.Header{Name: delivery.HeaderDeliveryID, Value: d}
	fields := []api.Header{
		{Name: "Referer", Value: referrer}, {Name: "X-Copy", Value: referrer},
		{Name: delivery.HeaderDeliveryID, Value: ids.New()}, identity,
	}
	_, err := f.env.App.Pool.Exec(t.Context(), `UPDATE delivery_attempts SET request_headers=
		jsonb_build_object('headers',$2::jsonb,'policy','public-v1','protected',true),
		request_url='https://receiver.invalid/derived-path', request_body_size=123,
		response_headers=$3, response_body=$4, response_truncated=true, error_message=$5
		WHERE delivery_id=$1`, d, fields, []api.Header{{Name: "X-Echo", Value: referrer}}, []byte(referrer), referrer)
	if err != nil {
		t.Fatal(err)
	}
	r := viewer.Get("/deliveries/" + strings.ToUpper(d)).Want(200)
	var detail api.DeliveryDetail
	if err := json.Unmarshal(r.Raw, &detail); err != nil || len(detail.Attempts) != 1 {
		t.Fatal("expected the protected attempt", err)
	}
	a := detail.Attempts[0]
	if bytes.Contains(r.Raw, []byte(referrer)) || a.RequestURL != api.SensitiveValueMask || a.RequestBodySize != 0 ||
		!slices.Equal(a.RequestHeaders, []api.Header{identity}) || a.ResponseStatus == nil || *a.ResponseStatus != 200 ||
		len(a.ResponseHeaders) != 0 || a.ResponseBody != nil || a.ResponseTruncated || a.ErrorMessage != api.SensitiveValueMask {
		t.Fatal("viewer received an incorrect protected object projection")
	}
}

func TestDataPlaneCredentialBoundaryHistoricalSearch(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *config.Config) { c.Role = "api" }})
	viewer := invite(t, f.env, f.c, "search@example.invalid", "viewer")
	_, target := f.endpoint(nil)
	_, id := send(t, target, "sample", nil)
	row, err := f.env.App.Store.GetEvent(t.Context(), f.c.Workspace, id)
	if err != nil {
		t.Fatal(err)
	}
	// Leave more old projections than one repair transaction can process.
	const originalCount = 35
	for i := 1; i < originalCount; i++ {
		row.ID = ids.New()
		if err := f.env.App.Store.InsertEventWithDeliveries(t.Context(), row, nil); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	pool, err := db.Connect(ctx, f.env.DBURL, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	// Pin a real monitor checkpoint while the old writer changes rows above
	// and below its cursor. The writer's shutdown leaves that cursor durable.
	checkpoint, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer checkpoint.Rollback(context.Background()) //nolint:errcheck
	testutil.Eventually(t, 10*time.Second, "monitor to checkpoint its first page", func() bool {
		var pinned bool
		if err := checkpoint.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM idempotency_keys
			WHERE workspace_id=$1 AND actor='system:search-repair' AND response IS NOT NULL FOR UPDATE)`, f.c.Workspace).Scan(&pinned); err != nil {
			t.Fatal(err)
		}
		return pinned
	})
	fields := []api.Header{{Name: "Referer", Value: "/invite/private-referrer"}, {Name: "X-Note", Value: "producer-parcels"}}
	_, err = f.env.App.Pool.Exec(t.Context(), "UPDATE events SET headers=$2,search_text=$3 WHERE endpoint_id=$1", row.EndpointID, fields, "/invite/private-referrer producer-parcels")
	if err != nil {
		t.Fatal(err)
	}
	// Sealed legacy projections contained only the path. A protected path
	// must not count towards search pagination, even if it sorts first.
	f.c.Patch("/workspace", map[string]bool{"encrypt_events": true}).Want(200)
	row.Path = "/safe-sealed-path"
	row.ID = ids.New()
	if err := f.env.App.Store.InsertEventWithDeliveries(ctx, row, nil); err != nil {
		t.Fatal(err)
	}
	row.Path = "/producer-parcels/private-sealed-marker"
	row.Headers = []api.Header{{Name: "Cookie", Value: "we_session=private-sealed-marker"}}
	var blockID string
	const hiddenCount = 70
	const totalRows = originalCount + 1 + hiddenCount
	for i := 0; i < hiddenCount; i++ {
		row.ID = ids.New()
		if i == 0 {
			blockID = row.ID
		}
		if err := f.env.App.Store.InsertEventWithDeliveries(ctx, row, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.env.App.Pool.Exec(ctx, "UPDATE events SET search_text=lower(path) WHERE sealed_meta IS NOT NULL"); err != nil {
		t.Fatal(err)
	}
	// Use a dedicated pool to count the actual SQL reads, independent of
	// background activity. A per-candidate decrypt/filter loop needs 35+.
	reader := store.New(pool, f.env.App.Store.Box, f.env.Cfg)
	checkSingleRead := func() {
		t.Helper()
		before := pool.Stat().AcquireCount()
		page, err := reader.ListEvents(ctx, viewer.Workspace, store.EventFilter{Search: "private-sealed-marker"}, store.PageParams{Limit: 1})
		if err != nil || len(page.Items) != 0 || page.HasMore || pool.Stat().AcquireCount()-before != 1 {
			t.Fatal("hidden matches required extra page reads or changed pagination", err)
		}
	}
	checkSingleRead()
	if len(viewer.Get("/events?q=private-sealed-marker").Want(200).Items()) != 0 {
		t.Fatal("sealed path disclosed its protected marker")
	}
	if len(viewer.Get("/events?q=private-referrer").Want(200).Items()) != 0 {
		t.Error("legacy search disclosed private marker before repair")
	}
	dbURL := f.env.DBURL
	f.env.Stop()
	if err := checkpoint.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// Hold one old row across startup. Other batches can commit and the API
	// must serve while this batch waits. Stop the process mid-repair.
	lock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(context.Background()) //nolint:errcheck
	if _, err := lock.Exec(ctx, "SELECT id FROM events WHERE id=$1 FOR UPDATE", blockID); err != nil {
		t.Fatal(err)
	}
	partial := testutil.Start(t, testutil.Options{DBURL: dbURL})
	countRepaired := func() int {
		var n int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM events WHERE starts_with(search_text,'PUBLIC')").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	deadline := time.Now().Add(5 * time.Second)
	for countRepaired() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	n := countRepaired()
	if n == 0 || n >= totalRows {
		t.Fatal("expected a committed, incomplete repair", n)
	}
	pv := partial.NewClient()
	pv.Post("/auth/login", map[string]string{"email": "search@example.invalid", "password": "another long password"}).Want(200)
	pv.Workspace = viewer.Workspace
	if len(pv.Get("/events?q=private-referrer").Want(200).Items()) != 0 {
		t.Fatal("pending projection was searchable")
	}
	partial.Stop()
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	env := testutil.Start(t, testutil.Options{DBURL: dbURL})
	testutil.Eventually(t, 5*time.Second, "restart to finish historical repair and commit its checkpoint", func() bool {
		if countRepaired() != totalRows {
			return false
		}
		var complete bool
		if err := pool.QueryRow(ctx, `SELECT status IS NOT DISTINCT FROM 200 FROM idempotency_keys
			WHERE workspace_id=$1 AND actor='system:search-repair' AND request_hash=$2`, viewer.Workspace, ids.Hash(env.Cfg.PublicSearchVersion())).Scan(&complete); err != nil {
			t.Fatal(err)
		}
		return complete
	})
	checkSingleRead()
	v := env.NewClient()
	v.Post("/auth/login", map[string]string{"email": "search@example.invalid", "password": "another long password"}).Want(200)
	v.Workspace = viewer.Workspace
	if len(v.Get("/events?q=private-referrer").Want(200).Items()) != 0 {
		t.Error("rebuilt search disclosed private marker")
	}
	items := v.Get("/events?q=producer-parcels").Want(200).Items()
	if len(items) != originalCount || items[len(items)-1]["id"] != id {
		t.Error("rebuilt search did not preserve all producer matches")
	}
	if len(v.Get("/events?q=safe-sealed-path").Want(200).Items()) != 1 {
		t.Fatal("safe legacy sealed path lost its search entry")
	}
	pg := v.Get("/events?q=producer-parcels&limit=1").Want(200)
	if len(pg.Items()) != 1 || pg.Items()[0]["id"] == row.ID || pg.Map()["has_more"] != true {
		t.Error("protected path changed the visible search page")
	}
	// A completed repair uses only its durable record on subsequent starts.
	// An exclusive event-table lock would time out even a zero-match scan.
	env.Stop()
	lock, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(context.Background()) //nolint:errcheck
	if _, err := lock.Exec(ctx, "LOCK events IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := reader.RebuildPublicSearch(limited); err != nil {
		t.Fatal("completed repair revisited events", err)
	}
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// Credential rotation invalidates the old completion record as well as
	// the projection. An old path match must disappear before the rebuild.
	cfg := *env.Cfg
	cfg.MetricsToken = "safe-sealed-path"
	rotated := store.New(pool, reader.Box, &cfg)
	for _, pending := range []bool{true, false} {
		if !pending {
			if err := rotated.RebuildPublicSearch(ctx); err != nil {
				t.Fatal(err)
			}
		}
		result, err := rotated.ListEvents(ctx, viewer.Workspace, store.EventFilter{Search: "safe-sealed-path"}, store.PageParams{})
		if err != nil || len(result.Items) != 0 {
			t.Fatal("stale search policy exposed a protected path", err)
		}
	}
}

// A restart can land between any two monitor transactions, even when every
// projection is current and a monitor still has a clean suffix to inspect.
func TestDataPlaneCredentialBoundaryHistoricalSearchReopen(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *config.Config) { c.Role = "api" }})
	ep, _ := f.endpoint(nil)
	ctx := t.Context()
	pool, err := db.Connect(ctx, f.env.DBURL, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	st := store.New(pool, f.env.App.Store.Box, f.env.Cfg)
	f.env.Stop()
	ws := f.c.Workspace
	_, err = pool.Exec(ctx, `INSERT INTO events(id,workspace_id,endpoint_id,source,received_at,method,path,headers,body,body_size)
		SELECT gen_random_uuid(),$1,$2,'endpoint',now(),'GET','/sample','[]','',0 FROM generate_series(1,35)`, ws, ep)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RebuildPublicSearch(ctx); err != nil {
		t.Fatal(err)
	}
	reopen := func(t *testing.T, holdCheckpoint bool) {
		t.Helper()
		lock, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Rollback(ctx)
		if _, err := lock.Exec(ctx, "LOCK events IN ACCESS EXCLUSIVE MODE"); err != nil {
			t.Fatal(err)
		}
		if holdCheckpoint {
			if _, err := lock.Exec(ctx, `SELECT 1 FROM idempotency_keys WHERE workspace_id=$1 AND actor='system:search-repair' FOR UPDATE`, ws); err != nil {
				t.Fatal(err)
			}
		}
		limited, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := st.RebuildPublicSearch(limited); err != nil {
			t.Fatal("completed generation blocked on reopen", err)
		}
	}
	t.Run("monitor holds checkpoint", func(t *testing.T) { reopen(t, true) })

	// Commit a late write into the first page, then stop the monitor at the
	// next checkpoint. The last stale row and its cursor have committed.
	if _, err := pool.Exec(ctx, `UPDATE events SET search_text='legacy' WHERE id=(SELECT id FROM events ORDER BY id DESC LIMIT 1);
		CREATE FUNCTION interrupt_next_page() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'interrupted monitor page'; END $$;
		CREATE TRIGGER interrupt_next_page BEFORE UPDATE ON idempotency_keys FOR EACH ROW
		WHEN (OLD.actor='system:search-repair' AND OLD.response IS NOT NULL) EXECUTE FUNCTION interrupt_next_page()`); err != nil {
		t.Fatal(err)
	}
	monitor, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := st.MonitorPublicSearch(monitor); err == nil || !strings.Contains(err.Error(), "interrupted monitor page") {
		t.Fatalf("expected interruption on the following page, got %v", err)
	}
	var current int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM events WHERE starts_with(search_text,$1)", f.env.Cfg.PublicSearchVersion()).Scan(&current); err != nil || current != 35 {
		t.Fatalf("before restart %d of 35 projections were current: %v", current, err)
	}
	t.Run("interrupted after last stale row", func(t *testing.T) { reopen(t, false) })
}

func TestDataPlaneCredentialBoundaryHistoricalSearchLockedPage(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, target := f.endpoint(nil)
	_, lockedID := send(t, target, "first", nil)
	_, availableID := send(t, target, "second", nil)
	ctx := t.Context()
	pool, err := db.Connect(ctx, f.env.DBURL, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	dbURL := f.env.DBURL
	f.env.Stop()

	// A different credential policy forces an initial scan, even when the
	// outgoing API finished its own scan before it stopped.
	policy := func(c *config.Config) { c.Role, c.MetricsToken = "api", "new-search-policy" }
	cfg := *f.env.Cfg
	policy(&cfg)
	lock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(ctx) //nolint:errcheck
	if _, err := lock.Exec(ctx, "SELECT id FROM events WHERE id=$1 FOR UPDATE", lockedID); err != nil {
		t.Fatal(err)
	}
	partial := testutil.Start(t, testutil.Options{DBURL: dbURL, Config: policy})
	current := func(id string) bool {
		t.Helper()
		var indexed bool
		if err := pool.QueryRow(ctx, "SELECT starts_with(search_text,$2) FROM events WHERE id=$1", id, cfg.PublicSearchVersion()).Scan(&indexed); err != nil {
			t.Fatal(err)
		}
		return indexed
	}
	testutil.Eventually(t, 5*time.Second, "available event in the locked page to be repaired", func() bool { return current(availableID) })
	var incomplete bool
	if err := pool.QueryRow(ctx, `SELECT status IS NULL AND response IS NULL FROM idempotency_keys
		WHERE workspace_id=$1 AND actor='system:search-repair' AND request_hash=$2`,
		f.c.Workspace, ids.Hash(cfg.PublicSearchVersion())).Scan(&incomplete); err != nil || !incomplete || current(lockedID) {
		t.Fatal("repair advanced past a busy event", err)
	}
	partial.Stop()
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	testutil.Start(t, testutil.Options{DBURL: dbURL, Config: policy})
	testutil.Eventually(t, 5*time.Second, "restart to repair the deferred event", func() bool { return current(lockedID) })
}

func TestDataPlaneCredentialBoundaryLateSearchWrite(t *testing.T) {
	withToken := func(token string) func(*config.Config) {
		return func(c *config.Config) { c.Role, c.MetricsToken = "api", token }
	}
	const protected = "operator-generation-two"
	old := newFixture(t, testutil.Options{Config: withToken("previous-generation")})
	_, target := old.endpoint(nil)
	_, id := send(t, target, "sample", nil)
	ctx := t.Context()
	row, err := old.env.App.Store.GetEvent(ctx, old.c.Workspace, id)
	if err != nil {
		t.Fatal(err)
	}
	opts := testutil.Options{DBURL: old.env.DBURL, Config: withToken(protected)}
	current := testutil.Start(t, opts)
	testutil.Eventually(t, 5*time.Second, "current generation to finish initial repair", func() bool {
		var done bool
		err := current.App.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM idempotency_keys
			WHERE workspace_id=$1 AND actor='system:search-repair' AND status=200 AND request_hash=$2)`,
			old.c.Workspace, ids.Hash(current.Cfg.PublicSearchVersion())).Scan(&done)
		return err == nil && done
	})
	current.Stop()
	// Commit a previous-generation row after completion while the current
	// API is offline. It sorts behind the UUIDs seen by the initial rebuild.
	row.ID = oldID(time.Hour, 17)
	row.Headers = []api.Header{{Name: "X-Late", Value: "late-producer-parcels"}, {Name: "X-Operator", Value: protected}}
	if err := old.env.App.Store.InsertEventWithDeliveries(ctx, row, nil); err != nil {
		t.Fatal(err)
	}
	list := func(st *store.Store, term string) []api.Event {
		t.Helper()
		p, err := st.ListEvents(ctx, old.c.Workspace, store.EventFilter{Search: term}, store.PageParams{})
		if err != nil {
			t.Fatal(err)
		}
		return p.Items
	}
	if len(list(old.env.App.Store, protected)) != 1 {
		t.Fatal("previous writer did not persist its own search generation")
	}
	current = testutil.Start(t, opts)
	testutil.Eventually(t, 15*time.Second, "late write to become searchable", func() bool {
		if len(list(current.App.Store, protected)) != 0 {
			t.Fatal("late old-generation write exposed protected search text")
		}
		items := list(current.App.Store, "late-producer-parcels")
		return len(items) == 1 && items[0].ID == row.ID
	})
	if len(list(current.App.Store, protected)) != 0 {
		t.Fatal("repair indexed a newly protected literal")
	}
}

func TestDataPlaneCredentialBoundarySearchRepairOwnerRetires(t *testing.T) {
	const safe = "safe-producer-parcels"
	const protected = "current-private-search-token"
	current := newFixture(t, testutil.Options{Config: func(c *config.Config) { c.Role, c.MetricsToken = "api", protected }})
	viewer := invite(t, current.env, current.c, "repair-reader@example.invalid", "viewer")
	_, target := current.endpoint(nil)
	// Seed a retained original whose ordinary header contains a literal
	// that only the current generation treats as protected.
	_, id := send(t, target, "sample", nil)
	ctx := t.Context()
	pool := current.env.App.Pool
	_, err := pool.Exec(ctx, `UPDATE events SET headers=$2, search_text='legacy' WHERE id=$1`, id,
		[]api.Header{{Name: "X-Note", Value: safe}, {Name: "X-Operator", Value: protected}})
	if err != nil {
		t.Fatal(err)
	}
	matches := func(st *store.Store, term string) []api.Event {
		t.Helper()
		page, err := st.ListEvents(ctx, current.c.Workspace, store.EventFilter{Search: term}, store.PageParams{})
		if err != nil {
			t.Fatal(err)
		}
		return page.Items
	}
	currentRepaired := func() bool {
		if len(matches(current.env.App.Store, protected)) != 0 {
			t.Fatal("current API exposed the protected search literal")
		}
		items := matches(current.env.App.Store, safe)
		return len(items) == 1 && items[0].ID == id
	}
	testutil.Eventually(t, 10*time.Second, "current generation to index the safe field", currentRepaired)

	previous := testutil.Start(t, testutil.Options{DBURL: current.env.DBURL,
		Config: func(c *config.Config) { c.Role, c.MetricsToken = "api", "previous-generation" }})
	testutil.Eventually(t, 5*time.Second, "previous replica to finish its repair", func() bool {
		return len(matches(previous.App.Store, protected)) == 1
	})
	if currentRepaired() {
		t.Fatal("current replica searched a previous-generation projection")
	}
	previous.Stop()
	testutil.Eventually(t, 25*time.Second, "running API to recover the retired replica's repair", currentRepaired)
	items := viewer.Get("/events?q=" + safe).Want(200).Items()
	if len(items) != 1 || items[0]["id"] != id || len(viewer.Get("/events?q="+protected).Want(200).Items()) != 0 {
		t.Fatal("viewer search did not recover its credential-filtered results")
	}
}

func TestDataRoutePolicyReservedRegistration(t *testing.T) {
	p := httpapi.RoutePolicy{Origin: "data", Credentials: "strip", Caller: "public", Action: "capture", Cache: "no-store", Response: "sandbox", Log: "route-only"}
	defer func() {
		if recover() == nil {
			t.Fatal("reserved child registered")
		}
	}()
	new(httpapi.RouteMux).Handle("/internal/return/child", p, http.NotFoundHandler())
}

func TestDataRoutePolicyAuthoritiesAndMethodSeries(t *testing.T) {
	for _, separate := range []bool{false, true} {
		f := newFixture(t, testutil.Options{Config: func(c *config.Config) {
			if separate {
				u := *c.BaseURL
				u.Host = "ingest.localhost:" + u.Port()
				c.IngestBaseURL = &u
			}
		}})
		_, target := f.endpoint(nil)
		u, _ := url.Parse(target)
		request := func(method, path, host string) (int, string) {
			req, _ := http.NewRequest(method, f.env.BaseURL+path, nil)
			req.Host = host
			resp, err := f.c.HTTP.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			return resp.StatusCode, string(b)
		}
		for _, path := range []string{"/api/v1/instance", "/", u.Path, "/metrics"} {
			if status, _ := request("GET", path, "unknown.invalid"); status != 404 {
				t.Errorf("unknown authority reached %s", path)
			}
		}
		if status, _ := request("GET", "/healthz", "unknown.invalid"); status != 200 {
			t.Error("local probe refused")
		}
		for _, host := range []string{f.env.Cfg.BaseURL.Host, u.Host} {
			if status, _ := request("GET", "/internal/return/child", host); status != 404 {
				t.Error("reserved route accepted")
			}
		}
		otherCount := func() float64 {
			status, scrape := request("GET", "/metrics", f.env.Cfg.BaseURL.Host)
			if status != 200 || strings.Contains(scrape, "UNREGISTERED") {
				t.Fatal("unbounded method counter")
			}
			for line := range strings.SplitSeq(scrape, "\n") {
				if value, ok := strings.CutPrefix(line, `wrongendpoint_api_requests_total{class="4xx",method="OTHER"} `); ok {
					n, err := strconv.ParseFloat(value, 64)
					if err != nil {
						t.Fatal(err)
					}
					return n
				}
			}
			return 0
		}
		before := otherCount()
		for _, method := range []string{"UNREGISTEREDONE", "UNREGISTEREDTWO", "UNREGISTEREDTHREE"} {
			if status, _ := request(method, "/api/v1/instance", "unknown.invalid"); status != 404 {
				t.Error("denied method reached API")
			}
		}
		if otherCount()-before != 3 {
			t.Error("denied unsupported methods did not increment one series three times")
		}
		if len(f.c.Get("/events").Want(200).Items()) != 0 {
			t.Error("unknown authority created event")
		}
	}
}
