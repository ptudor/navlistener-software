package metrics

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	DecodeDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "navlistener_decode_duration_seconds",
		Help:    "Time applying one dequeued frame to the live and historian pipelines.",
		Buckets: prometheus.ExponentialBuckets(0.000001, 4, 12),
	})
	StoreBatchDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "navlistener_store_batch_duration_seconds",
		Help:    "Duration of each historian batch attempt, including database waits and retries as separate attempts.",
		Buckets: prometheus.ExponentialBuckets(0.0001, 3, 12),
	})
	StoreCommitDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "navlistener_store_commit_duration_seconds",
		Help:    "Time waiting for a successful historian batch COMMIT.",
		Buckets: prometheus.ExponentialBuckets(0.0001, 3, 12),
	})
	PushAckDelay = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "navlistener_push_ack_delay_seconds",
		Help:    "Time from the first newly admitted sequence in a sample to writing an ACK covering it.",
		Buckets: prometheus.ExponentialBuckets(0.01, 2, 15),
	})
)

// The daemon registers these once per component at startup. Sample gauges at
// scrape time so there is no per-frame queue or per-query counter to maintain.
func Gauge(name, help string, value func() float64) {
	promauto.NewGaugeFunc(prometheus.GaugeOpts{Name: "navlistener_" + name, Help: help}, value)
}

func Queue(name string, capacity int, depth func() int) {
	labels := prometheus.Labels{"queue": name}
	promauto.NewGaugeFunc(prometheus.GaugeOpts{Name: "navlistener_queue_depth", Help: "Records waiting for processing.", ConstLabels: labels}, func() float64 { return float64(depth()) })
	promauto.NewGaugeFunc(prometheus.GaugeOpts{Name: "navlistener_queue_capacity", Help: "Maximum queued records.", ConstLabels: labels}, func() float64 { return float64(capacity) })
}

func Pool(name string, pool *pgxpool.Pool) {
	labels := prometheus.Labels{"pool": name}
	promauto.NewGaugeFunc(prometheus.GaugeOpts{Name: "navlistener_pool_acquired", Help: "Connections currently checked out of the pool.", ConstLabels: labels}, func() float64 { return float64(pool.Stat().AcquiredConns()) })
	promauto.NewGaugeFunc(prometheus.GaugeOpts{Name: "navlistener_pool_capacity", Help: "Configured maximum pool connections.", ConstLabels: labels}, func() float64 { return float64(pool.Stat().MaxConns()) })
}

func Collector(instance, node string, ready func(bool) (bool, string)) {
	promauto.NewGauge(prometheus.GaugeOpts{Name: "navlistener_collector_info", Help: "Stable collector realm and deployment slot.", ConstLabels: prometheus.Labels{"instance_id": instance, "node_id": node}}).Set(1)
	for _, route := range []string{"api", "push"} {
		promauto.NewGaugeFunc(prometheus.GaugeOpts{Name: "navlistener_collector_ready", Help: "Whether the collector is ready to receive traffic.", ConstLabels: prometheus.Labels{"route": route}}, func() float64 {
			if ok, _ := ready(route == "push"); ok {
				return 1
			}
			return 0
		})
	}
}
