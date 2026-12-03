// Package integration contains system tests that run the real application against
// PostgreSQL. They need a reachable PostgreSQL server (see internal/testutil).
package integration

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wrongendpoint/wrongendpoint/internal/testutil"
)

// received is one request seen by a Sink.
type received struct {
	Method     string
	Path       string
	Header     http.Header
	Body       []byte
	DeliveryID string
	Attempt    string
}

// Sink is a controllable webhook destination.
type Sink struct {
	*httptest.Server
	mu          sync.Mutex
	requests    []received
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	// Handle decides the response; nil answers 200.
	Handle func(n int, r received) (status int, body string, delay time.Duration)
}

func newSink(t testing.TB) *Sink {
	s := &Sink{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := s.inFlight.Add(1)
		defer s.inFlight.Add(-1)
		for {
			m := s.maxInFlight.Load()
			if cur <= m || s.maxInFlight.CompareAndSwap(m, cur) {
				break
			}
		}
		body, _ := io.ReadAll(r.Body)
		rec := received{Method: r.Method, Path: r.URL.RequestURI(), Header: r.Header.Clone(), Body: body,
			DeliveryID: r.Header.Get("X-Wrongendpoint-Delivery-Id"), Attempt: r.Header.Get("X-Wrongendpoint-Attempt")}
		s.mu.Lock()
		s.requests = append(s.requests, rec)
		n := len(s.requests)
		handle := s.Handle
		s.mu.Unlock()
		status, respBody, delay := 200, `{"ok":true}`, time.Duration(0)
		if handle != nil {
			status, respBody, delay = handle(n, rec)
		}
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(status)
		io.WriteString(w, respBody) //nolint:errcheck
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *Sink) Requests() []received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]received(nil), s.requests...)
}

func (s *Sink) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func (s *Sink) PerDelivery() map[string]int {
	out := map[string]int{}
	for _, r := range s.Requests() {
		out[r.DeliveryID]++
	}
	return out
}

// fastRetry is a retry policy with short delays for tests.
func fastRetry(maxAttempts int) map[string]any {
	return map[string]any{"max_attempts": maxAttempts, "initial_backoff_ms": 100, "max_backoff_ms": 400, "multiplier": 2, "jitter": 0,
		"max_age_seconds": 600, "retry_on_status": []string{"408", "429", "5xx"}, "retry_on_network_error": true}
}

type fixture struct {
	t   testing.TB
	env *testutil.Env
	c   *testutil.Client
}

func newFixture(t testing.TB, o testutil.Options) *fixture {
	env := testutil.Start(t, o)
	return &fixture{t: t, env: env, c: env.Setup()}
}

func (f *fixture) endpoint(body map[string]any) (id, url string) {
	f.t.Helper()
	if body == nil {
		body = map[string]any{}
	}
	if _, ok := body["name"]; !ok {
		body["name"] = "endpoint"
	}
	m := f.c.Post("/endpoints", body).Want(201).Map()
	return m["id"].(string), m["url"].(string)
}

func (f *fixture) destination(name, url string, extra map[string]any) string {
	f.t.Helper()
	body := map[string]any{"name": name, "url": url, "retry_policy": fastRetry(3)}
	for k, v := range extra {
		body[k] = v
	}
	return f.c.Post("/destinations", body).Want(201).Str("id")
}

func (f *fixture) route(endpointID string, destIDs []string, extra map[string]any) string {
	f.t.Helper()
	body := map[string]any{"endpoint_id": endpointID, "name": "route", "destination_ids": destIDs}
	for k, v := range extra {
		body[k] = v
	}
	return f.c.Post("/routes", body).Want(201).Str("id")
}

// send posts a webhook to an ingest URL and returns the status and event id.
func send(t testing.TB, url, body string, headers map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("send webhook: %v", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body) //nolint:errcheck
	return resp.StatusCode, resp.Header.Get("X-Wrongendpoint-Event-Id")
}

// deliveries returns the deliveries of the workspace filtered by a query string.
func (f *fixture) deliveries(query string) []map[string]any {
	f.t.Helper()
	return f.c.Get("/deliveries?limit=200" + query).Want(200).Items()
}

// waitDeliveries waits until n deliveries matching the query have the given status.
func (f *fixture) waitDeliveries(query, status string, n int, timeout time.Duration) []map[string]any {
	f.t.Helper()
	var last []map[string]any
	testutil.Eventually(f.t, timeout, "deliveries "+query+" to reach "+status, func() bool {
		last = f.deliveries(query + "&status=" + status)
		return len(last) >= n
	})
	return last
}
