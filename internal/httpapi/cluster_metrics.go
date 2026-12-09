package httpapi

import (
	"github.com/apet97/wrongendpoint/internal/metrics"
	"github.com/apet97/wrongendpoint/internal/store"
	"github.com/prometheus/client_golang/prometheus"
)

type clusterDeliveryCollector struct{ snapshot store.DeliveryMetrics }

func (clusterDeliveryCollector) Describe(chan<- *prometheus.Desc) {}

func (c clusterDeliveryCollector) Collect(ch chan<- prometheus.Metric) {
	m := c.snapshot
	emit := func(name, help string, kind prometheus.ValueType, value float64, labels ...string) {
		var keys, values []string
		for i := 0; i < len(labels); i += 2 {
			keys, values = append(keys, labels[i]), append(values, labels[i+1])
		}
		ch <- prometheus.MustNewConstMetric(prometheus.NewDesc("wrongendpoint_"+name, help, keys, nil), kind, value, values...)
	}
	counter := prometheus.CounterValue
	emit("cluster_delivery_metrics_epoch", "Current execution counter epoch.", prometheus.GaugeValue, 1, "epoch", m.Epoch)
	for label, count := range map[string]int64{"succeeded": m.Succeeded, "failed": m.Failed, "lost": m.Lost} {
		emit("cluster_delivery_attempt_outcomes_total", "Committed delivery attempt outcome transitions.", counter, float64(count), "outcome", label)
	}
	for label, count := range map[string]int64{"succeeded": m.Completed, "dead": m.Dead, "cancelled": m.Cancelled} {
		emit("cluster_deliveries_completed_total", "Committed delivery terminal transitions.", counter, float64(count), "status", label)
	}
	emit("cluster_delivery_retries_scheduled_total", "Committed retries scheduled after an attempt outcome.", counter, float64(m.Retries))
	emit("cluster_delivery_leases_reaped_total", "Committed lease reaping outcomes.", counter, float64(m.Reaped))
	buckets := make(map[float64]uint64, len(metrics.LatencyBuckets))
	var cumulative uint64
	for i, upper := range metrics.LatencyBuckets {
		cumulative += uint64(m.Buckets[i])
		buckets[upper] = cumulative
	}
	ch <- prometheus.MustNewConstHistogram(prometheus.NewDesc("wrongendpoint_cluster_delivery_attempt_duration_seconds",
		"Duration of committed attempt outcomes with an observed duration.", nil, nil),
		uint64(m.LatencyCount), float64(m.LatencyMS)/1000, buckets)
	for label, count := range map[string]int64{"pending": m.Pending, "due": m.Due, "running": m.Running, "dead": m.QueueDepth.Dead, "held": m.Held} {
		emit("queue_deliveries", "Deliveries by state from the current PostgreSQL snapshot.", prometheus.GaugeValue, float64(count), "state", label)
	}
	emit("queue_oldest_due_seconds", "Age of the oldest pending due delivery, or zero when empty.", prometheus.GaugeValue, m.OldestDueSeconds)
}
