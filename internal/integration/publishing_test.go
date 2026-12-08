package integration

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/testutil"
	"github.com/apet97/wrongendpoint/pkg/api"
	"github.com/apet97/wrongendpoint/pkg/client"
)

func publisherFixture(t *testing.T, f *fixture) (app, customer string) {
	t.Helper()
	app = "/publishers/" + f.c.Post("/publishers", map[string]string{"name": "Billing"}).Want(201).Str("id")
	f.c.Post(app+"/topics", map[string]string{"topic": "invoice.paid"}).Want(204)
	f.c.Post(app+"/topics", map[string]string{"topic": "invoice.failed"}).Want(204)
	customer = f.c.Post(app+"/customers", map[string]string{"name": "Buyer"}).Want(201).Str("id")
	return
}

func verifiedPublishingDestination(t *testing.T, f *fixture, name string, handler http.HandlerFunc) (*httptest.Server, string) {
	t.Helper()
	var code atomic.Value
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Wrongendpoint-Verification-Request") == "1" {
			w.Header().Set("X-Wrongendpoint-Verification", code.Load().(string))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(sink.Close)
	dest := f.destination(name, sink.URL+"/webhook", nil)
	path := "/destinations/" + dest
	code.Store(f.c.Get(path).Want(200).Str("verification_code"))
	if got := f.c.Post(path+"/verify", nil).Want(200).Str("method"); got != "challenge" {
		t.Fatalf("verification method %q", got)
	}
	return sink, dest
}

func subscribe(f *fixture, app, customer, destination, topic string, dedup bool) api.SubscriptionIssue {
	var out api.SubscriptionIssue
	f.c.Post(app+"/customers/"+customer+"/subscriptions", map[string]any{"topic": topic, "destination_id": destination, "deduplicates": dedup}).Want(201).JSON(&out)
	return out
}

func publicationRequest(f *fixture, actor *testutil.Client, app, key, topic, payload string) *testutil.Resp {
	c := *actor
	c.Headers = map[string]string{"Idempotency-Key": key}
	return c.Post(app+"/publications", map[string]string{"topic": topic, "payload": payload})
}

func publisherStatus(f *fixture, status string, count int) {
	f.t.Helper()
	testutil.Eventually(f.t, 8*time.Second, "publisher deliveries in "+status, func() bool {
		return countRows(f, `SELECT count(*) FROM deliveries WHERE trigger='publish' AND status=$1`, status) == count
	})
}

func verifyPublisherMAC(t *testing.T, r received, key string) bool {
	t.Helper()
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(key, "whsec_"))
	if err != nil {
		t.Fatal("invalid signing secret format")
	}
	mac := hmac.New(sha256.New, decoded)
	_, _ = mac.Write([]byte(r.Header.Get("webhook-id") + "." + r.Header.Get("webhook-timestamp") + "."))
	_, _ = mac.Write(r.Body)
	for _, part := range strings.Fields(r.Header.Get("webhook-signature")) {
		actual, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(part, "v1,"))
		if err == nil && hmac.Equal(actual, mac.Sum(nil)) {
			return true
		}
	}
	return false
}

func TestPublisherConcurrentLostResponseAndBoundReceivers(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	other := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "api" }})
	app, customer := publisherFixture(t, f)
	var blocked atomic.Int32
	receivedReq := make(chan received, 8)
	_, good := verifiedPublishingDestination(t, f, "good", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		receivedReq <- received{Path: r.URL.Path, Header: r.Header.Clone(), Body: body}
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(204)
	})
	bad := func(w http.ResponseWriter, r *http.Request) { blocked.Add(1); w.WriteHeader(204) }
	sink, changed := verifiedPublishingDestination(t, f, "changed", bad)
	_, revoked := verifiedPublishingDestination(t, f, "revoked", bad)
	legacySink := newSink(t)
	legacy := f.destination("legacy", legacySink.URL, nil)
	f.c.Post(app+"/customers/"+customer+"/subscriptions", map[string]any{"topic": "invoice.paid", "destination_id": legacy, "deduplicates": false}).Want(422)
	first := subscribe(f, app, customer, good, "invoice.paid", false)
	secondCustomer := f.c.Post(app+"/customers", map[string]string{"name": "Second buyer"}).Want(201).Str("id")
	second := subscribe(f, app, secondCustomer, good, "invoice.paid", false)
	subscribe(f, app, customer, changed, "invoice.paid", false)
	revokedSub := subscribe(f, app, customer, revoked, "invoice.paid", false)
	subscribe(f, app, customer, good, "invoice.failed", false)

	token := f.c.Post("/tokens", map[string]any{"name": "sender", "scopes": []string{"publishing:send"}}).Want(201).Str("secret")
	clients := []*testutil.Client{f.c.WithToken(token), other.NewClient().WithToken(token)}
	const payload = `{ "amount": 14, "currency": "EUR" }`
	const key = "same-logical-publication"
	// An audit held open delays the transaction owning start and fan-out.
	sqlExec(f, `CREATE FUNCTION slow_publish_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NEW.action='publisher.publish' THEN PERFORM pg_sleep(0.15); END IF; RETURN NEW; END $$;
		CREATE TRIGGER slow_publish_audit BEFORE INSERT ON audit_log FOR EACH ROW EXECUTE FUNCTION slow_publish_audit()`)
	var wg sync.WaitGroup
	results := make(chan *testutil.Resp, 12)
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- publicationRequest(f, clients[i%2], app, key, "invoice.paid", payload)
		}()
	}
	wg.Wait()
	close(results)
	var pub string
	for response := range results {
		response.Want(201)
		id := response.Str("id")
		if pub != "" && pub != id {
			t.Fatal("a duplicate request returned a different publication")
		}
		pub = id
	}
	// The transport consumes the success response and returns no headers or
	// body to the Go client. Another API process recovers the same start.
	drop := &dropPublicationReply{}
	sdk := client.New(f.env.BaseURL, token)
	sdk.HTTP.Transport, sdk.MaxRetries = drop, 0
	_, err := sdk.PublishWebhook(t.Context(), strings.TrimPrefix(app, "/publishers/"), "invoice.failed", json.RawMessage("{}"), "discarded-response")
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("publisher did not observe a lost acknowledgement: %v", err)
	}
	lost := publicationRequest(f, clients[1], app, "discarded-response", "invoice.failed", "{}").Want(201).Str("id")

	if lost == pub || countRows(f, `SELECT count(*) FROM publications`) != 2 ||
		countRows(f, `SELECT count(*) FROM deliveries WHERE trigger='publish'`) != 5 ||
		countRows(f, `SELECT count(*) FROM audit_log WHERE action='publisher.publish'`) != 2 {
		t.Fatal("start identity or topic fan-out was duplicated")
	}
	publicationRequest(f, clients[0], app, key, "invoice.paid", "`different`").Want(422)
	publicationRequest(f, clients[0], app, key, "invoice.paid", "null").Want(409)
	f.c.Patch("/destinations/"+changed, map[string]string{"url": sink.URL + "/changed"}).Want(200)
	f.c.Delete(app + "/subscriptions/" + revokedSub.Subscription.ID).Want(204)
	testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *testutilConfig) { c.Role = "worker" }})
	publisherStatus(f, "succeeded", 3)
	publisherStatus(f, "cancelled", 2)
	if blocked.Load() != 0 || legacySink.Count() != 0 {
		t.Fatal("a changed, revoked or legacy binding received publication traffic")
	}
	keys := []string{first.Key.Secret, second.Key.Secret}
	seen := map[string]bool{}
	for range 3 {
		r := <-receivedReq
		id := r.Header.Get("webhook-id")
		if seen[id] || id == "" {
			t.Fatal("missing or repeated subscriber delivery ID")
		}
		seen[id] = true
		if !bytes.Contains(r.Body, []byte(pub)) {
			continue
		}
		if string(r.Body) != (`{"id":"`+pub+`","type":"invoice.paid","data":`+payload+"}") || r.Path != "/webhook" {
			t.Fatal("receiver bytes or path changed")
		}
		if verifyPublisherMAC(t, r, keys[0]) == verifyPublisherMAC(t, r, keys[1]) {
			t.Fatal("signature did not authenticate with exactly one subscriber key")
		}
	}
}

type dropPublicationReply struct{}

func (d *dropPublicationReply) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusCreated {
		return response, nil
	}
	_, err = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if err != nil {
		return nil, err
	}
	return nil, io.ErrUnexpectedEOF
}

func TestPublisherRotationAcrossRetryAndAuditFailure(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	app, customer := publisherFixture(t, f)
	hits := make(chan received, 8)
	unblock := make(chan struct{}, 2)
	t.Cleanup(func() {
		select {
		case unblock <- struct{}{}:
		default:
		}
		select {
		case unblock <- struct{}{}:
		default:
		}
	})
	var n atomic.Int32
	_, dest := verifiedPublishingDestination(t, f, "retry receiver", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		hits <- received{Header: r.Header.Clone(), Body: body}
		if n.Add(1) <= 2 {
			select {
			case <-unblock:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	})
	issued := subscribe(f, app, customer, dest, "invoice.paid", true)
	keysPath := app + "/subscriptions/" + issued.Subscription.ID + "/keys"
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_publish CHECK (action<>'publisher.publish') NOT VALID`)
	publicationRequest(f, f.c, app, "rotation", "invoice.paid", `{"serial":7}`).Want(503)
	if countRows(f, `SELECT count(*) FROM publications`) != 0 || countRows(f, `SELECT count(*) FROM deliveries WHERE trigger='publish'`) != 0 {
		t.Fatal("the audit failure committed publication work")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_publish`)
	publicationRequest(f, f.c, app, "rotation", "invoice.paid", `{"serial":7}`).Want(201)
	next := func() received {
		select {
		case r := <-hits:
			return r
		case <-time.After(8 * time.Second):
			t.Fatal("missing receiver request")
			return received{}
		}
	}
	first := next()
	var rotated api.SigningKeyIssue
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_rotation CHECK (action<>'publisher.key_rotate') NOT VALID`)
	f.c.Post(keysPath, map[string]int{"overlap_seconds": 60}).Want(503)
	if countRows(f, `SELECT count(*) FROM publisher_signing_keys WHERE active_until IS NULL AND id=$1`, issued.Key.ID) != 1 {
		t.Fatal("failed rotation audit altered the active signing key")
	}
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_rotation`)
	f.c.Post(keysPath, map[string]int{"overlap_seconds": 60}).Want(201).JSON(&rotated)
	unblock <- struct{}{}
	second := next()
	f.c.Delete(keysPath + "/" + issued.Key.ID).Want(204)
	unblock <- struct{}{}
	third := next()
	publisherStatus(f, "succeeded", 1)
	if !verifyPublisherMAC(t, first, issued.Key.Secret) || verifyPublisherMAC(t, first, rotated.Secret) ||
		!verifyPublisherMAC(t, second, issued.Key.Secret) || !verifyPublisherMAC(t, second, rotated.Secret) ||
		verifyPublisherMAC(t, third, issued.Key.Secret) || !verifyPublisherMAC(t, third, rotated.Secret) {
		t.Fatal("current, overlap and retired key signatures differed from receiver expectations")
	}
	for _, r := range []received{second, third} {
		if r.Header.Get("webhook-id") != first.Header.Get("webhook-id") || !bytes.Equal(r.Body, first.Body) {
			t.Fatal("retry changed delivery identity or bytes")
		}
	}
	if countRows(f, `SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL AND transmission_protected`) != 3 {
		t.Fatal("physical retries were not independently reserved")
	}
}

func TestSubscriberPortalCustomerIsolation(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	app, customer := publisherFixture(t, f)
	other := f.c.Post(app+"/customers", map[string]string{"name": "Other buyer"}).Want(201).Str("id")
	_, dest := verifiedPublishingDestination(t, f, "portal receiver", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	first := subscribe(f, app, customer, dest, "invoice.paid", false)
	second := subscribe(f, app, other, dest, "invoice.failed", false)
	publicationRequest(f, f.c, app, "portal", "invoice.paid", "{}").Want(201)
	publisherStatus(f, "succeeded", 1)
	portal := app + "/customers/" + customer + "/portal"
	credential := f.c.Post(portal, nil).Want(200).Str("token")
	c := f.env.NewClient()
	c.Headers = map[string]string{"Authorization": "Subscriber " + credential, "X-Wrongendpoint-Workspace": "00000000-0000-0000-0000-000000000000"}
	var analytics api.SubscriberAnalytics
	r := c.Get("/subscriber-portal").Want(200).JSON(&analytics)
	if analytics.Customer.ID != customer || len(analytics.Subscriptions) != 1 || analytics.Subscriptions[0].DestinationID != "" ||
		analytics.Counts["succeeded"] != 1 || len(analytics.Deliveries) != 1 || bytes.Contains(r.Raw, []byte(second.Subscription.ID)) {
		t.Fatal("customer portal disclosed data outside the approved projection")
	}
	c.Do("PUT", "/subscriber-portal/subscriptions/"+second.Subscription.ID, map[string]bool{"enabled": false}).Want(404)
	c.Do("PUT", "/subscriber-portal/subscriptions/"+first.Subscription.ID, map[string]bool{"enabled": false}).Want(204)
	publicationRequest(f, f.c, app, "paused", "invoice.paid", "{}").Want(201)
	if countRows(f, `SELECT count(*) FROM deliveries WHERE trigger='publish'`) != 1 {
		t.Fatal("paused subscription was selected")
	}
	f.c.Get("/subscriber-portal").Want(401)
	c.Get("/publishers").Want(401)
	f.c.Delete(portal).Want(204)
	c.Get("/subscriber-portal").Want(401)
}
