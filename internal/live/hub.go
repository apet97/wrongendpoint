// Package live distributes change notifications to SSE subscribers and between processes.
//
// Notifications are advisory. They are sent after the transaction that made the change
// has committed, never inside it, so they add no lock or latency to the ingest commit
// path. A lost notification never loses data: clients re-fetch on (re)connect and workers
// also poll.
package live

import (
	"sync"
	"sync/atomic"

	"github.com/wrongendpoint/wrongendpoint/internal/metrics"
)

// Message is one notification for the subscribers of a workspace.
type Message struct {
	Type       string // event | delivery | resync
	ID         string
	EndpointID string
	MockID     string
	Data       []byte // JSON payload
}

// Filter selects the messages a subscriber wants.
type Filter struct {
	EndpointID string
	MockID     string
	Types      map[string]bool // empty = all
}

// Subscriber receives messages for one workspace.
type Subscriber struct {
	C      chan Message
	filter Filter
	lagged atomic.Bool
	closed bool
	wsID   string
}

// Lagged reports (and clears) whether messages were dropped because the subscriber was slow.
func (s *Subscriber) Lagged() bool { return s.lagged.Swap(false) }

// Hub fans messages out to local subscribers. Subscribers are keyed by workspace, so a
// message can only reach connections that were authorized for that workspace.
type Hub struct {
	mu   sync.RWMutex
	subs map[string]map[*Subscriber]struct{}
}

// NewHub returns an empty hub.
func NewHub() *Hub { return &Hub{subs: map[string]map[*Subscriber]struct{}{}} }

// Subscribe registers a subscriber for a workspace.
func (h *Hub) Subscribe(workspaceID string, f Filter) *Subscriber {
	s := &Subscriber{C: make(chan Message, 256), filter: f, wsID: workspaceID}
	h.mu.Lock()
	if h.subs[workspaceID] == nil {
		h.subs[workspaceID] = map[*Subscriber]struct{}{}
	}
	h.subs[workspaceID][s] = struct{}{}
	h.mu.Unlock()
	metrics.SSESubscribers.Inc()
	return s
}

// Unsubscribe removes a subscriber.
func (h *Hub) Unsubscribe(s *Subscriber) {
	h.mu.Lock()
	if set := h.subs[s.wsID]; set != nil {
		if _, ok := set[s]; ok {
			delete(set, s)
			metrics.SSESubscribers.Dec()
		}
		if len(set) == 0 {
			delete(h.subs, s.wsID)
		}
	}
	h.mu.Unlock()
}

// HasSubscribers reports whether anyone is watching the workspace.
func (h *Hub) HasSubscribers(workspaceID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs[workspaceID]) > 0
}

// Count returns the number of subscribers of a workspace.
func (h *Hub) Count(workspaceID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs[workspaceID])
}

// Publish delivers m to the matching subscribers of the workspace without blocking.
// A subscriber whose buffer is full is marked lagged and told to resynchronize.
func (h *Hub) Publish(workspaceID string, m Message) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for s := range h.subs[workspaceID] {
		if len(s.filter.Types) > 0 && !s.filter.Types[m.Type] && m.Type != "resync" {
			continue
		}
		if m.Type == "event" {
			if s.filter.EndpointID != "" && s.filter.EndpointID != m.EndpointID {
				continue
			}
			if s.filter.MockID != "" && s.filter.MockID != m.MockID {
				continue
			}
		}
		select {
		case s.C <- m:
		default:
			s.lagged.Store(true)
		}
	}
}

// PublishAll sends m to every subscriber of every workspace (used for resync).
func (h *Hub) PublishAll(m Message) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, set := range h.subs {
		for s := range set {
			select {
			case s.C <- m:
			default:
				s.lagged.Store(true)
			}
		}
	}
}
