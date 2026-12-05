//go:build unix

package main

import (
	"sync"
	"time"
)

type concurrencySample struct {
	Limit     int `json:"limit"`
	Peak      int `json:"peak"`
	Requests  int `json:"requests"`
	OverLimit int `json:"over_limit"`
}
type flightMeter struct {
	mu      sync.Mutex
	timeout time.Duration
	active  map[int]time.Time
	stats   concurrencySample
}

func newFlightMeter(limit int, timeout time.Duration) *flightMeter {
	return &flightMeter{timeout: timeout, active: map[int]time.Time{}, stats: concurrencySample{Limit: limit}}
}
func (m *flightMeter) enter(now time.Time) func() {
	m.mu.Lock()
	for id, expiry := range m.active {
		if !now.Before(expiry) {
			delete(m.active, id)
		}
	}
	m.stats.Requests++
	id := m.stats.Requests
	m.active[id] = now.Add(m.timeout)
	n := len(m.active)
	m.stats.Peak = max(m.stats.Peak, n)
	if n > m.stats.Limit {
		m.stats.OverLimit++
	}
	m.mu.Unlock()
	return func() { m.mu.Lock(); delete(m.active, id); m.mu.Unlock() }
}
func (m *flightMeter) snapshot() concurrencySample { m.mu.Lock(); defer m.mu.Unlock(); return m.stats }
