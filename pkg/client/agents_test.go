package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestPreviewOnAnOlderServerNeverPosts(t *testing.T) {
	var posts atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			posts.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"paths":{"/mocks":{"post":{"parameters":[{"in":"query","name":"dry_run","schema":{"type":"boolean"}}]}}}}`))
	}))
	defer s.Close()
	_, err := New(s.URL, "").DryRun(context.Background(), "mocks", "", map[string]string{"name": "test"})
	if err == nil || posts.Load() != 0 {
		t.Fatalf("expected no mutation, got %v, %d posts", err, posts.Load())
	}
}
