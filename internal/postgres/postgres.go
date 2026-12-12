// Package postgres wraps the pgx pool with the limits the rest of the code
// relies on: bounded queueing for a connection, and a deadline on every query.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"seatswift/internal/config"
)

// SQLSTATE values the application reacts to on purpose.
const (
	UniqueViolation = "23505"

	serializationFailure = "40001"
	deadlockDetected     = "40P01"
	tooManyConnections   = "53300"
	lockNotAvailable     = "55P03"
	queryCanceled        = "57014"
	adminShutdown        = "57P01"
	crashShutdown        = "57P02"
	cannotConnectNow     = "57P03"
)

var (
	// ErrPoolExhausted means no connection came free in time. The work was never
	// started, so a retry is always safe.
	ErrPoolExhausted = errors.New("postgres: connection pool exhausted")
	// ErrTimeout means the work started and ran out of time.
	ErrTimeout = errors.New("postgres: query deadline exceeded")
)

// Querier is what repositories need. A pooled connection and a transaction both
// satisfy it, so the same query code runs inside or outside a transaction.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	SendBatch(ctx context.Context, batch *pgx.Batch) pgx.BatchResults
}

type DB struct {
	pool           *pgxpool.Pool
	acquireTimeout time.Duration
	queryTimeout   time.Duration
	// admitted counts callers holding a connection or waiting for one.
	admitted atomic.Int64
	limit    int64
}

// Open builds the pool without connecting, so the process can start, answer
// health checks and recover by itself when Postgres comes back.
func Open(cfg config.DB) (*DB, error) {
	pc, err := pgxpool.ParseConfig(cfg.URL)
	if err != nil {
		return nil, errors.New("DATABASE_URL could not be parsed")
	}

	pc.MaxConns = int32(cfg.MaxConns)
	pc.MinConns = int32(min(cfg.MinConns, cfg.MaxConns))
	pc.MaxConnIdleTime = 5 * time.Minute
	pc.HealthCheckPeriod = 15 * time.Second
	pc.PingTimeout = time.Second
	pc.ConnConfig.ConnectTimeout = 3 * time.Second

	params := pc.ConnConfig.RuntimeParams
	params["application_name"] = "seatswift"
	params["timezone"] = "UTC"
	// Server-side backstops, in case this process is gone and can't cancel.
	params["statement_timeout"] = "15000"
	params["lock_timeout"] = "5000"
	params["idle_in_transaction_session_timeout"] = "30000"

	// By default pgx closes the connection when a context ends. Under load that
	// turns every timeout into a reconnect. Asking Postgres to cancel the query
	// keeps the connection, and the net.Conn deadline covers a silent server.
	pc.ConnConfig.BuildContextWatcherHandler = func(conn *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{Conn: conn, DeadlineDelay: time.Second}
	}

	pc.AfterConnect = func(_ context.Context, conn *pgx.Conn) error {
		conn.TypeMap().RegisterType(&pgtype.Type{
			Name:  "timestamptz",
			OID:   pgtype.TimestamptzOID,
			Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC},
		})
		return nil
	}

	pool, err := pgxpool.NewWithConfig(context.Background(), pc)
	if err != nil {
		return nil, fmt.Errorf("create postgres pool: %w", err)
	}
	return &DB{
		pool:           pool,
		acquireTimeout: cfg.AcquireTimeout,
		queryTimeout:   cfg.QueryTimeout,
		limit:          int64(cfg.MaxConns + cfg.MaxQueue),
	}, nil
}

func (db *DB) Close() { db.pool.Close() }

// Stats reports pool usage and how many callers are queueing.
func (db *DB) Stats() (inUse, idle, limit int32, queued int64) {
	stat := db.pool.Stat()
	inUse = stat.AcquiredConns()
	return inUse, stat.IdleConns(), stat.MaxConns(), max(0, db.admitted.Load()-int64(inUse))
}

// acquire queues for a connection, but not forever and not behind an unbounded
// crowd. Turning a request away early is cheaper for everyone than letting it
// wait for a connection it will time out holding.
func (db *DB) acquire(ctx context.Context) (conn *pgxpool.Conn, release func(), err error) {
	if db.admitted.Add(1) > db.limit {
		db.admitted.Add(-1)
		return nil, nil, ErrPoolExhausted
	}

	waitCtx, cancel := context.WithTimeout(ctx, db.acquireTimeout)
	defer cancel()

	conn, err = db.pool.Acquire(waitCtx)
	if err != nil {
		db.admitted.Add(-1)
		// Our own deadline, not the caller's.
		if ctx.Err() == nil && waitCtx.Err() != nil {
			return nil, nil, ErrPoolExhausted
		}
		return nil, nil, err
	}
	return conn, func() {
		// Destroys the connection if it is still inside a transaction.
		conn.Release()
		db.admitted.Add(-1)
	}, nil
}

// Run borrows a connection for one or more reads.
func (db *DB) Run(ctx context.Context, fn func(context.Context, Querier) error) error {
	conn, release, err := db.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()

	workCtx, cancel := context.WithTimeout(ctx, db.queryTimeout)
	defer cancel()
	return db.explain(ctx, workCtx, fn(workCtx, conn))
}

// InTx runs fn in a transaction: commit if it returns nil, roll back otherwise,
// including on panic. No code path can leave a transaction open.
//
// Once a connection is in hand the transaction is detached from the caller. A
// browser that disconnects mid-booking then can't abort a commit halfway, and
// the deadline still bounds the work.
func (db *DB) InTx(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	return db.inTx(ctx, db.queryTimeout, fn)
}

// InLongTx is InTx for maintenance that legitimately outlasts a request.
func (db *DB) InLongTx(ctx context.Context, limit time.Duration, fn func(context.Context, pgx.Tx) error) error {
	return db.inTx(ctx, limit, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('statement_timeout', $1, true)", strconv.FormatInt(limit.Milliseconds(), 10)); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

func (db *DB) inTx(ctx context.Context, limit time.Duration, fn func(context.Context, pgx.Tx) error) (err error) {
	conn, release, err := db.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()

	parent := context.WithoutCancel(ctx)
	workCtx, cancel := context.WithTimeout(parent, limit)
	defer cancel()

	tx, err := conn.Begin(workCtx)
	if err != nil {
		return db.explain(parent, workCtx, err)
	}

	committed := false
	defer func() {
		if committed {
			return
		}
		// A fresh deadline: workCtx may be the reason we're rolling back.
		rollbackCtx, cancel := context.WithTimeout(parent, 2*time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()

	if err := fn(workCtx, tx); err != nil {
		return db.explain(parent, workCtx, err)
	}
	if err := tx.Commit(workCtx); err != nil {
		return db.explain(parent, workCtx, fmt.Errorf("commit: %w", err))
	}
	committed = true
	return nil
}

// explain marks an error caused by our own deadline rather than the caller's.
func (db *DB) explain(parent, work context.Context, err error) error {
	if err != nil && work.Err() != nil && parent.Err() == nil {
		return fmt.Errorf("%w: %w", ErrTimeout, err)
	}
	return err
}

func (db *DB) Exec(ctx context.Context, sql string, args ...any) (tag pgconn.CommandTag, err error) {
	err = db.Run(ctx, func(ctx context.Context, q Querier) error {
		tag, err = q.Exec(ctx, sql, args...)
		return err
	})
	return tag, err
}

// WithAdvisoryLock runs fn if no other process holds the lock, and reports
// whether it ran. The lock belongs to the session, so it disappears with the
// process, and fn can take as long as it needs without an open transaction.
func (db *DB) WithAdvisoryLock(ctx context.Context, key int64, fn func(context.Context) error) (ran bool, err error) {
	conn, release, err := db.acquire(ctx)
	if err != nil {
		return false, err
	}
	defer release()

	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&locked); err != nil {
		return false, err
	}
	if !locked {
		return false, nil
	}

	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		// A pooled connection must never carry a lock to its next user.
		if _, unlockErr := conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1)", key); unlockErr != nil {
			_ = conn.Conn().Close(unlockCtx)
		}
	}()
	return true, fn(ctx)
}

func (db *DB) Ping(ctx context.Context) error {
	return db.Run(ctx, func(ctx context.Context, q Querier) error {
		_, err := q.Exec(ctx, "SELECT 1")
		return err
	})
}

// IsTransient reports whether the same request could work if retried later.
// These become 503s: an outage or overload, not a bug.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	for _, target := range []error{
		ErrPoolExhausted, ErrTimeout, context.DeadlineExceeded,
		pgconn.ErrConnClosed, net.ErrClosed, io.EOF, io.ErrUnexpectedEOF,
		syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.EPIPE,
	} {
		if errors.Is(err, target) {
			return true
		}
	}

	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case serializationFailure, deadlockDetected, tooManyConnections, lockNotAvailable,
			queryCanceled, adminShutdown, crashShutdown, cannotConnectNow:
			return true
		}
		return false
	}

	if _, ok := errors.AsType[*pgconn.ConnectError](err); ok {
		return true
	}
	netErr, ok := errors.AsType[net.Error](err)
	return ok && netErr.Timeout()
}

// IsUniqueViolation reports whether err broke the named unique constraint.
func IsUniqueViolation(err error, constraint string) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == UniqueViolation && pgErr.ConstraintName == constraint
}
