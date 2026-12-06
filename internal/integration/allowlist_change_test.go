package integration

import (
	"context"
	"github.com/apet97/wrongendpoint/internal/testutil"
	"io"
	"net/http"
	"net/http/httptrace"
	"testing"
	"time"
)

func TestAllowlistChangeDuringBodyReadIsAppliedBeforeInsert(t *testing.T) {
	f := newFixture(t, testutil.Options{})
	ep, url := f.endpoint(nil)
	reader, writer := io.Pipe()
	defer writer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reading := make(chan struct{})
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got100Continue: func() { close(reading) }}), "POST", url, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = 1
	req.Header.Set("Expect", "100-continue")
	tr := &http.Transport{ExpectContinueTimeout: 5 * time.Second}
	defer tr.CloseIdleConnections()
	done := make(chan int, 1)
	go func() {
		res, err := tr.RoundTrip(req)
		if err != nil {
			done <- 0
			return
		}
		res.Body.Close()
		done <- res.StatusCode
	}()
	select {
	case <-reading:
	case <-ctx.Done():
		t.Fatal("server did not request the body")
	}
	f.c.Patch("/endpoints/"+ep, map[string]any{"ip_allowlist": []string{"192.0.2.1/32"}}).Want(200)
	if _, err = writer.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	if status := <-done; status != 403 {
		t.Fatalf("capture used the old policy: %d", status)
	}
	if len(f.c.Get("/events").Want(200).Items()) != 0 {
		t.Fatal("capture persisted a denied event")
	}
}
