package store

import (
	"testing"
	"time"
)

func TestShortPageHintsExpireAndDoNotShareCollidingSlots(t *testing.T) {
	var h shortPageHints
	t0 := time.Unix(100, 0)
	key := shortPageKey("a", "same")
	other := key + uint64(len(h.entries))
	if h.recent(key, t0) {
		t.Fatal("unseen query")
	}
	h.record(key, t0)
	if !h.recent(key, t0) || h.recent(other, t0) || h.recent(key, t0.Add(30*time.Second)) {
		t.Fatal("incorrect hash or expiration check")
	}
	h.record(other, t0)
	if h.recent(key, t0) || !h.recent(other, t0) {
		t.Fatal("replaced slot still served the old hint")
	}
}
