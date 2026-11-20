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

	"seatswift/internal/config"
	"seatswift/internal/httpapi"
	"seatswift/internal/metrics"
	"seatswift/internal/postgres"
)

type App struct {
	cfg     config.Config
	log     *slog.Logger
	db      *postgres.DB
	api     *httpapi.Server
	handler http.Handler
}

func New(cfg config.Config, log *slog.Logger) (*App, error) {
	db, err := postgres.Open(cfg.DB)
	if err != nil {
		return nil, err
	}

	api := httpapi.New(httpapi.Deps{Config: cfg, Log: log, Metrics: metrics.New(), DB: db})
	return &App{cfg: cfg, log: log, db: db, api: api, handler: api.Handler()}, nil
}

func (a *App) Handler() http.Handler { return a.handler }

func (a *App) Close() { a.db.Close() }

// Serve runs until ctx is cancelled or something fails, then shuts down in
// order: stop being ready, finish requests in flight, close the pool.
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
