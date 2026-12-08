package integration

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apet97/wrongendpoint/internal/config"
	"github.com/apet97/wrongendpoint/internal/outbound"
	"github.com/apet97/wrongendpoint/internal/testutil"
)

func TestSelfReturnSharesLineageAcrossAPIAndWorkerReplicas(t *testing.T) {
	var receiver atomic.Pointer[httputil.ReverseProxy]
	var seen atomic.Int32
	type request struct {
		URI, Envelope, ContentType string
		Body                       []byte
	}
	observed := make(chan request, 16)
	alias := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		observed <- request{URI: r.URL.RequestURI(), Envelope: r.Header.Get(outbound.HeaderSelfReturn), ContentType: r.Header.Get("Content-Type"), Body: body}
		receiver.Load().ServeHTTP(w, r)
	}))
	defer alias.Close()
	aliasURL, _ := url.Parse(alias.URL)
	f := newFixture(t, testutil.Options{Config: func(c *config.Config) {
		c.Role, c.DestinationVerification = "api", "required"
		c.SelfReturnOrigins = []*url.URL{c.IngestBaseURL, aliasURL}
	}})
	origins := f.env.Cfg.SelfReturnOrigins
	second := testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *config.Config) {
		c.Role, c.DestinationVerification = "api", "required"
		c.SelfReturnOrigins = origins
	}})
	secondURL, _ := url.Parse(second.BaseURL)
	receiver.Store(httputil.NewSingleHostReverseProxy(secondURL))
	for range 2 {
		testutil.Start(t, testutil.Options{DBURL: f.env.DBURL, Config: func(c *config.Config) {
			c.Role, c.DestinationVerification = "worker", "required"
			c.SelfReturnOrigins = origins
		}})
	}
	sqlExec(f, `UPDATE workspaces SET outbound_root_limit=3 WHERE id=$1`, f.c.Workspace)
	a, _ := f.endpoint(map[string]any{"name": "root"})
	b, _ := f.endpoint(map[string]any{"name": "return"})
	toAlias := f.destination("enrolled alias", alias.URL+config.SelfReturnPath+b, nil)
	toOrigin := f.destination("enrolled origin", f.env.BaseURL+config.SelfReturnPath+a, nil)
	ua := f.c.Post("/tokens", map[string]any{"name": "verify only", "scopes": []string{"destinations:verify"}}).Want(201).Str("secret")
	f.c.WithToken(ua).Post("/destinations/"+toAlias+"/verify", nil).Want(403)
	for _, id := range []string{toAlias, toOrigin} {
		if r := f.c.Post("/destinations/"+id+"/verify", nil).Want(200); r.Str("method") != "local_enrollment" {
			t.Fatal("destination did not bind to local enrollment")
		}
		f.c.Post("/destinations/"+id+"/test", nil).Want(409)
	}
	if seen.Load() != 0 {
		t.Fatal("enrollment or an unauthorized destination test sent network traffic")
	}
	f.route(a, []string{toAlias}, nil)
	f.route(b, []string{toOrigin}, nil)
	actor := f.c.Get("/auth/me").Want(200).Map()["user"].(map[string]any)["id"].(string)
	root := f.c.Post("/endpoints/"+a+"/send", map[string]any{"body": `{"bounded":true}`}).Want(200).Str("event_id")
	f.waitDeliveries("", "succeeded", 3, 10*time.Second)
	f.waitDeliveries("", "dead", 1, 10*time.Second)
	if seen.Load() != 2 || countRows(f, `SELECT count(*) FROM delivery_attempts WHERE transmission_reserved_at IS NOT NULL`) != 3 ||
		countRows(f, `SELECT transmissions FROM execution_roots WHERE workspace_id=$1 AND root_event_id=$2`, f.c.Workspace, root) != 3 ||
		countRows(f, `SELECT count(*) FROM events WHERE execution_root_id=$1 AND execution_parent_id IS NOT NULL AND origin='self_return'
			AND execution_root_origin='api' AND initiating_actor_id=$2 AND headers::text NOT ILIKE '%envelope%'`, root, actor) != 3 {
		t.Fatal("replicas exceeded the shared physical budget or failed to preserve lineage")
	}
	first := <-observed
	if first.Envelope == "" {
		t.Fatal("receiver did not observe a server-issued envelope")
	}
	for _, input := range []struct{ path, envelope string }{{first.URI, ""}, {first.URI, first.Envelope}, {"/internal/unregistered", first.Envelope}} {
		r, _ := http.NewRequest(http.MethodPost, alias.URL+input.path, bytes.NewReader(first.Body))
		r.Header.Set("Content-Type", first.ContentType)
		if input.envelope != "" {
			r.Header.Set(outbound.HeaderSelfReturn, input.envelope)
		}
		result, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		result.Body.Close()
		if result.StatusCode != 404 {
			t.Fatalf("invalid return received HTTP %d", result.StatusCode)
		}
	}
	if countRows(f, `SELECT count(*) FROM events`) != 4 || countRows(f, `SELECT count(*) FROM self_return_envelopes`) != 0 {
		t.Fatal("an invalid return started a new capture or left reusable authority")
	}
	_, external := f.endpoint(nil)
	if status, _ := send(t, external, `{}`, nil); status != 200 {
		t.Fatal("ordinary external ingestion was denied")
	}
}
