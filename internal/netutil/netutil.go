package netutil

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

func ClientIP(r *http.Request, trusted []netip.Prefix) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	peer = peer.Unmap()
	if !inPrefixes(trusted, peer) {
		return peer.String()
	}
	parts := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	var origin netip.Addr
	for i := len(parts) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(parts[i]))
		if err != nil {
			continue
		}
		a = a.Unmap()
		if !inPrefixes(trusted, a) {
			return a.String()
		}
		origin = a
	}
	if origin.IsValid() {
		return origin.String()
	}
	return peer.String()
}

func ForwardedTLS(r *http.Request, trusted []netip.Prefix) bool {
	if r.TLS != nil {
		return true
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if peer, err := netip.ParseAddr(host); err == nil && inPrefixes(trusted, peer.Unmap()) {
		return strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	}
	return false
}

func inPrefixes(list []netip.Prefix, a netip.Addr) bool {
	for _, p := range list {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

type KeyedLimiter struct {
	mu      sync.Mutex
	entries map[string]*limiterEntry
	rate    rate.Limit
	burst   int
	maxKeys int
	lastGC  time.Time
}

type limiterEntry struct {
	lim  *rate.Limiter
	seen time.Time
}

func NewKeyedLimiter(perSecond float64, burst, maxKeys int) *KeyedLimiter {
	return &KeyedLimiter{entries: map[string]*limiterEntry{}, rate: rate.Limit(perSecond), burst: burst, maxKeys: maxKeys}
}

func (k *KeyedLimiter) Allow(key string) bool {
	now := time.Now()
	k.mu.Lock()
	defer k.mu.Unlock()
	if now.Sub(k.lastGC) > time.Minute || len(k.entries) > k.maxKeys {
		for key, e := range k.entries {
			if now.Sub(e.seen) > 2*time.Minute {
				delete(k.entries, key)
			}
		}
		if len(k.entries) > k.maxKeys {
			k.entries = map[string]*limiterEntry{}
		}
		k.lastGC = now
	}
	e := k.entries[key]
	if e == nil {
		e = &limiterEntry{lim: rate.NewLimiter(k.rate, k.burst)}
		k.entries[key] = e
	}
	e.seen = now
	return e.lim.Allow()
}
