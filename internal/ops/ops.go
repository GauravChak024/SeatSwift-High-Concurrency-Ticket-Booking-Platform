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
	probes  Probes
	started time.Time
	status  statusCache
}

func NewService(db *postgres.DB, redis Pinger, c *catalog.Service, cfg config.Config, probes Probes) *Service {
	return &Service{db: db, redis: redis, catalog: c, cfg: cfg, probes: probes, started: time.Now()}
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
	Commit          *string         `json:"commit,omitempty"`
	Modified        bool            `json:"modified"`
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
			       last_failure_at, last_duration_ms, last_error, last_result, run_count, failure_count,
			       build_commit, build_modified
			FROM worker_runs`)
		if err != nil {
			return err
		}
		_, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct{}, error) {
			var w WorkerStatus
			err := row.Scan(&w.Name, &w.Instance, &w.IntervalSeconds, &w.LastStartedAt, &w.LastFinishedAt,
				&w.LastSuccessAt, &w.LastFailureAt, &w.LastDurationMs, &w.LastError, &w.LastResult, &w.RunCount, &w.FailureCount,
				&w.Commit, &w.Modified)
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
