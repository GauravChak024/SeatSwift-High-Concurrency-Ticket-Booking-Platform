// Package worker runs the background side of the system: the job queue, the
// expiry sweeper and daily maintenance. Any number of instances can run at once.
// The queue and the sweeper share work with SKIP LOCKED, and maintenance runs
// under an advisory lock.
package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"sync"
	"time"

	"seatswift/internal/apperr"
	"seatswift/internal/booking"
	"seatswift/internal/buildinfo"
	"seatswift/internal/catalog"
	"seatswift/internal/config"
	"seatswift/internal/outbox"
	"seatswift/internal/postgres"
)

const (
	Expiry      = "expiry"
	Outbox      = "outbox"
	Maintenance = "maintenance"

	maintenanceEvery   = time.Hour
	maintenanceLockKey = 7246132
	sweepBatch         = 500
	// The queue is polled all the time, so quiet spells are recorded this often.
	outboxReportEvery = 30 * time.Second
)

// Names lists every task, in the order they are reported.
var Names = []string{Expiry, Outbox, Maintenance}

// Instance identifies this process in logs and in the admin API.
var Instance = func() string {
	host, _ := os.Hostname()
	return fmt.Sprintf("%s:%d", host, os.Getpid())
}()

type Workers struct {
	db        *postgres.DB
	processor *outbox.Processor
	bookings  *booking.Engine
	catalog   *catalog.Service
	cfg       config.Worker
	log       *slog.Logger
}

func New(db *postgres.DB, p *outbox.Processor, b *booking.Engine, c *catalog.Service, cfg config.Worker, log *slog.Logger) *Workers {
	return &Workers{db: db, processor: p, bookings: b, catalog: c, cfg: cfg, log: log}
}

// Interval is how long a task waits between runs.
func Interval(cfg config.Worker, name string) time.Duration {
	switch name {
	case Expiry:
		return cfg.ExpiryEvery
	case Outbox:
		return max(cfg.Poll, time.Second)
	default:
		return maintenanceEvery
	}
}

// Run blocks until ctx ends and work in progress has finished.
func (w *Workers) Run(ctx context.Context) {
	w.log.Info("background workers started", "instance", Instance, "concurrency", w.cfg.Concurrency)
	var group sync.WaitGroup
	group.Go(func() { w.loop(ctx, Expiry) })
	group.Go(func() { w.loop(ctx, Maintenance) })
	group.Go(func() { w.processor.Run(ctx, w.outboxReporter(ctx)) })
	group.Wait()
	w.log.Info("background workers stopped")
}

func (w *Workers) loop(ctx context.Context, name string) {
	for {
		if _, err := w.RunNow(ctx, name); err != nil && ctx.Err() == nil {
			w.log.Error("worker run failed", "worker", name, "err", err)
		}
		// A little jitter, so instances started together drift apart.
		every := Interval(w.cfg, name)
		select {
		case <-ctx.Done():
			return
		case <-time.After(every + rand.N(every/10+1)):
		}
	}
}

// RunNow runs one task and records how it went. The loops and the admin API both
// use it. The work itself isn't cancelled by ctx: each transaction finishes.
func (w *Workers) RunNow(ctx context.Context, name string) (result any, err error) {
	started := time.Now()
	switch name {
	case Expiry:
		result, err = w.sweep(ctx)
	case Outbox:
		var claimed int
		claimed, err = w.processor.RunOnce(ctx)
		result = map[string]int{"jobsClaimed": claimed}
	case Maintenance:
		result, err = w.maintain(ctx)
	default:
		return nil, apperr.Validation("name: must be one of expiry, outbox, maintenance")
	}
	if ctx.Err() == nil {
		w.record(ctx, name, started, result, err)
	}
	return result, err
}

// sweep releases lapsed holds until there are none left.
func (w *Workers) sweep(ctx context.Context) (total booking.ExpireResult, err error) {
	for {
		batch, err := w.bookings.ExpireLapsed(ctx, sweepBatch)
		total.Expired += batch.Expired
		total.SeatsReleased += batch.SeatsReleased
		if err != nil || batch.Expired < sweepBatch {
			return total, err
		}
	}
}

func (w *Workers) maintain(ctx context.Context) (any, error) {
	result := map[string]any{"skipped": true}
	_, err := w.db.WithAdvisoryLock(ctx, maintenanceLockKey, func(ctx context.Context) error {
		result = map[string]any{}
		for _, sql := range []string{
			"DELETE FROM idempotency_keys WHERE created_at < now() - interval '2 days'",
			"DELETE FROM processed_webhook_events WHERE received_at < now() - interval '30 days'",
			"DELETE FROM outbox_jobs WHERE status = 'done' AND finished_at < now() - interval '30 days'",
		} {
			if _, err := w.db.Exec(ctx, sql); err != nil {
				return fmt.Errorf("prune old records: %w", err)
			}
		}

		due, err := w.catalog.SyncDue(ctx)
		if err != nil {
			return err
		}
		if due {
			// The current line-up keeps selling, and the next run tries again.
			if _, err := w.catalog.Sync(ctx); err != nil {
				w.log.Error("movie sync failed, keeping the current line-up", "err", err)
			}
		}

		created, err := w.catalog.ExtendSchedule(ctx)
		result["showsCreated"] = created
		return err
	})
	return result, err
}

// outboxReporter records the queue's activity now and then, and failures always.
func (w *Workers) outboxReporter(ctx context.Context) func(int, error) {
	claimed, started, failing := 0, time.Time{}, false
	return func(n int, err error) {
		claimed += n
		changed := (err != nil) != failing
		if !changed && time.Since(started) < outboxReportEvery {
			return
		}
		failing = err != nil
		if err != nil {
			w.log.Error("job queue unavailable", "err", err)
		}
		w.record(ctx, Outbox, time.Now(), map[string]int{"jobsClaimed": claimed}, err)
		claimed, started = 0, time.Now()
	}
}

// record saves a run for the admin API. Bookkeeping must never be the reason a
// worker stops, so a failure here is only logged.
func (w *Workers) record(ctx context.Context, name string, started time.Time, result any, failure error) {
	finished, build := time.Now(), buildinfo.Get()
	var success, failed *time.Time
	var message *string
	failures := 0
	if failure == nil {
		success = &finished
	} else {
		failed, failures = &finished, 1
		text := failure.Error()
		message = &text
		result = nil
	}
	var raw []byte
	if result != nil {
		raw, _ = json.Marshal(result)
	}

	_, err := w.db.Exec(ctx, `
		INSERT INTO worker_runs AS w
			(name, instance, interval_seconds, last_started_at, last_finished_at, last_success_at,
			 last_failure_at, last_duration_ms, last_error, last_result, run_count, failure_count,
			 build_commit, build_modified)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 1, $11, NULLIF($12, ''), $13)
		ON CONFLICT (name) DO UPDATE SET
			instance = EXCLUDED.instance,
			interval_seconds = EXCLUDED.interval_seconds,
			last_started_at = EXCLUDED.last_started_at,
			last_finished_at = EXCLUDED.last_finished_at,
			last_success_at = COALESCE(EXCLUDED.last_success_at, w.last_success_at),
			last_failure_at = COALESCE(EXCLUDED.last_failure_at, w.last_failure_at),
			last_duration_ms = EXCLUDED.last_duration_ms,
			last_error = EXCLUDED.last_error,
			last_result = COALESCE(EXCLUDED.last_result, w.last_result),
			run_count = w.run_count + 1,
			failure_count = w.failure_count + EXCLUDED.failure_count,
			build_commit = EXCLUDED.build_commit,
			build_modified = EXCLUDED.build_modified`,
		name, Instance, int(Interval(w.cfg, name).Seconds()), started, finished, success, failed,
		finished.Sub(started).Milliseconds(), message, raw, failures, build.Commit, build.Modified)
	if err != nil && ctx.Err() == nil {
		w.log.Warn("worker run not recorded", "worker", name, "err", err)
	}
}
