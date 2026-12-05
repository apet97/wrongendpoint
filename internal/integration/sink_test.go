package integration

import (
	"net/http"
	"runtime"
	"testing"
	"time"
)

func TestSinkSwitchesResponseWhileServing(t *testing.T) {
	s := newSink(t)
	ready := make(chan struct{})
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		h := func(int, received) (int, string, time.Duration) { return 202, "", 0 }
		s.setHandler(h)
		close(ready)
		for {
			select {
			case <-stop:
				return
			default:
				s.setHandler(nil)
				s.setHandler(h)
				runtime.Gosched()
			}
		}
	}()
	<-ready
	defer func() { close(stop); <-done }()
	for i := 0; i < 8; i++ {
		r, err := http.Get(s.URL)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != 200 && r.StatusCode != 202 {
			t.Fatalf("unexpected sink response: %d", r.StatusCode)
		}
	}
	if s.Count() != 8 {
		t.Fatalf("missing sink requests: %d", s.Count())
	}
}
