package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
)

func raw(t testing.TB, method, url string, body []byte, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func TestCaptureFidelity(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	id, url := f.endpoint(nil)

	// Binary bytes survive byte for byte, including NUL and invalid UTF-8.
	binary := []byte{0x00, 0xff, 0xfe, 0x01, 'a', 0x80, 0x00}
	resp, _ := raw(t, "PUT", url+"/files/a%2Fb?x=1&x=2&token=s3cret", binary, map[string]string{"Content-Type": "application/octet-stream", "X-Trace": "abc", "Authorization": "Bearer inbound-credential"})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	eventID := resp.Header.Get("X-Wrongendpoint-Event-Id")
	ev := f.c.Get("/events/" + eventID).Want(200).Map()
	if ev["method"] != "PUT" || ev["path"] != "/files/a%2Fb" || ev["content_type"] != "application/octet-stream" || ev["body_size"] != float64(len(binary)) ||
		ev["endpoint_id"] != id || ev["source"] != "endpoint" || ev["remote_addr"] != "127.0.0.1" || ev["proto"] != "HTTP/1.1" || ev["request_id"] == "" {
		t.Fatalf("metadata: %v", ev)
	}
	body := ev["body"].(map[string]any)
	decoded, _ := base64.StdEncoding.DecodeString(body["data"].(string))
	if body["encoding"] != "base64" || !bytes.Equal(decoded, binary) {
		t.Fatalf("binary body: %v", body)
	}
	// The raw download returns the exact bytes as an attachment that browsers will not render.
	dl := f.c.Get("/events/" + eventID + "/body").Want(200)
	if !bytes.Equal(dl.Raw, binary) || dl.Header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(dl.Header.Get("Content-Disposition"), "attachment") ||
		dl.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("download: %q %v", dl.Raw, dl.Header)
	}
	// Default redaction: credentials are masked in the display representation only.
	headers := map[string]string{}
	for _, h := range ev["headers"].([]any) {
		headers[h.(map[string]any)["name"].(string)] = h.(map[string]any)["value"].(string)
	}
	if headers["Authorization"] != "[REDACTED]" || headers["X-Trace"] != "abc" || ev["redacted"] != true {
		t.Fatalf("header redaction: %v", headers)
	}
	if !strings.Contains(ev["query"].(string), "x=1&x=2") || strings.Contains(ev["query"].(string), "s3cret") {
		t.Fatalf("query redaction: %v", ev["query"])
	}
	// The list returns the same masked query string as the detail.
	if list := string(f.c.Get("/events?limit=100").Want(200).Raw); strings.Contains(list, "s3cret") || !strings.Contains(list, "x=1&x=2") {
		t.Fatalf("the event list leaks a masked query parameter: %s", list)
	}
	revealed := f.c.Get("/events/" + eventID + "?reveal=true").Want(200).Map()
	if !strings.Contains(revealed["query"].(string), "token=s3cret") || revealed["redacted"] != false {
		t.Fatalf("reveal: %v", revealed["query"])
	}
	found := false
	for _, e := range f.c.Get("/audit-log?action=event.reveal").Want(200).Items() {
		found = found || e["target_id"] == eventID
	}
	if !found {
		t.Fatal("revealing redacted values must be audited")
	}

	// Content types: JSON, XML, form, multipart, text, empty body, every method.
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	fw, _ := mw.CreateFormFile("file", "hello.txt")
	fw.Write([]byte("hello multipart")) //nolint:errcheck
	mw.WriteField("note", "n")          //nolint:errcheck
	mw.Close()
	cases := []struct{ method, ct, body string }{
		{"POST", "application/json", `{"a":1}`},
		{"POST", "application/xml", `<a><b>1</b></a>`},
		{"POST", "application/x-www-form-urlencoded", `a=1&b=two`},
		{"POST", mw.FormDataContentType(), mp.String()},
		{"PATCH", "text/plain; charset=utf-8", "plain ✓ text"},
		{"DELETE", "", ""},
		{"GET", "", ""},
		{"OPTIONS", "", ""},
	}
	for _, c := range cases {
		resp, _ := raw(t, c.method, url, []byte(c.body), map[string]string{"Content-Type": c.ct})
		if resp.StatusCode != 200 {
			t.Fatalf("%s %s: status %d", c.method, c.ct, resp.StatusCode)
		}
		ev := f.c.Get("/events/" + resp.Header.Get("X-Wrongendpoint-Event-Id")).Want(200).Map()
		b := ev["body"].(map[string]any)
		if ev["method"] != c.method || b["encoding"] != "utf8" || b["data"] != c.body || b["redacted"] != false {
			t.Errorf("%s %s: stored %v", c.method, c.ct, b)
		}
	}
	// HEAD is captured too (no response body by protocol).
	if resp, _ := raw(t, "HEAD", url, nil, nil); resp.StatusCode != 200 {
		t.Fatalf("HEAD: %d", resp.StatusCode)
	}
}

func TestIngestLimitsAndStates(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	id, url := f.endpoint(map[string]any{"max_body_bytes": 2048, "rate_limit_per_sec": 5})
	// Size limit.
	if resp, body := raw(t, "POST", url, bytes.Repeat([]byte("a"), 2049), nil); resp.StatusCode != 413 || !strings.Contains(string(body), "payload_too_large") {
		t.Fatalf("oversized body: %d %s", resp.StatusCode, body)
	}
	if resp, _ := raw(t, "POST", url, bytes.Repeat([]byte("a"), 2048), nil); resp.StatusCode != 200 {
		t.Fatalf("body at the limit: %d", resp.StatusCode)
	}
	// Unknown endpoint and malformed tokens.
	for _, u := range []string{f.env.BaseURL + "/in/aaaaaaaaaaaaaaaaaaaaaaaaaa", f.env.BaseURL + "/in/x", f.env.BaseURL + "/in/"} {
		if resp, _ := raw(t, "POST", u, nil, nil); resp.StatusCode != 404 {
			t.Fatalf("%s: %d", u, resp.StatusCode)
		}
	}
	// Rate limit: burst of 10, then 5 per second.
	limited := 0
	for i := 0; i < 40; i++ {
		resp, _ := raw(t, "POST", url, []byte("{}"), nil)
		if resp.StatusCode == 429 {
			limited++
			if resp.Header.Get("Retry-After") == "" {
				t.Fatal("429 without Retry-After")
			}
		}
	}
	if limited < 20 {
		t.Fatalf("rate limit not enforced: only %d of 40 limited", limited)
	}
	// Paused: 503 and nothing recorded. Archived: 410.
	before := len(f.c.Get("/events?endpoint_id=" + id).Want(200).Items())
	f.c.Patch("/endpoints/"+id, map[string]any{"paused": true}).Want(200)
	time.Sleep(1100 * time.Millisecond) // let the rate limiter refill
	if resp, _ := raw(t, "POST", url, []byte("{}"), nil); resp.StatusCode != 503 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("paused: %d", resp.StatusCode)
	}
	f.c.Patch("/endpoints/"+id, map[string]any{"paused": false, "archived": true}).Want(200)
	if resp, _ := raw(t, "POST", url, []byte("{}"), nil); resp.StatusCode != 410 {
		t.Fatalf("archived: %d", resp.StatusCode)
	}
	if after := len(f.c.Get("/events?endpoint_id=" + id).Want(200).Items()); after != before {
		t.Fatalf("paused or archived endpoints must not record: %d -> %d", before, after)
	}
	if n := len(f.c.Get("/endpoints").Want(200).Items()); n != 0 {
		t.Fatalf("archived endpoints are hidden by default: %d", n)
	}
	if n := len(f.c.Get("/endpoints?include_archived=true").Want(200).Items()); n != 1 {
		t.Fatalf("include_archived: %d", n)
	}
	// Rotating the URL retires the old one.
	id2, url2 := f.endpoint(nil)
	newURL := f.c.Post("/endpoints/"+id2+"/rotate-url", nil).Want(200).Str("url")
	if resp, _ := raw(t, "POST", url2, nil, nil); resp.StatusCode != 404 {
		t.Fatalf("old url after rotation: %d", resp.StatusCode)
	}
	if resp, _ := raw(t, "POST", newURL, nil, nil); resp.StatusCode != 200 {
		t.Fatalf("new url: %d", resp.StatusCode)
	}
}

func TestStorageQuota(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	f.c.Patch("/workspace", map[string]any{"max_events": 3}).Want(200)
	_, url := f.endpoint(nil)
	codes := map[int]int{}
	for i := 0; i < 6; i++ {
		resp, _ := raw(t, "POST", url, []byte(`{"n":1}`), nil)
		codes[resp.StatusCode]++
	}
	if codes[200] != 3 || codes[507] != 3 {
		t.Fatalf("quota of 3 events: %v", codes)
	}
	usage := f.c.Get("/workspace/usage").Want(200).Map()
	if usage["event_count"] != float64(3) || usage["max_events"] != float64(3) || usage["storage_bytes"] != float64(21) {
		t.Fatalf("usage: %v", usage)
	}
	// Deleting events frees quota.
	events := f.c.Get("/events").Want(200).Items()
	f.c.Delete("/events/" + events[0]["id"].(string)).Want(204)
	if resp, _ := raw(t, "POST", url, []byte(`{}`), nil); resp.StatusCode != 200 {
		t.Fatalf("after delete: %d", resp.StatusCode)
	}
}

func TestConfiguredResponse(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	_, url := f.endpoint(map[string]any{"response_status": 202, "response_body": `<script>alert(1)</script>`,
		"response_headers": map[string]string{"Content-Type": "text/html", "X-Custom": "yes"}, "response_delay_ms": 250})
	start := time.Now()
	resp, body := raw(t, "POST", url, []byte("{}"), nil)
	if resp.StatusCode != 202 || string(body) != `<script>alert(1)</script>` || resp.Header.Get("X-Custom") != "yes" {
		t.Fatalf("configured response: %d %s", resp.StatusCode, body)
	}
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("delay not applied: %s", d)
	}
	// Whatever the user configures, the response is sandboxed away from the application origin.
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("untrusted responses must be sandboxed: %q", csp)
	}
	// Headers that change browser security state cannot be configured.
	for _, h := range []string{"Set-Cookie", "Content-Security-Policy", "Strict-Transport-Security", "Clear-Site-Data", "Service-Worker-Allowed", "bad name"} {
		f.c.Post("/endpoints", map[string]any{"name": "x", "response_headers": map[string]string{h: "v"}}).Want(422)
	}
	f.c.Post("/endpoints", map[string]any{"name": "x", "response_headers": map[string]string{"X-A": "a\r\nSet-Cookie: x=1"}}).Want(422)
	f.c.Post("/endpoints", map[string]any{"name": "x", "response_delay_ms": 30001}).Want(422)
	f.c.Post("/endpoints", map[string]any{"name": "x", "response_status": 99}).Want(422)
}

func TestListFilterSearchAndPagination(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	idA, urlA := f.endpoint(map[string]any{"name": "a"})
	_, urlB := f.endpoint(map[string]any{"name": "b"})
	for i := 0; i < 25; i++ {
		method := "POST"
		if i%5 == 0 {
			method = "PUT"
		}
		raw(t, method, fmt.Sprintf("%s/orders/%d", urlA, i), []byte(fmt.Sprintf(`{"order":%d,"marker":"needle-%03d","pct":"100%%_done"}`, i, i)), map[string]string{"Content-Type": "application/json"})
	}
	raw(t, "POST", urlB+"?api_key=QuerySecret77", []byte(`{"other":true}`), map[string]string{"X-Special": "findme", "Authorization": "Bearer HeaderSecret99"})

	// Cursor pagination: newest first, no duplicates, no gaps.
	seen := map[string]bool{}
	var order []string
	cursor := ""
	for page := 0; page < 10; page++ {
		r := f.c.Get("/events?limit=10&endpoint_id=" + idA + cursor).Want(200).Map()
		for _, it := range r["items"].([]any) {
			id := it.(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("event %s returned twice", id)
			}
			seen[id] = true
			order = append(order, id)
		}
		if r["has_more"] != true {
			break
		}
		cursor = "&cursor=" + r["next_cursor"].(string)
	}
	if len(order) != 25 {
		t.Fatalf("want 25 events over pages, got %d", len(order))
	}
	for i := 1; i < len(order); i++ {
		if order[i] >= order[i-1] {
			t.Fatal("events must be ordered newest first")
		}
	}
	count := func(q string) int { return len(f.c.Get("/events?limit=200" + q).Want(200).Items()) }
	if n := count(""); n != 26 {
		t.Errorf("all: %d", n)
	}
	if n := count("&method=put"); n != 5 {
		t.Errorf("method filter: %d", n)
	}
	if n := count("&q=needle-007"); n != 1 {
		t.Errorf("body search: %d", n)
	}
	if n := count("&q=NEEDLE-01"); n != 10 {
		t.Errorf("case-insensitive search: %d", n)
	}
	if n := count("&q=/orders/24"); n != 1 {
		t.Errorf("path search: %d", n)
	}
	if n := count("&q=findme"); n != 1 {
		t.Errorf("header search: %d", n)
	}
	// Values that are always masked are not searchable: search must not confirm guesses
	// about a credential to a user who cannot reveal it.
	for _, secret := range []string{"HeaderSecret99", "headersecret", "QuerySecret77"} {
		if n := count("&q=" + secret); n != 0 {
			t.Errorf("search matched the credential %q in %d events", secret, n)
		}
	}
	if n := count("&q=FINDME"); n != 1 {
		t.Errorf("search must ignore case: %d", n)
	}
	// A term that many events contain is answered from the newest rows, a rare term from
	// the index. Paging through a common term must give every match once, newest first,
	// and the same set as one large page.
	var paged []string
	cursor = ""
	for page := 0; page < 10; page++ {
		r := f.c.Get("/events?limit=4&q=needle-0&endpoint_id=" + idA + cursor).Want(200).Map()
		for _, it := range r["items"].([]any) {
			paged = append(paged, it.(map[string]any)["id"].(string))
		}
		if r["has_more"] != true {
			break
		}
		cursor = "&cursor=" + r["next_cursor"].(string)
	}
	var whole []string
	for _, it := range f.c.Get("/events?limit=100&q=needle-0&endpoint_id=" + idA).Want(200).Map()["items"].([]any) {
		whole = append(whole, it.(map[string]any)["id"].(string))
	}
	if len(whole) != 25 || strings.Join(paged, ",") != strings.Join(whole, ",") || !sort.SliceIsSorted(paged, func(i, j int) bool { return paged[i] > paged[j] }) {
		t.Errorf("paged search differs from the full result: %d paged, %d whole", len(paged), len(whole))
	}
	// LIKE wildcards in the query are literals.
	if n := count("&q=100%25_done"); n != 25 {
		t.Errorf("literal %% and _: %d", n)
	}
	if n := count("&q=1_0"); n != 0 {
		t.Errorf("underscore must not act as a wildcard: %d", n)
	}
	if n := count("&since=" + time.Now().Add(time.Hour).UTC().Format(time.RFC3339)); n != 0 {
		t.Errorf("since in the future: %d", n)
	}
	if n := count("&until=" + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + "&since=" + time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)); n != 26 {
		t.Errorf("time window: %d", n)
	}
	// Catch-up after a stream interruption: ascending from a known event.
	after := f.c.Get("/events?limit=200&endpoint_id=" + idA + "&after=" + order[5]).Want(200).Items()
	if len(after) != 5 || after[0]["id"] != order[4] || after[4]["id"] != order[0] {
		t.Errorf("after: %d items", len(after))
	}
	f.c.Get("/events?cursor=not-a-uuid").Want(422)
	f.c.Get("/events?limit=1000").Want(422)

	// Bulk delete.
	del := f.c.Post("/events/delete", map[string]any{"event_ids": order[:10]}).Want(200).Map()
	if del["deleted"] != float64(10) || count("&endpoint_id="+idA) != 15 {
		t.Errorf("bulk delete: %v", del)
	}
}

func TestInspectionTools(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	id, url := f.endpoint(map[string]any{"redaction": map[string]any{"json_fields": []string{"password", "card.number"}, "patterns": []string{"email"}, "headers": []string{"X-Internal"}}})
	_, e1 := send(t, url+"/a?k=1", `{"user":"u1","password":"hunter2","card":{"number":"4111111111111111","brand":"visa"},"contact":"amy@example.com","n":1}`,
		map[string]string{"X-Internal": "secret-routing", "X-Api-Key": "key-123", "X-Keep": "1"})
	_, e2 := send(t, url+"/a?k=2", `{"user":"u2","password":"different","card":{"number":"4111111111111111","brand":"amex"},"contact":"bob@example.com","n":2,"extra":[1]}`,
		map[string]string{"X-Internal": "secret-routing", "X-Keep": "2"})

	ev := f.c.Get("/events/" + e1).Want(200)
	text := string(ev.Raw)
	for _, leaked := range []string{"hunter2", "4111111111111111", "amy@example.com", "secret-routing", "key-123"} {
		if strings.Contains(text, leaked) {
			t.Errorf("%q leaked into the redacted representation", leaked)
		}
	}
	m := ev.Map()
	if m["redacted"] != true || m["body"].(map[string]any)["redacted"] != true || !strings.Contains(text, "visa") {
		t.Fatalf("redaction flags: %v", m["redacted_fields"])
	}
	// The original is intact: reveal and download return it.
	if !strings.Contains(string(f.c.Get("/events/"+e1+"?reveal=true").Want(200).Raw), "hunter2") {
		t.Fatal("reveal must return the original body")
	}
	if !strings.Contains(string(f.c.Get("/events/"+e1+"/body").Want(200).Raw), `"password":"hunter2"`) {
		t.Fatal("the stored bytes must be unmodified")
	}

	// cURL export omits credentials by default.
	curl := f.c.Get("/events/" + e1 + "/curl").Want(200).Map()
	cmd := curl["command"].(string)
	if strings.Contains(cmd, "key-123") || !strings.Contains(cmd, "X-Keep: 1") || !strings.Contains(cmd, url+"/a?k=1") || !strings.Contains(cmd, "--data-binary") {
		t.Fatalf("curl: %s", cmd)
	}
	if omitted := fmt.Sprint(curl["omitted_headers"]); !strings.Contains(omitted, "X-Api-Key") {
		t.Fatalf("omitted headers: %v", omitted)
	}
	withSecrets := f.c.Get("/events/" + e1 + "/curl?include_sensitive=true&base_url=http://localhost:3000/hook").Want(200).Str("command")
	if !strings.Contains(withSecrets, "key-123") || !strings.Contains(withSecrets, "http://localhost:3000/hook/a?k=1") {
		t.Fatalf("curl with secrets: %s", withSecrets)
	}

	// Structural comparison never leaks masked values.
	cmp := f.c.Get("/events/" + e1 + "/compare/" + e2).Want(200)
	if strings.Contains(string(cmp.Raw), "hunter2") || strings.Contains(string(cmp.Raw), "different") {
		t.Fatal("comparison leaked redacted values")
	}
	c := cmp.Map()
	paths := map[string]string{}
	for _, d := range c["body"].([]any) {
		paths[d.(map[string]any)["path"].(string)] = d.(map[string]any)["kind"].(string)
	}
	if c["body_kind"] != "json" || paths["$.user"] != "changed" || paths["$.n"] != "changed" || paths["$.extra"] != "added" || paths["$.card.brand"] != "changed" || c["identical"] != false {
		t.Fatalf("diff: %v", paths)
	}
	if _, masked := paths["$.password"]; masked {
		t.Fatal("masked fields must compare equal")
	}
	if same := f.c.Get("/events/" + e1 + "/compare/" + e1).Want(200).Map(); same["identical"] != true {
		t.Fatal("an event is identical to itself")
	}

	// A viewer and a token without events:reveal cannot see originals.
	viewer := invite(t, f.env, f.c, "viewer@example.com", "viewer")
	viewer.Get("/events/" + e1).Want(200)
	viewer.Get("/events/" + e1 + "?reveal=true").Want(403)
	viewer.Get("/events/" + e1 + "/body").Want(403)
	viewer.Get("/events/" + e1 + "/curl?include_sensitive=true").Want(403)
	tok := f.c.Post("/tokens", map[string]any{"name": "ro", "scopes": []string{"events:read"}}).Want(201).Str("secret")
	f.c.WithToken(tok).Get("/events/" + e1 + "?reveal=true").Want(403)
	_ = id
}

func TestSignatureVerificationOnIngest(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	id, url := f.endpoint(map[string]any{"verification": map[string]any{"provider": "stripe"}, "secret": "whsec_test_secret_for_fixture"})
	body := `{"id":"evt_test_webhook","object":"event","type":"payment_intent.succeeded"}`
	status := func(eventID string) (string, map[string]any) {
		ev := f.c.Get("/events/" + eventID).Want(200).Map()
		v, _ := ev["verification"].(map[string]any)
		return ev["verification_status"].(string), v
	}
	// The OpenSSL fixture has a timestamp from 2023: authentic but expired.
	_, e := send(t, url, body, map[string]string{"Stripe-Signature": "t=1700000000,v1=347356fea7dbdbffe23a2bda1b02a2190ff6706198b0b2a46ac2391938a9bfe9"})
	if s, v := status(e); s != "expired" || v["age_seconds"].(float64) < 1e6 {
		t.Fatalf("expired: %s %v", s, v)
	}
	_, e = send(t, url, body, map[string]string{"Stripe-Signature": "t=1700000000,v1=00"})
	if s, _ := status(e); s != "invalid" {
		t.Fatalf("invalid: %s", s)
	}
	_, e = send(t, url, body, nil)
	if s, v := status(e); s != "missing" || v["reason"] == "" {
		t.Fatalf("missing: %s", s)
	}
	// A correctly signed request (signed through the API with the stored secret).
	res := f.c.Post("/endpoints/"+id+"/send", map[string]any{"body": body, "signing": map[string]any{"provider": "stripe"}}).Want(200).Map()
	if res["verification_status"] != "valid" || res["accepted"] != true {
		t.Fatalf("signed send: %v", res)
	}
	if s, v := status(res["event_id"].(string)); s != "valid" || v["matched_secret_id"] == "" || v["algorithm"] != "hmac-sha256" {
		t.Fatalf("valid: %s %v", s, v)
	}
	// Diagnostic re-verification with another secret does not alter the stored event.
	out := f.c.Post("/events/"+res["event_id"].(string)+"/verify", map[string]any{"secret": "whsec_other"}).Want(200).Map()
	if out["status"] != "invalid" {
		t.Fatalf("re-verify: %v", out)
	}
	if s, _ := status(res["event_id"].(string)); s != "valid" {
		t.Fatal("re-verification must not modify the event")
	}

	// Secret rotation: old and new secret both verify during the grace period.
	f.c.Post("/endpoints/"+id+"/secrets", map[string]any{"secret": "whsec_rotated_secret", "label": "new", "expire_others_in_hours": 1}).Want(201)
	for _, secret := range []string{"whsec_test_secret_for_fixture", "whsec_rotated_secret"} {
		r := f.c.Post("/endpoints/"+id+"/send", map[string]any{"body": body, "signing": map[string]any{"provider": "stripe", "secret": secret}}).Want(200).Map()
		if r["verification_status"] != "valid" {
			t.Fatalf("secret %s during rotation: %v", secret, r["verification_status"])
		}
	}
	secrets := f.c.Get("/endpoints/" + id + "/secrets").Want(200)
	if strings.Contains(string(secrets.Raw), "whsec_") || len(secrets.List()) != 2 {
		t.Fatalf("secrets must never be returned: %s", secrets.Raw)
	}
	// Expire the old secret now: only the new one verifies.
	f.c.Post("/endpoints/"+id+"/secrets", map[string]any{"secret": "whsec_third_secret", "expire_others_in_hours": 0}).Want(201)
	r := f.c.Post("/endpoints/"+id+"/send", map[string]any{"body": body, "signing": map[string]any{"provider": "stripe", "secret": "whsec_rotated_secret"}}).Want(200).Map()
	if r["verification_status"] != "invalid" {
		t.Fatalf("expired secret still verifies: %v", r)
	}

	// reject_invalid: 401, recorded, not routed.
	sink := newSink(t)
	f.route(id, []string{f.destination("d", sink.URL, nil)}, nil)
	f.c.Patch("/endpoints/"+id, map[string]any{"reject_invalid": true}).Want(200)
	code, e := send(t, url, body, map[string]string{"Stripe-Signature": "t=1,v1=00"})
	if code != 401 {
		t.Fatalf("reject_invalid: %d", code)
	}
	rej := f.c.Get("/events/" + e).Want(200).Map()
	if rej["accepted"] != false || rej["route_count"] != float64(0) || rej["response_status"] != float64(401) {
		t.Fatalf("rejected event: %v", rej)
	}
	good := f.c.Post("/endpoints/"+id+"/send", map[string]any{"body": body, "signing": map[string]any{"use_endpoint_policy": true, "provider": "none"}}).Want(200).Map()
	if good["accepted"] != true || good["route_count"] != float64(1) {
		t.Fatalf("valid event must be routed: %v", good)
	}
	f.waitDeliveries("&event_id="+good["event_id"].(string), "succeeded", 1, 10*time.Second)
	if sink.Count() != 1 {
		t.Fatalf("only the verified event may be forwarded, got %d", sink.Count())
	}
	// Invalid policies are rejected.
	f.c.Post("/endpoints", map[string]any{"name": "x", "verification": map[string]any{"provider": "hmac"}}).Want(422)
	f.c.Post("/endpoints", map[string]any{"name": "x", "verification": map[string]any{"provider": "paypal"}}).Want(422)
}

func TestRequestSchemaValidation(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	schema := map[string]any{"type": "object", "required": []string{"type", "amount"}, "properties": map[string]any{"amount": map[string]any{"type": "integer", "minimum": 1}}}
	_, url := f.endpoint(map[string]any{"request_schema": schema})
	check := func(body, ct, want string) map[string]any {
		_, e := send(t, url, body, map[string]string{"Content-Type": ct})
		ev := f.c.Get("/events/" + e).Want(200).Map()
		if ev["schema_status"] != want {
			t.Fatalf("%s: schema_status %v, want %s", body, ev["schema_status"], want)
		}
		return ev
	}
	check(`{"type":"x","amount":5}`, "application/json", "valid")
	bad := check(`{"type":"x","amount":0}`, "application/json", "invalid")
	if errs := fmt.Sprint(bad["schema_errors"]); !strings.Contains(errs, "/amount") {
		t.Fatalf("schema errors: %v", errs)
	}
	check(`not json`, "application/json", "invalid")
	check(`a=1`, "application/x-www-form-urlencoded", "skipped")
	f.c.Post("/endpoints", map[string]any{"name": "x", "request_schema": map[string]any{"type": 12}}).Want(422)
	f.c.Post("/endpoints", map[string]any{"name": "x", "request_schema": map[string]any{"$ref": "https://example.com/schema.json"}}).Want(422)
	// Ad-hoc validation.
	v := f.c.Post("/schema/validate", map[string]any{"schema": schema, "document": map[string]any{"type": "x"}}).Want(200).Map()
	if v["valid"] != false || len(v["errors"].([]any)) == 0 {
		t.Fatalf("validate: %v", v)
	}
}

func TestLiveStream(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	idA, urlA := f.endpoint(map[string]any{"name": "a"})
	_, urlB := f.endpoint(map[string]any{"name": "b"})
	tok := f.c.Post("/tokens", map[string]any{"name": "stream", "scopes": []string{"events:read"}}).Want(201).Str("secret")

	open := func(query, token string) (*bufio.Reader, func(), int) {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, "GET", f.env.BaseURL+"/api/v1/stream"+query, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return bufio.NewReader(resp.Body), func() { cancel(); resp.Body.Close() }, resp.StatusCode
	}
	if _, closeFn, status := open("", ""); status != 401 {
		t.Fatalf("anonymous stream: %d", status)
	} else {
		closeFn()
	}
	rd, closeFn, status := open("?endpoint_id="+idA, tok)
	defer closeFn()
	if status != 200 {
		t.Fatalf("stream status %d", status)
	}
	lines := make(chan string, 100)
	go func() {
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				close(lines)
				return
			}
			lines <- strings.TrimSpace(line)
		}
	}()
	// Wait for the stream to be registered before sending.
	testutil.Eventually(t, 5*time.Second, "stream subscription", func() bool {
		select {
		case l := <-lines:
			return strings.Contains(l, "connected")
		default:
			return false
		}
	})
	send(t, urlB, `{"for":"b"}`, nil) // filtered out
	_, eventID := send(t, urlA+"/live?mode=x&api_key=StreamSecret42", `{"for":"a"}`, nil)
	deadline := time.After(5 * time.Second)
	var data string
	for data == "" {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("stream closed")
			}
			if strings.HasPrefix(l, "data: ") && strings.Contains(l, `"method"`) {
				data = l
			}
		case <-deadline:
			t.Fatal("no live event within 5 s")
		}
	}
	if !strings.Contains(data, eventID) || !strings.Contains(data, `"path":"/live"`) || strings.Contains(data, `"for"`) {
		t.Fatalf("stream payload must be the event summary of endpoint a: %s", data)
	}
	// The token has no events:reveal scope: the stream must mask what the API masks.
	if strings.Contains(data, "StreamSecret42") || !strings.Contains(data, "mode=x") {
		t.Fatalf("the live stream leaks a masked query parameter: %s", data)
	}
}
