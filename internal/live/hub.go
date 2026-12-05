package live

import (
	"sync"
	"sync/atomic"

	"github.com/apet97/wrongendpoint/internal/metrics"
)

type Message struct {
	Type       string
	ID         string
	EndpointID string
	MockID     string
	Data       []byte
}

type Filter struct {
	EndpointID string
	MockID     string
	Types      map[string]bool
}

type Subscriber struct {
	C      chan Message
	filter Filter
	lagged atomic.Bool
	closed bool
	wsID   string
}

func (s *Subscriber) Lagged() bool { return s.lagged.Swap(false) }

type Hub struct {
	mu   sync.RWMutex
	subs map[string]map[*Subscriber]struct{}
}

func NewHub() *Hub { return &Hub{subs: map[string]map[*Subscriber]struct{}{}} }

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

func (h *Hub) HasSubscribers(workspaceID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs[workspaceID]) > 0
}

func (h *Hub) Count(workspaceID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs[workspaceID])
}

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
