package store

import (
	"hash/maphash"
	"sync"
	"time"
)

var searchHintSeed = maphash.MakeSeed()

type searchHint struct {
	hash  uint64
	until time.Time
}
type shortPageHints struct {
	mu      sync.Mutex
	entries [128]searchHint
}

func shortPageKey(ws, pattern string) uint64 {
	return maphash.String(searchHintSeed, ws+"\x00"+pattern)
}
func (h *shortPageHints) recent(hash uint64, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.entries[hash%uint64(len(h.entries))]
	return e.hash == hash && now.Before(e.until)
}
func (h *shortPageHints) record(hash uint64, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.entries[hash%uint64(len(h.entries))] = searchHint{hash, now.Add(30 * time.Second)}
}
