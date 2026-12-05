package outbox_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/goleak"

	"seatswift/internal/config"
	"seatswift/internal/metrics"
	"seatswift/internal/outbox"
	"seatswift/internal/postgres"
	"seatswift/internal/testkit"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

const kind = "test.job"

type bench struct {
	t  *testing.T
	db *postgres.DB
}

func newBench(t *testing.T) bench {
	return bench{t, testkit.OpenDB(t, testkit.DBConfig(testkit.Database(t)))}
}

func (b bench) queue(jobs ...outbox.Job) {
	b.t.Helper()
	err := b.db.InTx(b.t.Context(), func(ctx context.Context, tx pgx.Tx) error {
		var batch pgx.Batch
		for _, j := range jobs {
			if j.Type == "" {
				j.Type = kind
			}
			if err := outbox.Queue(&batch, j); err != nil {
				return err
			}
		}
		return tx.SendBatch(ctx, &batch).Close()
	})
	if err != nil {
		b.t.Fatal(err)
	}
}

func (b bench) many(n int) {
	jobs := make([]outbox.Job, n)
	for i := range jobs {
		jobs[i] = outbox.Job{Payload: outbox.Payload{ReservationID: i + 1}, DedupeKey: fmt.Sprint("job-", i)}
	}
	b.queue(jobs...)
}

func (b bench) count(where string) (n int) {
	b.t.Helper()
	err := b.db.Run(context.Background(), func(ctx context.Context, q postgres.Querier) error {
		return q.QueryRow(ctx, "SELECT count(*) FROM outbox_jobs WHERE "+where).Scan(&n)
	})
	if err != nil {
		b.t.Fatal(err)
	}
	return n
}

func settings() config.Worker {
	return config.Worker{
		Concurrency: 4, Poll: 10 * time.Millisecond,
		Lease: time.Minute, JobTimeout: 30 * time.Second, DrainTimeout: 5 * time.Second,
	}
}

func (b bench) processor(cfg config.Worker, handler outbox.Handler) *outbox.Processor {
	return outbox.NewProcessor(b.db, map[string]outbox.Handler{kind: handler}, cfg, metrics.New(), slog.New(slog.DiscardHandler))
}

// start runs a processor in the background. The returned function stops it and
// waits for it to return.
func (b bench) start(p *outbox.Processor) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { p.Run(ctx, nil) })
	stop = sync.OnceFunc(func() { cancel(); wg.Wait() })
	b.t.Cleanup(stop)
	return stop
}

func (b bench) eventually(what string, check func() bool) {
	b.t.Helper()
	testkit.Eventually(b.t, 10*time.Second, what, check)
}

func TestSeveralProcessorsShareTheQueue(t *testing.T) {
	t.Parallel()
	b := newBench(t)
	b.many(300)

	var mu sync.Mutex
	runs := map[int]int{}
	var running, peak atomic.Int32
	handler := func(_ context.Context, p outbox.Payload) error {
		now := running.Add(1)
		defer running.Add(-1)
		for old := peak.Load(); now > old && !peak.CompareAndSwap(old, now); old = peak.Load() {
		}
		time.Sleep(time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		runs[p.ReservationID]++
		return nil
	}
	for range 3 {
		b.start(b.processor(settings(), handler))
	}
	b.eventually("every job to finish", func() bool { return b.count("status = 'done'") == 300 })

	for id, n := range runs {
		if n != 1 {
			t.Errorf("job %d ran %d times", id, n)
		}
	}
	if b.count("attempts <> 1") != 0 {
		t.Error("some jobs took more than one attempt")
	}
	if peak.Load() > 12 {
		t.Errorf("%d jobs ran at once, the limit is 3 processors of 4", peak.Load())
	}
}

func TestAJobExistsOnlyIfItsTransactionCommits(t *testing.T) {
	t.Parallel()
	b := newBench(t)
	_ = b.db.InTx(t.Context(), func(ctx context.Context, tx pgx.Tx) error {
		var batch pgx.Batch
		_ = outbox.Queue(&batch, outbox.Job{Type: kind, DedupeKey: "a"})
		_ = tx.SendBatch(ctx, &batch).Close()
		return errors.New("the booking failed")
	})
	if n := b.count("true"); n != 0 {
		t.Errorf("%d jobs survived a rollback", n)
	}
	b.queue(outbox.Job{DedupeKey: "a"})
	b.queue(outbox.Job{DedupeKey: "a"})
	if n := b.count("true"); n != 1 {
		t.Errorf("%d jobs for one dedupe key", n)
	}
}

func TestFailuresRetryThenDie(t *testing.T) {
	t.Parallel()
	b := newBench(t)
	b.queue(
		outbox.Job{DedupeKey: "bad", MaxAttempts: 2, Payload: outbox.Payload{Reason: "fail"}},
		outbox.Job{DedupeKey: "panics", Payload: outbox.Payload{Reason: "panic"}},
		outbox.Job{DedupeKey: "unknown", Type: "from.the.future"},
		outbox.Job{DedupeKey: "good"},
		outbox.Job{DedupeKey: "later", At: time.Now().Add(time.Hour)},
	)
	p := b.processor(settings(), func(_ context.Context, p outbox.Payload) error {
		switch p.Reason {
		case "fail":
			return errors.New("smtp said no " + strings.Repeat("x", 5000))
		case "panic":
			panic("nil map or something")
		}
		return nil
	})

	if n, err := p.RunOnce(t.Context()); n != 4 || err != nil {
		t.Fatalf("claimed %d, %v", n, err)
	}
	for what, where := range map[string]string{
		"the good job is done":                    "dedupe_key = 'good' AND status = 'done'",
		"the bad job waits, with its error":       "dedupe_key = 'bad' AND status = 'pending' AND last_error LIKE 'smtp%' AND available_at > now()",
		"a panic is a failure, not a crash":       "dedupe_key = 'panics' AND status = 'pending' AND last_error LIKE 'panic:%'",
		"an unknown type waits for a new version": "dedupe_key = 'unknown' AND status = 'pending'",
		"a delayed job hasn't been touched":       "dedupe_key = 'later' AND attempts = 0",
	} {
		if b.count(where) != 1 {
			t.Errorf("not true: %s", what)
		}
	}

	if _, err := b.db.Exec(t.Context(), "UPDATE outbox_jobs SET available_at = now() WHERE dedupe_key = 'bad'"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.count("dedupe_key = 'bad' AND status = 'dead' AND finished_at IS NOT NULL") != 1 {
		t.Error("the bad job should be dead after its last attempt")
	}
}

// A worker that stalls past its lease comes back to find someone else has the
// job. Whatever it thinks the result is, it must not be recorded.
func TestALateWorkerCannotFinishSomeoneElsesJob(t *testing.T) {
	t.Parallel()
	b := newBench(t)
	b.queue(outbox.Job{DedupeKey: "slow"})

	stalled, resume := make(chan struct{}), make(chan struct{})
	slow := b.processor(settings(), func(context.Context, outbox.Payload) error {
		close(stalled)
		<-resume
		return errors.New("a failure nobody should see")
	})
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = slow.RunOnce(context.Background()) })
	<-stalled

	if _, err := b.db.Exec(t.Context(), "UPDATE outbox_jobs SET locked_until = now() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	fast := b.processor(settings(), func(context.Context, outbox.Payload) error { return nil })
	if n, err := fast.RunOnce(t.Context()); n != 1 || err != nil {
		t.Fatalf("recovered %d jobs, %v", n, err)
	}
	close(resume)
	wg.Wait()

	if b.count("status = 'done' AND attempts = 2 AND last_error IS NULL") != 1 {
		t.Error("the late worker overwrote the result")
	}
}

func TestAJobThatKeepsKillingWorkersDies(t *testing.T) {
	t.Parallel()
	b := newBench(t)
	b.queue(outbox.Job{DedupeKey: "deadly"})
	if _, err := b.db.Exec(t.Context(), `UPDATE outbox_jobs
		SET status = 'processing', attempts = max_attempts, locked_until = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	p := b.processor(settings(), func(context.Context, outbox.Payload) error { t.Error("it ran again"); return nil })
	if _, err := p.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.count("status = 'dead'") != 1 {
		t.Error("it should be dead")
	}
}

func TestShutdownFinishesWhatItStarted(t *testing.T) {
	t.Parallel()
	b := newBench(t)
	b.many(50)
	started := make(chan struct{}, 50)
	stop := b.start(b.processor(settings(), func(ctx context.Context, _ outbox.Payload) error {
		started <- struct{}{}
		select {
		case <-time.After(100 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	<-started
	stop()

	if n := b.count("status = 'processing'"); n != 0 {
		t.Errorf("%d jobs were abandoned halfway", n)
	}
	if n := b.count("status = 'pending' AND attempts > 0"); n != 0 {
		t.Errorf("%d jobs were interrupted", n)
	}
	done, waiting := b.count("status = 'done'"), b.count("status = 'pending'")
	if done == 0 || waiting == 0 || done+waiting != 50 {
		t.Errorf("%d done and %d waiting", done, waiting)
	}
}

func TestShutdownGivesUpOnAStuckJob(t *testing.T) {
	t.Parallel()
	b := newBench(t)
	b.many(1)
	cfg := settings()
	cfg.DrainTimeout = 100 * time.Millisecond
	started := make(chan struct{})
	stop := b.start(b.processor(cfg, func(ctx context.Context, _ outbox.Payload) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}))
	<-started

	before := time.Now()
	stop()
	if took := time.Since(before); took > 3*time.Second {
		t.Errorf("shutdown took %s", took)
	}
	if b.count("status = 'pending' AND attempts = 1") != 1 {
		t.Error("the job should be back in the queue for another instance")
	}
}

func TestWakeSkipsThePoll(t *testing.T) {
	t.Parallel()
	b := newBench(t)
	cfg := settings()
	cfg.Poll = time.Hour
	ran := make(chan struct{})
	p := b.processor(cfg, func(context.Context, outbox.Payload) error { close(ran); return nil })
	b.start(p)
	time.Sleep(100 * time.Millisecond) // Let it find nothing and settle down.

	b.many(1)
	p.Wake()
	select {
	case <-ran:
	case <-time.After(3 * time.Second):
		t.Fatal("still waiting for the poll")
	}
}
