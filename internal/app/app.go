// Package app is the composition root. It is the only place that knows how the
// pieces fit together, and it owns the order they start and stop in.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"time"

	"golang.org/x/sync/errgroup"

	"seatswift/internal/auth"
	"seatswift/internal/booking"
	"seatswift/internal/catalog"
	"seatswift/internal/config"
	"seatswift/internal/httpapi"
	"seatswift/internal/mail"
	"seatswift/internal/metrics"
	"seatswift/internal/payment"
	"seatswift/internal/postgres"
	"seatswift/internal/ratelimit"
	"seatswift/internal/redisx"
	"seatswift/internal/seatmap"
)

type App struct {
	cfg      config.Config
	log      *slog.Logger
	db       *postgres.DB
	redis    *redisx.Client
	mailer   mail.Sender
	auth     *auth.Service
	catalog  *catalog.Service
	seats    *seatmap.Store
	bookings *booking.Engine
	payments *payment.Service
	api      *httpapi.Server
	handler  http.Handler
}

// Option swaps out an external service. Tests use these, and only these: the
// rest of the app under test is the real thing.
type Option func(*App)

func WithMailer(m mail.Sender) Option { return func(a *App) { a.mailer = m } }

func New(cfg config.Config, log *slog.Logger, options ...Option) (*App, error) {
	db, err := postgres.Open(cfg.DB)
	if err != nil {
		return nil, err
	}

	a := &App{cfg: cfg, log: log, db: db, redis: redisx.New(cfg.Redis, log), mailer: mail.NewSender(cfg.Mail, log)}
	for _, option := range options {
		option(a)
	}

	m := metrics.New()
	a.auth = auth.NewService(a.db, a.redis, cfg.Auth)
	a.catalog = catalog.NewService(a.db, a.redis, cfg.Catalog, log)
	a.seats = seatmap.NewStore(a.db, a.redis, m)
	a.bookings = booking.NewEngine(a.db, a.redis, a.seats, m, cfg.Booking, log)
	a.payments = payment.NewService(a.db, a.bookings, payment.NewGateway(cfg.Payment, log), m, cfg.Payment, log)
	deps := httpapi.Deps{
		Config: cfg, Log: log, Metrics: m, DB: a.db, Redis: a.redis, Mailer: a.mailer,
		Auth: a.auth, OTPs: auth.NewOTPs(a.redis, cfg.Auth.OTP, cfg.Auth.JWTSecret),
		Catalog: a.catalog, Seats: a.seats, Bookings: a.bookings, Payments: a.payments,
	}
	if limits := cfg.RateLimit; limits.Enabled {
		deps.APILimit = ratelimit.New(a.redis, "api", limits.API, limits.APIWindow)
		deps.AuthLimit = ratelimit.New(a.redis, "auth", limits.Auth, limits.AuthWindow)
	}
	a.api = httpapi.New(deps)
	a.handler = a.api.Handler()
	return a, nil
}

func (a *App) Handler() http.Handler { return a.handler }

func (a *App) Auth() *auth.Service { return a.auth }

func (a *App) Catalog() *catalog.Service { return a.catalog }

func (a *App) Bookings() *booking.Engine { return a.bookings }

func (a *App) SeatMaps() *seatmap.Store { return a.seats }

// Listen runs the subscriptions that keep this instance in step with the
// others, until ctx ends.
func (a *App) Listen(ctx context.Context) {
	a.auth.ListenForRevocations(ctx)
}

// Close waits for background work, then lets go of the connections it needs.
func (a *App) Close() {
	a.api.Wait()
	a.db.Close()
	a.redis.Close()
}

// Serve runs until ctx is cancelled or something fails, then shuts down in
// order: stop being ready, finish requests in flight, close connections.
func (a *App) Serve(ctx context.Context) error {
	listener, err := net.Listen("tcp", a.cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	public := &http.Server{
		Handler:           a.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(a.log.Handler(), slog.LevelWarn),
	}
	admin := &http.Server{Addr: a.cfg.AdminAddr, Handler: adminHandler(), ReadHeaderTimeout: 5 * time.Second}

	group, groupCtx := errgroup.WithContext(ctx)
	group.Go(func() error {
		a.log.Info("api listening", "addr", listener.Addr().String(), "env", a.cfg.Env)
		return ignoreClosed(public.Serve(listener))
	})
	group.Go(func() error {
		a.Listen(groupCtx)
		return nil
	})
	group.Go(func() error {
		// Profiling is a convenience. Losing its port must not stop the API.
		if err := ignoreClosed(admin.ListenAndServe()); err != nil {
			a.log.Warn("admin listener not started", "err", err)
		}
		return nil
	})
	group.Go(func() error {
		<-groupCtx.Done()
		a.log.Info("shutting down")
		a.api.Drain()
		time.Sleep(a.cfg.DrainDelay)

		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.cfg.ShutdownTimeout)
		defer cancel()
		return errors.Join(public.Shutdown(stopCtx), admin.Close())
	})

	err = group.Wait()
	a.Close()
	a.log.Info("shutdown complete")
	return err
}

func ignoreClosed(err error) error {
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// adminHandler serves profiles on a separate listener that is never routed
// publicly. A heap dump contains whatever was in memory.
func adminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}
