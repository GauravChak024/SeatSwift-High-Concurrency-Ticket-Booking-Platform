package postgres_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"seatswift/internal/postgres"
	"seatswift/internal/testkit"
	"seatswift/migrations"
)

func count(t *testing.T, db *postgres.DB, sql string, args ...any) (n int) {
	t.Helper()
	err := db.Run(t.Context(), func(ctx context.Context, q postgres.Querier) error {
		return q.QueryRow(ctx, sql, args...).Scan(&n)
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

const insertConfig = "INSERT INTO system_config (key, value) VALUES ('k', 'v')"

func TestInTx(t *testing.T) {
	t.Parallel()
	db := testkit.OpenDB(t, testkit.DBConfig(testkit.Database(t)))
	boom := errors.New("boom")

	err := db.InTx(t.Context(), func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, insertConfig); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the original error", err)
	}
	if n := count(t, db, "SELECT count(*) FROM system_config"); n != 0 {
		t.Fatalf("%d rows survived a rollback", n)
	}

	func() {
		defer func() { _ = recover() }()
		_ = db.InTx(t.Context(), func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, insertConfig)
			panic("handler bug")
		})
	}()
	if n := count(t, db, "SELECT count(*) FROM system_config"); n != 0 {
		t.Fatalf("%d rows survived a panic", n)
	}
	if n := count(t, db, `SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND state = 'idle in transaction'`); n != 0 {
		t.Fatalf("%d transactions leaked", n)
	}

	if err := db.InTx(t.Context(), func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, insertConfig)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, "SELECT count(*) FROM system_config"); n != 1 {
		t.Fatalf("%d rows after commit, want 1", n)
	}
}

func TestTransactionSurvivesTheCallerLeaving(t *testing.T) {
	t.Parallel()
	db := testkit.OpenDB(t, testkit.DBConfig(testkit.Database(t)))

	ctx, cancel := context.WithCancel(t.Context())
	err := db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		cancel() // The browser goes away with the work half done.
		_, err := tx.Exec(ctx, insertConfig)
		return err
	})
	if err != nil {
		t.Fatalf("a disconnect aborted the transaction: %v", err)
	}
	if n := count(t, db, "SELECT count(*) FROM system_config"); n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}
}

// occupy takes every connection until release is called.
func occupy(t *testing.T, db *postgres.DB, connections int) (release func()) {
	t.Helper()
	var ready, done sync.WaitGroup
	hold := make(chan struct{})
	for range connections {
		ready.Add(1)
		done.Go(func() {
			entered := sync.OnceFunc(ready.Done)
			defer entered() // A failed acquire must not hang the test.
			var err error
			for range 20 {
				err = db.Run(context.Background(), func(context.Context, postgres.Querier) error {
					entered()
					<-hold
					return nil
				})
				if !errors.Is(err, postgres.ErrPoolExhausted) {
					break
				}
				// On a busy machine, connecting alone can outlast a short timeout.
			}
			if err != nil {
				t.Errorf("a free connection was refused: %v", err)
			}
		})
	}
	ready.Wait()
	return sync.OnceFunc(func() { close(hold); done.Wait() })
}

func TestAnExhaustedPoolFailsFast(t *testing.T) {
	t.Parallel()
	cfg := testkit.DBConfig(testkit.Database(t))
	cfg.MaxConns, cfg.AcquireTimeout, cfg.MaxQueue = 2, time.Second, 1
	db := testkit.OpenDB(t, cfg)
	release := occupy(t, db, 2)
	defer release()

	queued := make(chan error, 1)
	go func() { queued <- db.Ping(context.Background()) }()
	testkit.Eventually(t, 5*time.Second, "a queued caller", func() bool {
		_, _, _, n := db.Stats()
		return n == 1
	})

	// The queue is full, so this one shouldn't even wait.
	started := time.Now()
	if err := db.Ping(t.Context()); !errors.Is(err, postgres.ErrPoolExhausted) {
		t.Fatalf("beyond the queue limit: %v", err)
	}
	if waited := time.Since(started); waited > 500*time.Millisecond {
		t.Errorf("took %s to refuse, want it immediate", waited)
	}

	err := <-queued
	if !errors.Is(err, postgres.ErrPoolExhausted) || !postgres.IsTransient(err) {
		t.Fatalf("after waiting: %v", err)
	}

	release()
	if err := db.Ping(t.Context()); err != nil {
		t.Fatalf("did not recover: %v", err)
	}
}

func TestASlowQueryIsCancelledAndTheConnectionReused(t *testing.T) {
	t.Parallel()
	cfg := testkit.DBConfig(testkit.Database(t))
	cfg.MaxConns, cfg.QueryTimeout = 1, 100*time.Millisecond
	db := testkit.OpenDB(t, cfg)

	backend := func() (pid int) {
		_ = db.Run(t.Context(), func(ctx context.Context, q postgres.Querier) error {
			return q.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid)
		})
		return pid
	}
	before := backend()

	_, err := db.Exec(t.Context(), "SELECT pg_sleep(5)")
	if !errors.Is(err, postgres.ErrTimeout) || !postgres.IsTransient(err) {
		t.Fatalf("err = %v, want a transient timeout", err)
	}
	if after := backend(); after != before {
		t.Errorf("backend changed from %d to %d: the timeout cost a connection", before, after)
	}
}

func TestAdvisoryLockHasOneHolder(t *testing.T) {
	t.Parallel()
	db := testkit.OpenDB(t, testkit.DBConfig(testkit.Database(t)))

	ran, err := db.WithAdvisoryLock(t.Context(), 42, func(ctx context.Context) error {
		again, err := db.WithAdvisoryLock(ctx, 42, func(context.Context) error { return nil })
		if again {
			t.Error("two holders at once")
		}
		return err
	})
	if !ran || err != nil {
		t.Fatalf("ran = %v, err = %v", ran, err)
	}

	if ran, _ := db.WithAdvisoryLock(t.Context(), 42, func(context.Context) error { return nil }); !ran {
		t.Error("the lock was not released")
	}
}

func TestMigrate(t *testing.T) {
	t.Parallel()
	url := testkit.EmptyDatabase(t)

	// Several instances booting at the same moment.
	results := make(chan []string, 5)
	var boots sync.WaitGroup
	for range 5 {
		boots.Go(func() {
			applied, err := postgres.Migrate(t.Context(), url, migrations.FS)
			if err != nil {
				t.Error(err)
			}
			results <- applied
		})
	}
	boots.Wait()
	close(results)

	workers := 0
	for applied := range results {
		if len(applied) > 0 {
			workers++
		}
	}
	if workers != 1 {
		t.Errorf("%d instances ran migrations, want exactly 1", workers)
	}
}

func TestMigrateRefusesAnEditedFile(t *testing.T) {
	t.Parallel()
	url := testkit.EmptyDatabase(t)
	file := func(sql string) fstest.MapFS {
		return fstest.MapFS{"001.sql": &fstest.MapFile{Data: []byte(sql)}}
	}

	if _, err := postgres.Migrate(t.Context(), url, file("CREATE TABLE a (id INT);\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := postgres.Migrate(t.Context(), url, file("CREATE TABLE a (id INT);\r\n")); err != nil {
		t.Errorf("line endings alone changed the checksum: %v", err)
	}
	_, err := postgres.Migrate(t.Context(), url, file("CREATE TABLE a (id BIGINT);\n"))
	if err == nil || !strings.Contains(err.Error(), "edited") {
		t.Errorf("err = %v, want a refusal", err)
	}
}

func TestSchemaMakesBadStatesUnrepresentable(t *testing.T) {
	t.Parallel()
	db := testkit.OpenDB(t, testkit.DBConfig(testkit.Database(t)))
	setup := `
		INSERT INTO external_movies (external_id, title) VALUES (1, 'A');
		INSERT INTO movies (external_movie_id, position, start_date, end_date) VALUES (1, 1, now(), now());
		INSERT INTO shows (movie_id, screen_id, start_at, end_at) VALUES (1, 1, now(), now() + interval '1 hour');
		INSERT INTO seat_instances (show_id, seat_id) VALUES (1, 1);`
	if _, err := db.Exec(t.Context(), setup); err != nil {
		t.Fatal(err)
	}

	for name, sql := range map[string]string{
		"a booked seat nobody owns":         "UPDATE seat_instances SET status = 'booked'",
		"a held seat with no expiry":        "UPDATE seat_instances SET status = 'held', hold_until = NULL",
		"a free seat with a hold":           "UPDATE seat_instances SET hold_until = now()",
		"one seat listed twice":             "INSERT INTO seat_instances (show_id, seat_id) VALUES (1, 1)",
		"deleting a show with seats":        "DELETE FROM shows",
		"a show that ends before it starts": "UPDATE shows SET end_at = start_at - interval '1 hour'",
	} {
		if _, err := db.Exec(t.Context(), sql); err == nil {
			t.Errorf("the database accepted %s", name)
		}
	}
}
