package integration

import (
	"bytes"
	"context"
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

	"github.com/apet97/wrongendpoint/internal/delivery"
	"github.com/apet97/wrongendpoint/internal/store"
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

func TestPublisherManualRetryAndBreakerProbe(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	app, customer := publisherFixture(t, f)
	var calls atomic.Int32
	wire := make(chan received, 8)
	_, dest := verifiedPublishingDestination(t, f, "manual retry receiver", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		wire <- received{Header: r.Header.Clone(), Body: body}
		switch calls.Add(1) {
		case 1, 2:
			w.WriteHeader(409)
		default:
			w.WriteHeader(204)
		}
	})
	destPath := "/destinations/" + dest
	f.c.Patch(destPath, map[string]any{"circuit_breaker": map[string]int{"consecutive_failures": 1, "cooldown_seconds": 30}}).Want(200)
	f.c.Post(destPath+"/verify", nil).Want(200)
	issue := subscribe(f, app, customer, dest, "invoice.paid", true)
	publicationRequest(f, f.c, app, "manual-retry", "invoice.paid", `{"number":3}`).Want(201)
	publisherStatus(f, "dead", 1)
	if countRows(f, `SELECT count(*) FROM destination_breakers WHERE destination_id=$1 AND open_until>clock_timestamp()`, dest) != 1 {
		t.Fatal("publication failures did not open the breaker")
	}
	first := <-wire
	path := app + "/customers/" + customer + "/deliveries/" + first.Header.Get("webhook-id") + "/retry"
	sqlExec(f, `ALTER TABLE audit_log ADD CONSTRAINT reject_manual_retry CHECK (action<>'publisher.delivery_retry') NOT VALID`)
	f.c.Post(path, nil).Want(503)
	publisherStatus(f, "dead", 1)
	sqlExec(f, `ALTER TABLE audit_log DROP CONSTRAINT reject_manual_retry`)
	f.c.Post(path, nil).Want(204)
	publisherStatus(f, "pending", 1)
	sqlExec(f, `UPDATE destination_breakers SET open_until=clock_timestamp()-interval '1 second' WHERE destination_id=$1`, dest)
	publisherStatus(f, "dead", 1)
	if countRows(f, `SELECT count(*) FROM destination_breakers WHERE destination_id=$1 AND open_until>clock_timestamp() AND probe_id IS NULL`, dest) != 1 {
		t.Fatal("failed half-open publish probe did not reopen the breaker")
	}
	second := <-wire
	f.c.Post(path, nil).Want(204)
	sqlExec(f, `UPDATE destination_breakers SET open_until=clock_timestamp()-interval '1 second' WHERE destination_id=$1`, dest)
	publisherStatus(f, "succeeded", 1)
	third := <-wire
	for _, r := range []received{second, third} {
		if !bytes.Equal(r.Body, first.Body) || r.Header.Get("webhook-id") != first.Header.Get("webhook-id") || !verifyPublisherMAC(t, r, issue.Key.Secret) {
			t.Fatal("manual retry changed payload, signed bytes or stable identity")
		}
	}
	if countRows(f, `SELECT count(*) FROM audit_log WHERE action='publisher.delivery_retry'`) != 2 ||
		countRows(f, `SELECT count(*) FROM destination_breakers WHERE destination_id=$1 AND open_until IS NULL AND probe_id IS NULL`, dest) != 1 {
		t.Fatal("successful half-open probe did not close the breaker or retry was not audited")
	}
}

func TestPublisherWriteWindowFencesEditsBeforeWire(t *testing.T) {
	reserved := make(chan struct{})
	sendNow := make(chan struct{})
	release := sync.OnceFunc(func() { close(sendNow) })
	defer release()
	f := newFixture(t, testutil.Options{Engine: delivery.Config{LeaseMargin: 10 * time.Second, AfterPublicationReservation: func(ctx context.Context, _ *store.ClaimedDelivery) {
		close(reserved)
		select {
		case <-sendNow:
		case <-ctx.Done():
		}
	}}})
	app, customer := publisherFixture(t, f)
	hits := make(chan received, 1)
	sink, dest := verifiedPublishingDestination(t, f, "fenced receiver", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		hits <- received{Header: r.Header.Clone(), Body: body}
		w.WriteHeader(204)
	})
	sub := subscribe(f, app, customer, dest, "invoice.paid", false)
	path := app + "/subscriptions/" + sub.Subscription.ID
	f.c.Post(path+"/keys", map[string]int{"overlap_seconds": 60}).Want(201)
	publicationRequest(f, f.c, app, "write-fence", "invoice.paid", "{}").Want(201)
	select {
	case <-reserved:
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch did not reach its committed reservation")
	}
	f.c.Delete(path).Want(409)
	f.c.Delete(path + "/keys/" + sub.Key.ID).Want(409)
	f.c.Patch("/destinations/"+dest, map[string]string{"url": sink.URL + "/changed"}).Want(409)
	if len(hits) != 0 {
		t.Fatal("wire reached the receiver while reservation was paused")
	}
	release()
	publisherStatus(f, "succeeded", 1)
	if !verifyPublisherMAC(t, <-hits, sub.Key.Secret) {
		t.Fatal("the allowed reservation lost its key")
	}
	f.c.Delete(path + "/keys/" + sub.Key.ID).Want(204)
	f.c.Patch("/destinations/"+dest, map[string]string{"url": sink.URL + "/changed"}).Want(200)
	f.c.Delete(path).Want(204)
}

func TestPublisherAbandonHoldPreservesAuditAndUnblocksDestination(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	app, customer := publisherFixture(t, f)
	var hits atomic.Int32
	_, dest := verifiedPublishingDestination(t, f, "ambiguous receiver", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hits.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	})
	subscribe(f, app, customer, dest, "invoice.paid", true)
	publicationRequest(f, f.c, app, "ambiguous", "invoice.paid", "{}").Want(201)
	publisherStatus(f, "held", 1)
	var id string
	if err := f.env.App.Pool.QueryRow(t.Context(), `SELECT id FROM deliveries WHERE trigger='publish'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	path := app + "/customers/" + customer + "/deliveries/" + id
	f.c.Post(path+"/retry", nil).Want(404)
	// A held reservation retains its original wire window even though its
	// response is unknown. Advance the fixture lease after the observed send.
	sqlExec(f, `UPDATE delivery_attempts SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE delivery_id=$1`, id)
	f.c.Delete("/destinations/" + dest).Want(409)
	f.c.Post(path+"/abandon", nil).Want(204)
	publisherStatus(f, "cancelled", 1)
	f.c.Post(path+"/retry", nil).Want(404)
	f.c.Delete("/destinations/" + dest).Want(204)
	if hits.Load() != 1 || countRows(f, `SELECT count(*) FROM audit_log WHERE action='publisher.hold_abandon' AND detail->>'attempt_id'<>''
		AND detail->>'outcome'='unknown'`) != 1 {
		t.Fatal("resolution resent or lost independent audit evidence")
	}
}

func TestPublisherResourcePaginationAndRevokedCapacity(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	app, customer := publisherFixture(t, f)
	appID := strings.TrimPrefix(app, "/publishers/")
	sqlExec(f, `INSERT INTO publishers(workspace_id,id,name)
		SELECT $1,gen_random_uuid(),'publisher-'||i FROM generate_series(1,201) i`, f.c.Workspace)
	sqlExec(f, `INSERT INTO publisher_customers(workspace_id,publisher_id,id,name)
		SELECT $1,$2,gen_random_uuid(),'customer-'||i FROM generate_series(1,201) i`, f.c.Workspace, appID)
	sqlExec(f, `INSERT INTO publisher_topics(workspace_id,publisher_id,topic)
		SELECT $1,$2,'topic-'||lpad(i::text,3,'0') FROM generate_series(1,201) i`, f.c.Workspace, appID)
	for _, tt := range []struct {
		path string
		tail int
	}{
		{"/publishers", 2}, {app + "/customers", 2}, {app + "/topics", 3},
	} {
		head := f.c.Get(tt.path + "?limit=200").Want(200)
		if len(head.Map()["items"].([]any)) != 200 || !head.Map()["has_more"].(bool) {
			t.Fatalf("first page incomplete for %s", tt.path)
		}
		tail := f.c.Get(tt.path + "?limit=200&cursor=" + head.Str("next_cursor")).Want(200)
		if len(tail.Map()["items"].([]any)) != tt.tail || tail.Map()["has_more"].(bool) {
			t.Fatalf("last page incomplete for %s", tt.path)
		}
	}
	_, dest := verifiedPublishingDestination(t, f, "pagination receiver", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	first := subscribe(f, app, customer, dest, "invoice.paid", false)
	sqlExec(f, `INSERT INTO publisher_subscriptions(workspace_id,publisher_id,customer_id,id,destination_id,destination_revision,topic,deduplicates)
		SELECT $1,$2,$3,gen_random_uuid(),$4,d.dispatch_version,t.topic,false FROM publisher_topics t,destinations d
		WHERE t.workspace_id=$1 AND t.publisher_id=$2 AND t.topic LIKE 'topic-%' AND d.id=$4 ORDER BY t.topic LIMIT 199`, f.c.Workspace, appID, customer, dest)
	newPath := app + "/customers/" + customer + "/subscriptions"
	f.c.Post(newPath, map[string]any{"topic": "invoice.failed", "destination_id": dest, "deduplicates": false}).Want(404)
	f.c.Delete(app + "/subscriptions/" + first.Subscription.ID).Want(204)
	subscribe(f, app, customer, dest, "invoice.failed", false)
	if countRows(f, `SELECT count(*) FROM publisher_subscriptions WHERE publisher_id=$1`, appID) != 201 ||
		countRows(f, `SELECT count(*) FROM publisher_subscriptions WHERE publisher_id=$1 AND revoked_at IS NULL`, appID) != 200 {
		t.Fatal("replacement consumed historical subscription capacity")
	}
}

func TestPublisherOldHoldRetainsIdentityOutsideActiveCapacity(t *testing.T) {
	f := newFixture(t, testutil.Options{Config: func(c *testutilConfig) { c.Role = "api" }})
	app, customer := publisherFixture(t, f)
	appID := strings.TrimPrefix(app, "/publishers/")
	_, dest := verifiedPublishingDestination(t, f, "capacity receiver", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	sub := subscribe(f, app, customer, dest, "invoice.paid", false)
	old := publicationRequest(f, f.c, app, "old-hold", "invoice.paid", "{}").Want(201).Str("id")
	sqlExec(f, `UPDATE deliveries SET status='held',updated_at=clock_timestamp()-interval '25 hours' WHERE publication_id=$1`, old)
	sqlExec(f, `WITH seed AS (
		INSERT INTO publications (workspace_id,publisher_id,id,actor_kind,actor_id,session_id,generation,start_hash,request_hash,topic,created_at)
		SELECT p.workspace_id,p.publisher_id,gen_random_uuid(),p.actor_kind,p.actor_id,p.session_id,p.generation,
			'held-'||i,'fixture','invoice.paid',clock_timestamp()-interval '25 hours'
		FROM publications p,generate_series(1,3999) i WHERE p.workspace_id=$1 AND p.id=$2 RETURNING id
	)
	INSERT INTO deliveries(id,workspace_id,destination_id,destination_version,trigger,status,max_attempts,next_attempt_at,deadline_at,
		publisher_id,publication_id,subscription_id,updated_at)
	SELECT gen_random_uuid(),$1,d.id,d.dispatch_version,'publish','held',1,clock_timestamp(),clock_timestamp()-interval '1 hour',$3,seed.id,$4,
		clock_timestamp()-interval '25 hours' FROM seed,destinations d WHERE d.id=$5`, f.c.Workspace, old, appID, sub.Subscription.ID, dest)
	r := publicationRequest(f, f.c, app, "old-hold", "invoice.paid", "{}").Want(201)
	fresh := publicationRequest(f, f.c, app, "fresh-after-holds", "invoice.paid", "{}").Want(201)
	if r.Str("id") != old || fresh.Str("id") == old || countRows(f, `SELECT count(*) FROM deliveries WHERE trigger='publish' AND status='held'`) != 4000 {
		t.Fatal("aging a hold removed evidence, released its identity, or prevented new work")
	}
}
