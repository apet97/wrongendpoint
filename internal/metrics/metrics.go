// Package metrics defines the Prometheus metrics of the process.
//
// Labels are restricted to small fixed sets. Workspace, endpoint and destination
// identifiers are never used as labels; per-tenant analysis is served from PostgreSQL
// through the API instead.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Registry is the process-wide registry served at /metrics.
var Registry = prometheus.NewRegistry()

var latencyBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

var (
	IngestRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "wrongendpoint_ingest_requests_total", Help: "Inbound webhook requests by result.",
	}, []string{"result"})
	IngestBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "wrongendpoint_ingest_bytes_total", Help: "Request body bytes stored by the ingest path.",
	})
	IngestDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "wrongendpoint_ingest_duration_seconds", Help: "Time from request start to durable commit.", Buckets: latencyBuckets,
	})
	MockRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "wrongendpoint_mock_requests_total", Help: "Requests served by mock endpoints by result.",
	}, []string{"result"})
	DeliveryAttempts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "wrongendpoint_delivery_attempts_total", Help: "Finished delivery attempts by outcome.",
	}, []string{"outcome"})
	DeliveryDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "wrongendpoint_delivery_attempt_duration_seconds", Help: "Duration of outbound delivery requests.", Buckets: latencyBuckets,
	})
	DeliveriesCompleted = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "wrongendpoint_deliveries_completed_total", Help: "Deliveries that reached a terminal state.",
	}, []string{"status"})
	DeliveryRetries = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "wrongendpoint_delivery_retries_scheduled_total", Help: "Retries scheduled after failed attempts.",
	})
	DeliveryLeasesReaped = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "wrongendpoint_delivery_leases_reaped_total", Help: "Deliveries recovered after a worker stopped without recording an outcome.",
	})
	DeliveryInFlight = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "wrongendpoint_delivery_in_flight", Help: "Delivery attempts currently executing in this process.",
	})
	QueueDepth = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "wrongendpoint_queue_deliveries", Help: "Deliveries in the queue by state (sampled from PostgreSQL).",
	}, []string{"state"})
	QueueOldestDue = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "wrongendpoint_queue_oldest_due_seconds", Help: "Age of the oldest delivery that is due but not yet claimed.",
	})
	OutboundBlocked = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "wrongendpoint_outbound_blocked_total", Help: "Outbound requests refused by the network policy.",
	})
	HTTPRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "wrongendpoint_api_requests_total", Help: "API requests by method and status class.",
	}, []string{"method", "class"})
	SSESubscribers = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "wrongendpoint_sse_subscribers", Help: "Open live-stream connections on this process.",
	})
	JanitorDeleted = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "wrongendpoint_janitor_deleted_total", Help: "Rows removed by retention cleanup by kind.",
	}, []string{"kind"})
)

func init() {
	Registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		IngestRequests, IngestBytes, IngestDuration, MockRequests, DeliveryAttempts, DeliveryDuration, DeliveriesCompleted,
		DeliveryRetries, DeliveryLeasesReaped, DeliveryInFlight, QueueDepth, QueueOldestDue, OutboundBlocked, HTTPRequests,
		SSESubscribers, JanitorDeleted,
	)
}
