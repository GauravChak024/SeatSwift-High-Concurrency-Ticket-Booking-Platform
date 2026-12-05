package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"seatswift/internal/config"
	"seatswift/internal/metrics"
	"seatswift/internal/postgres"
)

// Handler runs one job. It may run more than once for the same job.
type Handler func(context.Context, Payload) error

// Processor runs jobs with a fixed pool of goroutines.
//
// One dispatcher claims jobs and hands them over a channel. It claims only as
// many as there are idle workers: a job claimed early would sit in memory with
// its lease running down, out of reach of instances that are free to run it.
type Processor struct {
	db       *postgres.DB
	handlers map[string]Handler
	cfg      config.Worker
	metrics  *metrics.Metrics
	log      *slog.Logger
	wake     chan struct{}
}

func NewProcessor(db *postgres.DB, handlers map[string]Handler, cfg config.Worker, m *metrics.Metrics, log *slog.Logger) *Processor {
	return &Processor{
		db: db, handlers: handlers, cfg: cfg, metrics: m, log: log,
		wake: make(chan struct{}, 1),
	}
}

// Wake skips the rest of the current poll interval. It never blocks, and any
// number of calls before the dispatcher looks count as one.
func (p *Processor) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

type claimedJob struct {
	ID          int64
	Type        string
	Payload     Payload
	Attempts    int
	MaxAttempts int
}

// Run processes jobs until ctx ends. It then stops claiming, gives jobs already
// running cfg.DrainTimeout to finish, and returns. onBatch, if not nil, hears
// how many jobs each claim found.
func (p *Processor) Run(ctx context.Context, onBatch func(claimed int, err error)) {
	// Jobs outlive ctx by the drain timeout. Cancelling them at once would cut
	// off an SMTP conversation and send the email again on the retry.
	jobCtx, abandon := context.WithCancel(context.WithoutCancel(ctx))
	defer abandon()
	stopDrain := context.AfterFunc(ctx, func() { time.AfterFunc(p.cfg.DrainTimeout, abandon) })
	defer stopDrain()

	jobs := make(chan claimedJob, p.cfg.Concurrency)
	idle := make(chan struct{}, p.cfg.Concurrency)
	for range p.cfg.Concurrency {
		idle <- struct{}{}
	}

	var group errgroup.Group
	for range p.cfg.Concurrency {
		group.Go(func() error {
			for job := range jobs {
				p.execute(jobCtx, job)
				idle <- struct{}{}
			}
			return nil
		})
	}
	group.Go(func() error {
		defer close(jobs)
		p.dispatch(ctx, jobs, idle, onBatch)
		return nil
	})
	_ = group.Wait()
}

func (p *Processor) dispatch(ctx context.Context, jobs chan<- claimedJob, idle chan struct{}, onBatch func(int, error)) {
	var lastRecovery time.Time
	for {
		// Wait for one idle worker, then count any others.
		select {
		case <-ctx.Done():
			return
		case <-idle:
		}
		slots := 1
		for more := true; more; {
			select {
			case <-idle:
				slots++
			default:
				more = false
			}
		}

		if time.Since(lastRecovery) > p.cfg.Lease/4 {
			lastRecovery = time.Now()
			if err := p.recoverStale(ctx); err != nil && ctx.Err() == nil {
				p.log.Warn("stale jobs not recovered", "err", err)
			}
		}

		claimed, err := p.claim(ctx, slots)
		for _, job := range claimed {
			jobs <- job // Never blocks: there is an idle worker for each.
		}
		for range slots - len(claimed) {
			idle <- struct{}{}
		}
		if ctx.Err() != nil {
			return
		}
		if onBatch != nil {
			onBatch(len(claimed), err)
		}
		if len(claimed) == slots {
			continue // There is probably more.
		}

		// Nothing left to do, or Postgres is down. Either way, wait a little.
		select {
		case <-ctx.Done():
			return
		case <-p.wake:
		case <-time.After(p.cfg.Poll/2 + rand.N(p.cfg.Poll)):
		}
	}
}

// RunOnce processes one batch and reports how many jobs it claimed.
func (p *Processor) RunOnce(ctx context.Context) (int, error) {
	if err := p.recoverStale(ctx); err != nil {
		return 0, err
	}
	jobs, err := p.claim(ctx, p.cfg.Concurrency)
	if err != nil {
		return 0, err
	}
	var group errgroup.Group
	for _, job := range jobs {
		group.Go(func() error { p.execute(context.WithoutCancel(ctx), job); return nil })
	}
	return len(jobs), group.Wait()
}

// claim leases due jobs. SKIP LOCKED means any number of workers can do this at
// once without waiting for each other or getting the same job.
func (p *Processor) claim(ctx context.Context, limit int) (jobs []claimedJob, err error) {
	// A transaction, so a claim can't be lost between Postgres and here if ctx
	// ends in the middle of it.
	err = p.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			WITH due AS (
				SELECT id FROM outbox_jobs
				WHERE status = 'pending' AND available_at <= now()
				ORDER BY available_at, id
				LIMIT $1
				FOR UPDATE SKIP LOCKED
			)
			UPDATE outbox_jobs job
			SET status = 'processing', attempts = job.attempts + 1, locked_until = now() + $2
			FROM due WHERE job.id = due.id
			RETURNING job.id, job.type, job.payload, job.attempts, job.max_attempts`, limit, p.cfg.Lease)
		if err != nil {
			return err
		}
		jobs, err = pgx.CollectRows(rows, pgx.RowToStructByPos[claimedJob])
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("claim jobs: %w", err)
	}
	return jobs, nil
}

func (p *Processor) execute(ctx context.Context, job claimedJob) {
	started := time.Now()
	err := p.handle(ctx, job)
	p.metrics.JobDuration.WithLabelValues(job.Type).Observe(time.Since(started).Seconds())

	outcome := "done"
	if err != nil {
		outcome = "retry"
		if job.Attempts >= job.MaxAttempts {
			outcome = "dead"
		}
	}

	// The result has to be saved even if the drain timeout just cancelled ctx.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	saved, saveErr := p.finish(saveCtx, job, outcome, err)
	switch {
	case saveErr != nil:
		// The lease runs out and another worker repeats the job.
		p.log.Error("job result not saved", "job", job.ID, "type", job.Type, "err", saveErr)
		outcome = "unsaved"
	case !saved:
		p.log.Warn("job finished after its lease was lost", "job", job.ID, "type", job.Type)
		outcome = "lease_lost"
	case err != nil:
		p.log.Warn("job failed", "job", job.ID, "type", job.Type, "attempt", job.Attempts, "outcome", outcome, "err", err)
	}
	p.metrics.Jobs.WithLabelValues(job.Type, outcome).Inc()
}

// handle contains a panic, because one bad job must not take the process down.
func (p *Processor) handle(ctx context.Context, job claimedJob) (err error) {
	defer func() {
		if panicked := recover(); panicked != nil {
			p.log.Error("job panicked", "job", job.ID, "type", job.Type, "panic", panicked, "stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", panicked)
		}
	}()

	handler, ok := p.handlers[job.Type]
	if !ok {
		// Perhaps queued by a newer version during a deploy, so retry, not drop.
		return errors.New("no handler for this job type")
	}
	ctx, cancel := context.WithTimeout(ctx, p.cfg.JobTimeout)
	defer cancel()
	return handler(ctx, job.Payload)
}

// finish records the outcome if this worker still owns the job. attempts is the
// fencing token: it only ever rises, so if the lease ran out and someone else
// claimed the job, the number no longer matches and nothing is changed.
func (p *Processor) finish(ctx context.Context, job claimedJob, outcome string, cause error) (saved bool, err error) {
	var status string
	var message *string
	var delay time.Duration
	switch outcome {
	case "done":
		status = "done"
	case "dead":
		status = "dead"
	default:
		status = "pending"
		delay = backoff(job.Attempts)
	}
	if cause != nil {
		text := cause.Error()
		text = text[:min(len(text), 2000)]
		message = &text
	}

	tag, err := p.db.Exec(ctx, `
		UPDATE outbox_jobs
		SET status = $3::varchar, locked_until = NULL, last_error = $4,
		    available_at = CASE WHEN $3::varchar = 'pending' THEN now() + $5 ELSE available_at END,
		    finished_at = CASE WHEN $3::varchar = 'pending' THEN NULL ELSE now() END
		WHERE id = $1 AND attempts = $2 AND status = 'processing'`,
		job.ID, job.Attempts, status, message, delay)
	return err == nil && tag.RowsAffected() == 1, err
}

const (
	backoffBase = 2 * time.Second
	backoffMax  = 15 * time.Minute
)

// backoff doubles with each attempt up to a cap. Half of it is random, so jobs
// that failed together don't all come back together.
func backoff(attempt int) time.Duration {
	ceiling := backoffMax
	if shift := attempt - 1; shift < 10 {
		ceiling = min(backoffMax, backoffBase<<shift)
	}
	return ceiling/2 + rand.N(ceiling/2+1)
}

// recoverStale returns jobs whose worker disappeared. One that has used up its
// attempts this way is probably what's killing the workers, so it goes to dead.
func (p *Processor) recoverStale(ctx context.Context) error {
	tag, err := p.db.Exec(ctx, `
		UPDATE outbox_jobs
		SET status = CASE WHEN attempts >= max_attempts THEN 'dead' ELSE 'pending' END,
		    finished_at = CASE WHEN attempts >= max_attempts THEN now() END,
		    last_error = COALESCE(last_error, 'worker lost: lease expired'),
		    locked_until = NULL
		WHERE id IN (
			SELECT id FROM outbox_jobs
			WHERE status = 'processing' AND locked_until < now()
			FOR UPDATE SKIP LOCKED
		)`)
	if err == nil && tag.RowsAffected() > 0 {
		p.log.Warn("recovered jobs from a lost worker", "jobs", tag.RowsAffected())
	}
	return err
}
