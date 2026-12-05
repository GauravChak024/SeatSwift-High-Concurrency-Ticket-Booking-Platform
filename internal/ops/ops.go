// Package ops answers "is it healthy, and what is it doing?" for admins. It
// reads everything from Postgres, so any API instance can report on workers
// running in other processes.
package ops

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"seatswift/internal/apperr"
	"seatswift/internal/catalog"
	"seatswift/internal/config"
	"seatswift/internal/postgres"
	"seatswift/internal/worker"
)

type Pinger interface{ Ping(context.Context) error }

type Service struct {
	db      *postgres.DB
	redis   Pinger
	catalog *catalog.Service
	cfg     config.Config
	started time.Time
}

func NewService(db *postgres.DB, redis Pinger, c *catalog.Service, cfg config.Config) *Service {
	return &Service{db: db, redis: redis, catalog: c, cfg: cfg, started: time.Now()}
}

type WorkerStatus struct {
	Name            string          `json:"name"`
	Health          string          `json:"health"`
	Instance        string          `json:"instance,omitempty"`
	IntervalSeconds int             `json:"intervalSeconds,omitempty"`
	LastStartedAt   *time.Time      `json:"lastStartedAt,omitempty"`
	LastFinishedAt  *time.Time      `json:"lastFinishedAt"`
	LastSuccessAt   *time.Time      `json:"lastSuccessAt,omitempty"`
	LastFailureAt   *time.Time      `json:"lastFailureAt,omitempty"`
	LastDurationMs  *int            `json:"lastDurationMs,omitempty"`
	LastError       *string         `json:"lastError,omitempty"`
	LastResult      json.RawMessage `json:"lastResult,omitempty"`
	NextRunAt       *time.Time      `json:"nextRunAt,omitempty"`
	RunCount        int64           `json:"runCount"`
	FailureCount    int64           `json:"failureCount"`
}

// judge gives a worker some slack past its interval before calling it stale.
func (w *WorkerStatus) judge(now time.Time) {
	if w.LastFinishedAt == nil {
		w.Health = "never_run"
		return
	}
	interval := time.Duration(w.IntervalSeconds) * time.Second
	next := w.LastFinishedAt.Add(interval)
	w.NextRunAt = &next

	switch {
	case w.LastFailureAt != nil && (w.LastSuccessAt == nil || w.LastFailureAt.After(*w.LastSuccessAt)):
		w.Health = "failing"
	case now.Sub(*w.LastFinishedAt) > max(3*interval, 2*time.Minute):
		w.Health = "stale"
	default:
		w.Health = "healthy"
	}
}

func (s *Service) Workers(ctx context.Context) ([]WorkerStatus, error) {
	byName := map[string]WorkerStatus{}
	err := s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, `
			SELECT name, instance, interval_seconds, last_started_at, last_finished_at, last_success_at,
			       last_failure_at, last_duration_ms, last_error, last_result, run_count, failure_count
			FROM worker_runs`)
		if err != nil {
			return err
		}
		_, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct{}, error) {
			var w WorkerStatus
			err := row.Scan(&w.Name, &w.Instance, &w.IntervalSeconds, &w.LastStartedAt, &w.LastFinishedAt,
				&w.LastSuccessAt, &w.LastFailureAt, &w.LastDurationMs, &w.LastError, &w.LastResult, &w.RunCount, &w.FailureCount)
			byName[w.Name] = w
			return struct{}{}, err
		})
		return err
	})
	if err != nil {
		return nil, err
	}

	now := time.Now()
	statuses := make([]WorkerStatus, 0, len(worker.Names))
	for _, name := range worker.Names {
		w := byName[name]
		w.Name = name
		w.judge(now)
		statuses = append(statuses, w)
	}
	return statuses, nil
}

type Queue struct {
	Pending          int                       `json:"pending"`
	Processing       int                       `json:"processing"`
	Done             int                       `json:"done"`
	Dead             int                       `json:"dead"`
	DueNow           int                       `json:"dueNow"`
	Scheduled        int                       `json:"scheduled"`
	OldestDueSeconds *int                      `json:"oldestDueSeconds"`
	NextScheduledAt  *time.Time                `json:"nextScheduledAt"`
	ByType           map[string]map[string]int `json:"byType"`
}

func (s *Service) Queue(ctx context.Context) (Queue, error) {
	stats := Queue{ByType: map[string]map[string]int{}}
	totals := map[string]int{}
	err := s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		var batch pgx.Batch
		batch.Queue("SELECT type, status, count(*) FROM outbox_jobs GROUP BY type, status").Query(func(rows pgx.Rows) error {
			var kind, status string
			var n int
			_, err := pgx.ForEachRow(rows, []any{&kind, &status, &n}, func() error {
				if stats.ByType[kind] == nil {
					stats.ByType[kind] = map[string]int{}
				}
				stats.ByType[kind][status] = n
				totals[status] += n
				return nil
			})
			return err
		})
		batch.Queue(`
			SELECT count(*) FILTER (WHERE available_at <= now()),
			       count(*) FILTER (WHERE available_at > now()),
			       extract(epoch FROM now() - min(available_at) FILTER (WHERE available_at <= now()))::int,
			       min(available_at) FILTER (WHERE available_at > now())
			FROM outbox_jobs WHERE status = 'pending'`).QueryRow(func(row pgx.Row) error {
			return row.Scan(&stats.DueNow, &stats.Scheduled, &stats.OldestDueSeconds, &stats.NextScheduledAt)
		})
		return q.SendBatch(ctx, &batch).Close()
	})
	stats.Pending, stats.Processing = totals["pending"], totals["processing"]
	stats.Done, stats.Dead = totals["done"], totals["dead"]
	return stats, err
}

type Job struct {
	ID          int64           `json:"id"`
	Type        string          `json:"type"`
	Status      string          `json:"status"`
	Attempts    int             `json:"attempts"`
	MaxAttempts int             `json:"max_attempts"`
	AvailableAt time.Time       `json:"available_at"`
	LockedUntil *time.Time      `json:"locked_until"`
	LastError   *string         `json:"last_error"`
	DedupeKey   *string         `json:"dedupe_key"`
	Payload     json.RawMessage `json:"payload"`
	CreatedAt   time.Time       `json:"created_at"`
	FinishedAt  *time.Time      `json:"finished_at"`
}

const jobColumns = `id, type, status, attempts, max_attempts, available_at, locked_until,
	last_error, dedupe_key, payload, created_at, finished_at`

// JobFilter narrows a listing. Empty strings match everything.
type JobFilter struct {
	Status, Type  string
	Limit, Offset int
}

func (s *Service) Jobs(ctx context.Context, f JobFilter) (jobs []Job, total int, err error) {
	const where = " FROM outbox_jobs WHERE ($1 = '' OR status = $1) AND ($2 = '' OR type = $2)"
	err = s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		if err := q.QueryRow(ctx, "SELECT count(*)"+where, f.Status, f.Type).Scan(&total); err != nil {
			return err
		}
		rows, err := q.Query(ctx, "SELECT "+jobColumns+where+" ORDER BY id DESC LIMIT $3 OFFSET $4",
			f.Status, f.Type, f.Limit, f.Offset)
		if err != nil {
			return err
		}
		jobs, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Job])
		return err
	})
	if jobs == nil {
		jobs = []Job{}
	}
	return jobs, total, err
}

func (s *Service) oneJob(ctx context.Context, sql string, id int) (j Job, err error) {
	err = s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, sql, id)
		if err != nil {
			return err
		}
		j, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Job])
		return err
	})
	return j, err
}

func (s *Service) Job(ctx context.Context, id int) (Job, error) {
	j, err := s.oneJob(ctx, "SELECT "+jobColumns+" FROM outbox_jobs WHERE id = $1", id)
	if errors.Is(err, pgx.ErrNoRows) {
		return j, apperr.NotFound("JOB_NOT_FOUND", "Job not found")
	}
	return j, err
}

// Retry puts a dead or waiting job back at the front of the queue. It raises the
// limit instead of resetting attempts. That number is the fencing token, and if
// it went back to 1 a worker from the job's first life could finish the new one.
func (s *Service) Retry(ctx context.Context, id int) (Job, error) {
	j, err := s.oneJob(ctx, `
		UPDATE outbox_jobs
		SET status = 'pending', max_attempts = attempts + 8, available_at = now(),
		    locked_until = NULL, finished_at = NULL
		WHERE id = $1 AND status IN ('pending', 'dead')
		RETURNING `+jobColumns, id)
	if !errors.Is(err, pgx.ErrNoRows) {
		return j, err
	}
	if j, err = s.Job(ctx, id); err != nil {
		return j, err
	}
	return j, apperr.Conflict("JOB_NOT_RETRYABLE", "Cannot retry a job that is "+j.Status)
}

type WebhookEvent struct {
	EventID    string    `json:"event_id"`
	Type       string    `json:"type"`
	ReceivedAt time.Time `json:"received_at"`
}

func (s *Service) Webhooks(ctx context.Context, limit int) (events []WebhookEvent, err error) {
	err = s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, `
			SELECT event_id, type, received_at FROM processed_webhook_events
			ORDER BY received_at DESC LIMIT $1`, limit)
		if err != nil {
			return err
		}
		events, err = pgx.CollectRows(rows, pgx.RowToStructByPos[WebhookEvent])
		return err
	})
	if events == nil {
		events = []WebhookEvent{}
	}
	return events, err
}

type Money struct {
	Count       int   `json:"count"`
	AmountPaise int64 `json:"amountPaise"`
}

type business struct {
	reservations  map[string]int
	payments      map[string]Money
	activeMovies  int
	upcomingShows int
	lastShow      *time.Time
}

func (s *Service) business(ctx context.Context) (business, error) {
	b := business{reservations: map[string]int{}, payments: map[string]Money{}}
	err := s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		var batch pgx.Batch
		batch.Queue("SELECT status, count(*) FROM reservations GROUP BY status").Query(func(rows pgx.Rows) error {
			var status string
			var n int
			_, err := pgx.ForEachRow(rows, []any{&status, &n}, func() error { b.reservations[status] = n; return nil })
			return err
		})
		batch.Queue("SELECT status, count(*), sum(amount_paise)::bigint FROM payments GROUP BY status").Query(func(rows pgx.Rows) error {
			var status string
			var m Money
			_, err := pgx.ForEachRow(rows, []any{&status, &m.Count, &m.AmountPaise}, func() error { b.payments[status] = m; return nil })
			return err
		})
		batch.Queue(`
			SELECT (SELECT count(*) FROM movies WHERE is_active), count(*), max(start_at)
			FROM shows WHERE start_at > now()`).QueryRow(func(row pgx.Row) error {
			return row.Scan(&b.activeMovies, &b.upcomingShows, &b.lastShow)
		})
		return q.SendBatch(ctx, &batch).Close()
	})
	return b, err
}

// Overview is the whole picture in one call.
func (s *Service) Overview(ctx context.Context) (map[string]any, error) {
	var (
		redisUp, syncDue, syncing bool
		workers                   []WorkerStatus
		queue                     Queue
		totals                    business
		lastSync                  *time.Time
	)
	group, ctx := errgroup.WithContext(ctx)
	group.Go(func() error { redisUp = s.redis.Ping(ctx) == nil; return nil })
	group.Go(func() error { syncing = s.catalog.IsSyncing(ctx); return nil })
	group.Go(func() (err error) { workers, err = s.Workers(ctx); return err })
	group.Go(func() (err error) { queue, err = s.Queue(ctx); return err })
	group.Go(func() (err error) { totals, err = s.business(ctx); return err })
	group.Go(func() (err error) { syncDue, err = s.catalog.SyncDue(ctx); return err })
	group.Go(func() (err error) { lastSync, err = s.catalog.LastSync(ctx); return err })
	if err := group.Wait(); err != nil {
		return nil, err
	}

	status, redis := "ok", "up"
	if !redisUp {
		redis = "down"
	}
	if !redisUp || queue.Dead > 0 {
		status = "degraded"
	}
	var nextSync *time.Time
	if lastSync != nil {
		next := lastSync.Add(s.cfg.Catalog.RefreshEvery)
		nextSync = &next
	}

	return map[string]any{
		"success":       true,
		"status":        status,
		"checkedAt":     time.Now().UTC(),
		"instance":      worker.Instance,
		"environment":   s.cfg.Env,
		"uptimeSeconds": int(time.Since(s.started).Seconds()),
		// Reaching this point took several queries, so Postgres is up.
		"services": map[string]string{"database": "up", "redis": redis},
		"workers":  workers,
		"queue":    queue,
		"movieSync": map[string]any{
			"configured": s.catalog.Configured(), "syncing": syncing, "due": syncDue,
			"lastSyncAt": lastSync, "nextSyncAt": nextSync,
		},
		"reservations": totals.reservations,
		"payments":     totals.payments,
		"schedule": map[string]any{
			"activeMovies": totals.activeMovies, "upcomingShows": totals.upcomingShows, "lastScheduledShow": totals.lastShow,
		},
	}, nil
}
