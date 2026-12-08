// Package httpapi is the HTTP layer: routing, validation and error mapping.
// Business rules live in the packages it calls.
package httpapi

import (
	"context"
	"crypto/subtle"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/sync/errgroup"

	"seatswift/internal/apperr"
	"seatswift/internal/auth"
	"seatswift/internal/booking"
	"seatswift/internal/catalog"
	"seatswift/internal/config"
	"seatswift/internal/mail"
	"seatswift/internal/metrics"
	"seatswift/internal/ops"
	"seatswift/internal/payment"
	"seatswift/internal/ratelimit"
	"seatswift/internal/realtime"
	"seatswift/internal/seatmap"
	"seatswift/internal/worker"
)

// Pinger is a dependency whose health the readiness probe reports.
type Pinger interface{ Ping(context.Context) error }

type Deps struct {
	Config   config.Config
	Log      *slog.Logger
	Metrics  *metrics.Metrics
	DB       Pinger
	Redis    Pinger
	Mailer   mail.Sender
	Auth     *auth.Service
	OTPs     *auth.OTPs
	Catalog  *catalog.Service
	Seats    *seatmap.Store
	Bookings *booking.Engine
	Payments *payment.Service
	Ops      *ops.Service
	Workers  *worker.Workers
	Hub      *realtime.Hub

	// Nil limiters turn rate limiting off.
	APILimit  *ratelimit.Limiter
	AuthLimit *ratelimit.Limiter
}

type Server struct {
	cfg       config.Config
	log       *slog.Logger
	metrics   *metrics.Metrics
	db        Pinger
	redis     Pinger
	mailer    mail.Sender
	auth      *auth.Service
	otps      *auth.OTPs
	catalog   *catalog.Service
	seats     *seatmap.Store
	bookings  *booking.Engine
	payments  *payment.Service
	ops       *ops.Service
	workers   *worker.Workers
	hub       *realtime.Hub
	apiLimit  *ratelimit.Limiter
	authLimit *ratelimit.Limiter

	draining   atomic.Bool
	background errgroup.Group
}

func New(d Deps) *Server {
	s := &Server{
		cfg: d.Config, log: d.Log, metrics: d.Metrics, db: d.DB, redis: d.Redis,
		mailer: d.Mailer, auth: d.Auth, otps: d.OTPs, catalog: d.Catalog, seats: d.Seats, bookings: d.Bookings,
		payments: d.Payments, ops: d.Ops, workers: d.Workers, hub: d.Hub,
		apiLimit: d.APILimit, authLimit: d.AuthLimit,
	}
	s.background.SetLimit(64)
	return s
}

// Drain makes readiness fail, so load balancers stop sending new work while
// requests already here finish.
func (s *Server) Drain() { s.draining.Store(true) }

// Wait blocks until work started by inBackground has finished.
func (s *Server) Wait() { _ = s.background.Wait() }

// inBackground runs work after the response has gone. It is tracked, so
// shutdown waits for it, and limited, so it can't pile up without bound.
func (s *Server) inBackground(ctx context.Context, what string, work func(context.Context) error) {
	ctx = context.WithoutCancel(ctx)
	started := s.background.TryGo(func() error {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := work(ctx); err != nil {
			s.log.WarnContext(ctx, what+" failed", "err", err)
		}
		return nil
	})
	if !started {
		s.log.WarnContext(ctx, what+" dropped, too much background work")
	}
}

// router registers an API route. Every one gets the rate limit and a deadline,
// and extra middleware runs after those, in the order given.
type router func(pattern string, h handlerFunc, extra ...middleware)

type middleware func(handlerFunc) handlerFunc

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	var route router = func(pattern string, h handlerFunc, extra ...middleware) {
		for i := len(extra) - 1; i >= 0; i-- {
			h = extra[i](h)
		}
		mux.Handle(pattern, s.handle(s.limitRequests(s.withDeadline(h))))
	}
	s.authRoutes(route)
	s.catalogRoutes(route)
	s.bookingRoutes(route)
	s.paymentRoutes(route)
	s.staffRoutes(route)
	mux.Handle("POST /api/payments/webhook", s.handle(s.withDeadline(s.webhook)))

	// No deadline on this one: it stays open for as long as the browser does.
	mux.Handle(streamPattern, s.handle(s.limitRequests(s.seatStream)))

	mux.Handle("GET /healthz", s.handle(s.healthz))
	mux.Handle("GET /readyz", s.handle(s.readyz))
	mux.Handle("GET /metrics", s.handle(s.serveMetrics))
	mux.Handle("GET /{$}", s.handle(func(w http.ResponseWriter, _ *http.Request) error {
		return ok(w, body{"name": "SeatSwift API", "status": "running"})
	}))
	mux.Handle("/", s.handle(func(http.ResponseWriter, *http.Request) error {
		return apperr.NotFound("NOT_FOUND", "Endpoint not found")
	}))

	return securityHeaders(s.cors(s.observe(mux)))
}

// healthz is liveness: can this process answer at all? It checks no
// dependencies, so a database outage doesn't restart every container.
func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) error {
	return ok(w, body{"status": "ok", "timestamp": time.Now().UTC()})
}

// readyz is readiness: should this instance get traffic? Losing Redis only
// degrades it, because bookings still work on Postgres alone.
func (s *Server) readyz(w http.ResponseWriter, r *http.Request) error {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	var databaseUp, redisUp bool
	var checks errgroup.Group
	checks.Go(func() error { databaseUp = s.db.Ping(ctx) == nil; return nil })
	checks.Go(func() error { redisUp = s.redis.Ping(ctx) == nil; return nil })
	_ = checks.Wait()

	status, code := "ready", http.StatusOK
	switch {
	case s.draining.Load():
		status, code = "draining", http.StatusServiceUnavailable
	case !databaseUp:
		status, code = "unavailable", http.StatusServiceUnavailable
	case !redisUp:
		status = "degraded"
	}

	return writeJSON(w, code, body{
		"status":    status,
		"timestamp": time.Now().UTC(),
		"services":  body{"database": upOrDown(databaseUp), "redis": upOrDown(redisUp)},
	})
}

func upOrDown(up bool) string {
	if up {
		return "up"
	}
	return "down"
}

func (s *Server) serveMetrics(w http.ResponseWriter, r *http.Request) error {
	if token := s.cfg.MetricsToken; token != "" {
		given := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(given, []byte("Bearer "+token)) != 1 {
			return apperr.Forbidden("Insufficient permissions")
		}
	} else if s.cfg.IsProduction() {
		return apperr.Forbidden("Insufficient permissions")
	}
	promhttp.HandlerFor(s.metrics.Registry, promhttp.HandlerOpts{}).ServeHTTP(w, r)
	return nil
}
