// Package httpapi is the HTTP layer: routing, validation and error mapping.
// Business rules live in the packages it calls.
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"seatswift/internal/apperr"
	"seatswift/internal/config"
	"seatswift/internal/metrics"
)

// Pinger is a dependency whose health the readiness probe reports.
type Pinger interface{ Ping(context.Context) error }

type Deps struct {
	Config  config.Config
	Log     *slog.Logger
	Metrics *metrics.Metrics
	DB      Pinger
}

type Server struct {
	cfg     config.Config
	log     *slog.Logger
	metrics *metrics.Metrics
	db      Pinger

	draining atomic.Bool
}

func New(d Deps) *Server {
	return &Server{cfg: d.Config, log: d.Log, metrics: d.Metrics, db: d.DB}
}

// Drain makes readiness fail, so load balancers stop sending new work while
// requests already here finish.
func (s *Server) Drain() { s.draining.Store(true) }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.Handle("GET /healthz", s.handle(s.healthz))
	mux.Handle("GET /readyz", s.handle(s.readyz))
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.metrics.Registry, promhttp.HandlerOpts{}))
	mux.Handle("GET /{$}", s.handle(func(w http.ResponseWriter, _ *http.Request) error {
		return ok(w, body{"name": "SeatSwift API", "status": "running"})
	}))
	mux.Handle("/", s.handle(func(http.ResponseWriter, *http.Request) error {
		return apperr.NotFound("NOT_FOUND", "Endpoint not found")
	}))

	return securityHeaders(s.observe(mux))
}

// healthz is liveness: can this process answer at all? It checks no
// dependencies, so a database outage doesn't restart every container.
func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) error {
	return ok(w, body{"status": "ok", "timestamp": time.Now().UTC()})
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	databaseUp := s.db.Ping(ctx) == nil
	status, code := "ready", http.StatusOK
	switch {
	case s.draining.Load():
		status, code = "draining", http.StatusServiceUnavailable
	case !databaseUp:
		status, code = "unavailable", http.StatusServiceUnavailable
	}

	return writeJSON(w, code, body{
		"status":    status,
		"timestamp": time.Now().UTC(),
		"services":  body{"database": upOrDown(databaseUp)},
	})
}

func upOrDown(up bool) string {
	if up {
		return "up"
	}
	return "down"
}
