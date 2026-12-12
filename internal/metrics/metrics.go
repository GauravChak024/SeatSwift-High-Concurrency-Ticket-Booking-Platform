// Package metrics holds the Prometheus collectors. Labels stay low-cardinality:
// route patterns rather than URLs, and never a user or show ID.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Metrics owns its registry instead of using the global one, so tests can build
// several apps in one process.
type Metrics struct {
	Registry *prometheus.Registry

	HTTPDuration *prometheus.HistogramVec
	SeatMapReads *prometheus.CounterVec

	Reservations  *prometheus.CounterVec
	SeatHolds     *prometheus.CounterVec
	SeatsReleased prometheus.Counter
	Settlements   *prometheus.CounterVec
	Webhooks      *prometheus.CounterVec
	Refunds       prometheus.Counter
	Jobs          *prometheus.CounterVec
	JobDuration   *prometheus.HistogramVec
	StreamClients prometheus.Gauge
	StreamDrops   prometheus.Counter
}

func New() *Metrics {
	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	f := promauto.With(registry)

	return &Metrics{
		Registry: registry,
		HTTPDuration: f.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "HTTP request latency.",
			Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10},
		}, []string{"method", "route", "status"}),
		SeatMapReads: f.NewCounterVec(prometheus.CounterOpts{
			Name: "seat_map_reads_total",
			Help: "Seat map reads by where the answer came from.",
		}, []string{"source"}),
		Reservations: f.NewCounterVec(prometheus.CounterOpts{
			Name: "reservation_attempts_total",
			Help: "Reservation attempts by outcome.",
		}, []string{"outcome"}),
		SeatHolds: f.NewCounterVec(prometheus.CounterOpts{
			Name: "seat_holds_total",
			Help: "Results from the Redis seat hold layer.",
		}, []string{"result"}),
		SeatsReleased: f.NewCounter(prometheus.CounterOpts{
			Name: "seats_released_total",
			Help: "Seats released because a checkout ran out of time.",
		}),
		Settlements: f.NewCounterVec(prometheus.CounterOpts{
			Name: "payment_settlements_total",
			Help: "Payments by what happened to them.",
		}, []string{"result"}),
		Webhooks: f.NewCounterVec(prometheus.CounterOpts{
			Name: "stripe_webhooks_total",
			Help: "Stripe webhook deliveries by outcome.",
		}, []string{"outcome"}),
		Refunds: f.NewCounter(prometheus.CounterOpts{
			Name: "payment_refunds_total",
			Help: "Payments returned because they bought nothing.",
		}),
		Jobs: f.NewCounterVec(prometheus.CounterOpts{
			Name: "outbox_jobs_total",
			Help: "Job runs by type and outcome.",
		}, []string{"type", "outcome"}),
		JobDuration: f.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "outbox_job_duration_seconds",
			Help:    "How long jobs take.",
			Buckets: prometheus.ExponentialBuckets(.005, 4, 8),
		}, []string{"type"}),
		StreamClients: f.NewGauge(prometheus.GaugeOpts{
			Name: "stream_clients",
			Help: "Open live seat map streams on this instance.",
		}),
		StreamDrops: f.NewCounter(prometheus.CounterOpts{
			Name: "stream_clients_dropped_total",
			Help: "Streams ended because the browser fell too far behind.",
		}),
	}
}

// WatchPool exports the state of a connection pool. The queue is the number to
// alert on: it grows before anything else looks wrong.
func (m *Metrics) WatchPool(name string, stats func() (inUse, idle, limit int32, queued int64)) {
	gauge := func(metric, help string, read func() float64) {
		promauto.With(m.Registry).NewGaugeFunc(prometheus.GaugeOpts{
			Name: metric, Help: help, ConstLabels: prometheus.Labels{"pool": name},
		}, read)
	}
	gauge("db_pool_in_use", "Connections running a query.", func() float64 { n, _, _, _ := stats(); return float64(n) })
	gauge("db_pool_idle", "Connections waiting for work.", func() float64 { _, n, _, _ := stats(); return float64(n) })
	gauge("db_pool_limit", "Most connections the pool will open.", func() float64 { _, _, n, _ := stats(); return float64(n) })
	gauge("db_pool_queued", "Callers waiting for a connection.", func() float64 { _, _, _, n := stats(); return float64(n) })
}
