package live

import (
	"context"
	"encoding/json"
	"github.com/apet97/wrongendpoint/internal/db"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/apet97/wrongendpoint/internal/redact"
	"github.com/apet97/wrongendpoint/internal/store"
)

const (
	chanEvents     = "we_events"
	chanDeliveries = "we_deliveries"
	chanWake       = "we_wake"
	chanConfig     = "we_config"
)

type Notifier struct {
	pool  *pgxpool.Pool
	store *store.Store
	hub   *Hub
	log   *slog.Logger

	mu         sync.Mutex
	events     map[string][]string
	deliveries map[string][]string
	config     map[string]struct{}
	wake       bool
	kick       chan struct{}

	OnWake   func()
	OnConfig func(key string)
}

func NewNotifier(pool *pgxpool.Pool, st *store.Store, hub *Hub, log *slog.Logger) *Notifier {
	return &Notifier{pool: pool, store: st, hub: hub, log: log.With("component", "notifier"),
		events: map[string][]string{}, deliveries: map[string][]string{}, config: map[string]struct{}{}, kick: make(chan struct{}, 1)}
}

func (n *Notifier) signal() {
	select {
	case n.kick <- struct{}{}:
	default:
	}
}

func (n *Notifier) EventCommitted(workspaceID, eventID string) {
	n.mu.Lock()
	n.events[workspaceID] = append(n.events[workspaceID], eventID)
	n.mu.Unlock()
	n.signal()
}

func (n *Notifier) DeliveryChanged(workspaceID, deliveryID, status string) {
	n.mu.Lock()
	n.deliveries[workspaceID] = append(n.deliveries[workspaceID], deliveryID+":"+status)
	n.mu.Unlock()
	n.signal()
}

func (n *Notifier) JobsQueued() {
	n.mu.Lock()
	n.wake = true
	n.mu.Unlock()
	n.signal()
}

func (n *Notifier) ConfigChanged(key string) {
	n.mu.Lock()
	n.config[key] = struct{}{}
	n.mu.Unlock()
	n.signal()
}

func (n *Notifier) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); n.flushLoop(ctx) }()
	go func() { defer wg.Done(); n.listenLoop(ctx) }()
	wg.Wait()
}

const flushDelay = 25 * time.Millisecond

func (n *Notifier) flushLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			n.flush(context.WithoutCancel(ctx))
			return
		case <-n.kick:
		}
		select {
		case <-ctx.Done():
		case <-time.After(flushDelay):
		}
		n.flush(context.WithoutCancel(ctx))
	}
}

func chunk(items []string, size int) [][]string {
	var out [][]string
	for len(items) > size {
		out = append(out, items[:size])
		items = items[size:]
	}
	if len(items) > 0 {
		out = append(out, items)
	}
	return out
}

func (n *Notifier) flush(ctx context.Context) {
	n.mu.Lock()
	events, deliveries, config, wake := n.events, n.deliveries, n.config, n.wake
	n.events, n.deliveries, n.config, n.wake = map[string][]string{}, map[string][]string{}, map[string]struct{}{}, false
	n.mu.Unlock()
	if len(events) == 0 && len(deliveries) == 0 && len(config) == 0 && !wake {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	send := func(channel, payload string) {
		if _, err := n.pool.Exec(ctx, `SELECT pg_notify($1, $2)`, channel, payload); err != nil {
			n.log.Warn("notify failed", "channel", channel, "error", err)
		}
	}
	for ws, list := range events {
		for _, part := range chunk(list, 150) {
			send(chanEvents, ws+"|"+strings.Join(part, ","))
		}
	}
	for ws, list := range deliveries {
		for _, part := range chunk(list, 120) {
			send(chanDeliveries, ws+"|"+strings.Join(part, ","))
		}
	}
	for key := range config {
		send(chanConfig, key)
	}
	if wake {
		send(chanWake, "")
	}
}

func (n *Notifier) listenLoop(ctx context.Context) {
	backoff := time.Second
	first := true
	for ctx.Err() == nil {
		err := n.listen(ctx, !first)
		first = false
		if ctx.Err() != nil {
			return
		}
		n.log.Warn("notification listener disconnected; reconnecting", "error", err, "backoff", backoff.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 15*time.Second {
			backoff *= 2
		}
	}
}

func (n *Notifier) listen(ctx context.Context, reconnect bool) error {
	// LISTEN owns its session until disconnect. Leave the query pool
	// available for requests and for loading the events we receive here.
	conn, err := db.ConnectDedicated(ctx, n.pool)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx)) //nolint:errcheck
	for _, ch := range []string{chanEvents, chanDeliveries, chanWake, chanConfig} {
		if _, err := conn.Exec(ctx, "LISTEN "+ch); err != nil {
			return err
		}
	}
	if reconnect {
		if n.hub != nil {
			n.hub.PublishAll(Message{Type: "resync", Data: []byte(`{}`)})
		}
		if n.OnWake != nil {
			n.OnWake()
		}
		if n.OnConfig != nil {
			n.OnConfig("*")
		}
	}
	for {
		note, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		switch note.Channel {
		case chanWake:
			if n.OnWake != nil {
				n.OnWake()
			}
		case chanConfig:
			if n.OnConfig != nil {
				n.OnConfig(note.Payload)
			}
		case chanEvents:
			n.fanOutEvents(ctx, note.Payload)
		case chanDeliveries:
			n.fanOutDeliveries(note.Payload)
		}
	}
}

func (n *Notifier) fanOutEvents(ctx context.Context, payload string) {
	ws, list, ok := strings.Cut(payload, "|")
	if !ok || n.hub == nil || !n.hub.HasSubscribers(ws) {
		return
	}
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	events, err := n.store.EventSummaries(qctx, ws, strings.Split(list, ","))
	if err != nil {
		n.log.Warn("load event summaries for live stream", "error", err)
		n.hub.Publish(ws, Message{Type: "resync", Data: []byte(`{}`)})
		return
	}
	for _, ev := range events {
		ev.Query = redact.RawQuery(ev.Query)
		data, err := json.Marshal(ev)
		if err != nil {
			continue
		}
		m := Message{Type: "event", ID: ev.ID, Data: data}
		if ev.EndpointID != nil {
			m.EndpointID = *ev.EndpointID
		}
		if ev.MockID != nil {
			m.MockID = *ev.MockID
		}
		n.hub.Publish(ws, m)
	}
}

func (n *Notifier) fanOutDeliveries(payload string) {
	ws, list, ok := strings.Cut(payload, "|")
	if !ok || n.hub == nil || !n.hub.HasSubscribers(ws) {
		return
	}
	for _, item := range strings.Split(list, ",") {
		id, status, _ := strings.Cut(item, ":")
		data, _ := json.Marshal(map[string]string{"delivery_id": id, "status": status})
		n.hub.Publish(ws, Message{Type: "delivery", ID: id, Data: data})
	}
}
