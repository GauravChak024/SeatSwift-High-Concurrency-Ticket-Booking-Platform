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
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"golang.org/x/sync/errgroup"

	"seatswift/internal/auth"
	"seatswift/internal/booking"
	"seatswift/internal/buildinfo"
	"seatswift/internal/catalog"
	"seatswift/internal/config"
	"seatswift/internal/httpapi"
	"seatswift/internal/mail"
	"seatswift/internal/metrics"
	"seatswift/internal/ops"
	"seatswift/internal/outbox"
	"seatswift/internal/payment"
	"seatswift/internal/postgres"
	"seatswift/internal/ratelimit"
	"seatswift/internal/realtime"
	"seatswift/internal/redisx"
	"seatswift/internal/seatmap"
	"seatswift/internal/worker"
)

type App struct {
	cfg      config.Config
	log      *slog.Logger
	metrics  *metrics.Metrics
	db       *postgres.DB
	workerDB *postgres.DB
	redis    *redisx.Client
	mailer   mail.Sender
	auth     *auth.Service
	catalog  *catalog.Service
	seats    *seatmap.Store
	hub      *realtime.Hub
	bookings *booking.Engine
	payments *payment.Service
	workers  *worker.Workers
	api      *httpapi.Server
	handler  http.Handler
}

// Option swaps out an external service. Tests use these, and only these: the
// rest of the app under test is the real thing.
type Option func(*App)

func WithMailer(m mail.Sender) Option { return func(a *App) { a.mailer = m } }

// New builds everything and connects to nothing. Pools dial when first used, so
// the process can start, and report itself unready, while Postgres is away.
func New(cfg config.Config, log *slog.Logger, options ...Option) (*App, error) {
	db, err := postgres.Open(cfg.DB)
	if err != nil {
		return nil, err
	}
	workerPool := cfg.DB
	workerPool.MaxConns, workerPool.MinConns = cfg.Worker.DBConns, 1
	workerDB, err := postgres.Open(workerPool)
	if err != nil {
		db.Close()
		return nil, err
	}

	a := &App{
		cfg: cfg, log: log, metrics: metrics.New(), db: db, workerDB: workerDB,
		redis: redisx.New(cfg.Redis, log), mailer: mail.NewSender(cfg.Mail, log),
	}
	a.metrics.WatchPool("api", db.Stats)
	a.metrics.WatchPool("workers", workerDB.Stats)
	for _, option := range options {
		option(a)
	}

	a.seats = seatmap.NewStore(a.db, a.redis, a.metrics)
	a.hub = realtime.NewHub(a.redis, a.metrics, cfg.Realtime, log)
	gateway := payment.NewGateway(cfg.Payment, log)

	// Requests and background work run the same code on different pools.
	var processor *outbox.Processor
	a.workers, processor = a.buildWorkers(gateway)
	a.buildAPI(gateway, processor)
	return a, nil
}

func (a *App) buildWorkers(gateway *payment.Gateway) (*worker.Workers, *outbox.Processor) {
	cfg, db := a.cfg, a.workerDB
	bookings := booking.NewEngine(db, a.redis, a.seats, a.hub, a.metrics, cfg.Booking, a.log)
	payments := payment.NewService(db, bookings, gateway, a.metrics, cfg.Payment, a.log)
	movies := catalog.NewService(db, a.redis, cfg.Catalog, a.log)
	emails := booking.NewEmails(db, a.mailer, cfg.Booking.RemindBefore)

	processor := outbox.NewProcessor(db, map[string]outbox.Handler{
		outbox.ConfirmationEmail: emails.Confirmation,
		outbox.ReminderEmail:     emails.Reminder,
		outbox.RefundEmail:       emails.Refund,
		outbox.Refund:            payments.RefundJob,
		outbox.CancelIntent:      payments.CancelIntentJob,
	}, cfg.Worker, a.metrics, a.log)
	return worker.New(db, processor, bookings, movies, cfg.Worker, a.log), processor
}

func (a *App) buildAPI(gateway *payment.Gateway, processor *outbox.Processor) {
	cfg := a.cfg
	a.auth = auth.NewService(a.db, a.redis, cfg.Auth)
	a.catalog = catalog.NewService(a.db, a.redis, cfg.Catalog, a.log)
	a.bookings = booking.NewEngine(a.db, a.redis, a.seats, a.hub, a.metrics, cfg.Booking, a.log)
	a.bookings.OnJobQueued(processor.Wake)
	a.payments = payment.NewService(a.db, a.bookings, gateway, a.metrics, cfg.Payment, a.log)

	deps := httpapi.Deps{
		Config: cfg, Log: a.log, Metrics: a.metrics, DB: a.db, Redis: a.redis, Mailer: a.mailer,
		Auth: a.auth, OTPs: auth.NewOTPs(a.redis, cfg.Auth.OTP, cfg.Auth.JWTSecret),
		Catalog: a.catalog, Seats: a.seats, Bookings: a.bookings, Payments: a.payments,
		Ops: ops.NewService(a.db, a.redis, a.catalog, cfg, ops.Probes{Stripe: gateway.Health, Streams: a.hub.Clients}), Workers: a.workers, Hub: a.hub,
	}
	if limits := cfg.RateLimit; limits.Enabled {
		deps.APILimit = ratelimit.New(a.redis, "api", limits.API, limits.APIWindow)
		deps.AuthLimit = ratelimit.New(a.redis, "auth", limits.Auth, limits.AuthWindow)
	}
	a.api = httpapi.New(deps)
	a.handler = a.api.Handler()
}

func (a *App) Handler() http.Handler     { return a.handler }
func (a *App) Auth() *auth.Service       { return a.auth }
func (a *App) Bookings() *booking.Engine { return a.bookings }
func (a *App) SeatMaps() *seatmap.Store  { return a.seats }
func (a *App) Hub() *realtime.Hub        { return a.hub }
func (a *App) Workers() *worker.Workers  { return a.workers }

// Listen runs the subscriptions that keep this instance in step with the
// others, until ctx ends.
func (a *App) Listen(ctx context.Context) {
	var group sync.WaitGroup
	group.Go(func() { a.auth.ListenForRevocations(ctx) })
	group.Go(func() { a.hub.Listen(ctx) })
	group.Wait()
}

// Close waits for background work, then lets go of the connections it needs.
func (a *App) Close() {
	a.api.Wait()
	a.db.Close()
	a.workerDB.Close()
	a.redis.Close()
}

// Serve runs the API, and the workers too if they are enabled, until ctx is
// cancelled or something fails.
//
// Shutdown goes in order, because each step still needs the ones after it:
// stop being ready, finish requests, finish jobs, close connections.
func (a *App) Serve(ctx context.Context) error {
	listener, err := net.Listen("tcp", a.cfg.HTTPAddr)
	if err != nil {
		a.Close()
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
	public.RegisterOnShutdown(a.hub.Close)

	return a.run(ctx,
		func() error {
			a.log.Info("api listening", "addr", listener.Addr().String(), "env", a.cfg.Env,
				"instance", ops.InstanceID, "commit", buildinfo.Get().Commit)
			return ignoreClosed(public.Serve(listener))
		},
		func(stopCtx context.Context) error {
			a.api.Drain()
			time.Sleep(a.cfg.DrainDelay)
			return public.Shutdown(stopCtx)
		},
		a.cfg.Worker.Enabled)
}

// Work runs only the background workers, until ctx is cancelled.
func (a *App) Work(ctx context.Context) error {
	return a.run(ctx, nil, nil, true)
}

func (a *App) run(ctx context.Context, serve func() error, stop func(context.Context) error, workers bool) error {
	group, groupCtx := errgroup.WithContext(ctx)
	// Background work keeps running while the last requests finish.
	backgroundCtx, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	defer stopBackground()

	admin := &http.Server{Addr: a.cfg.AdminAddr, Handler: a.adminHandler(), ReadHeaderTimeout: 5 * time.Second}
	group.Go(func() error {
		// Profiling is a convenience. Losing its port must not stop the service.
		if err := ignoreClosed(admin.ListenAndServe()); err != nil {
			a.log.Warn("admin listener not started", "err", err)
		}
		return nil
	})
	if serve != nil {
		group.Go(serve)
		group.Go(func() error { a.Listen(backgroundCtx); return nil })
	}
	if workers {
		group.Go(func() error { a.workers.Run(backgroundCtx); return nil })
	}

	group.Go(func() error {
		<-groupCtx.Done()
		a.log.Info("shutting down")
		defer stopBackground()
		var err error
		if stop != nil {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.cfg.ShutdownTimeout)
			defer cancel()
			err = stop(stopCtx)
		}
		return errors.Join(err, admin.Close())
	})

	err := group.Wait()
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

// adminHandler serves profiles and metrics on a listener that is never routed
// publicly. A heap dump contains whatever was in memory.
func (a *App) adminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(a.metrics.Registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}
