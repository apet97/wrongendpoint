package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/httpapi"
	"github.com/apet97/wrongendpoint/internal/ids"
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
				req.Header["Cookie"] = []string{"we_session=" + session + "; trace=a", "team=we_design-v2", "trace=b; we_oidc_browser=oidc-private-marker"}
				req.Header["Authorization"] = []string{"bEaReR\t" + token, "Bearer producer"}
				req.Header["X-Shipping-Note"] = shippingNotes
				req.Header.Add("X-Shipping-Note", token)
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
		legacy.Headers = []api.Header{{Name: "Cookie", Value: "trace=keep; we_session=" + secret}, {Name: "Referer", Value: "/invite/" + secret}}
		if err := f.env.App.Store.InsertEventWithDeliveries(t.Context(), &legacy, nil); err != nil {
			t.Fatal(err)
		}
		detail := f.c.Get("/events/" + legacy.ID + "?reveal=true").Want(200)
		if bytes.Contains(detail.Raw, []byte(secret)) || !bytes.Contains(detail.Raw, []byte("trace=keep")) || detail.Map()["payload_sealed"] != seal {
			t.Fatal("legacy reveal projection mismatch")
		}
		f.c.Post("/replays", map[string]any{"event_ids": []string{legacy.ID}, "target": "destination", "destination_id": dest}).Want(201)
		f.waitDeliveries("&event_id="+legacy.ID, "succeeded", 1, 10*time.Second)
		reqs := sink.Requests()
		wire := reqs[len(reqs)-1].Header
		if !slices.Equal(wire.Values("Cookie"), []string{"trace=keep"}) || wire.Get("Referer") != "" {
			t.Fatal("legacy replay exposed platform fields")
		}

		legacy.ID = ids.New()
		legacy.Query = "we_session=" + secret
		work := store.NewDelivery{ID: ids.New(), EventID: legacy.ID, DestinationID: dest, Trigger: "replay", MaxAttempts: 3, DeadlineAt: time.Now().Add(time.Minute)}
		if err := f.env.App.Store.InsertEventWithDeliveries(t.Context(), &legacy, []store.NewDelivery{work}); err != nil {
			t.Fatal(err)
		}
		f.c.Get("/events/" + legacy.ID + "?reveal=true").Want(403)
		list := f.c.Get("/events").Want(200)
		if bytes.Contains(list.Raw, []byte(secret)) || !bytes.Contains(list.Raw, []byte("[protected]")) {
			t.Fatal("legacy summary exposed its protected target")
		}
		dead := f.waitDeliveries("&event_id="+legacy.ID, "dead", 1, 10*time.Second)
		if dead[0]["last_error_kind"] != "config" || dead[0]["attempt_count"] != float64(1) || sink.Count() != len(reqs) {
			t.Fatal("worker did not terminally refuse a protected target")
		}

	}
}
