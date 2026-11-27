package testkit

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"seatswift/internal/postgres"
)

var movieCounter atomic.Int64

// Movie creates a retired movie, so it never collides with a line-up.
func (a *App) Movie(title string) (id int) {
	a.T.Helper()
	a.One(`
		WITH e AS (
			INSERT INTO external_movies (external_id, title, runtime_minutes, rating, popularity)
			VALUES ($1, $2, 120, 7, 10) RETURNING id
		)
		INSERT INTO movies (external_movie_id, position, start_date, end_date, is_active)
		SELECT id, 1, CURRENT_DATE, CURRENT_DATE + 14, false FROM e RETURNING id`,
		[]any{100_000 + movieCounter.Add(1), title}, &id)
	return id
}

type Show struct {
	ID    int
	Movie int
	// Seats holds seat instance IDs in order, A1 first.
	Seats []int
}

// Show creates a 300-seat show on screen 1 that starts after the given delay,
// which may be negative, and runs for four hours.
func (a *App) Show(startsIn time.Duration) Show {
	a.T.Helper()
	s := Show{Movie: a.Movie("Fixture")}
	a.One(`INSERT INTO shows (movie_id, screen_id, start_at, end_at)
	       VALUES ($1, 1, now() + $2, now() + $2 + interval '4 hours') RETURNING id`,
		[]any{s.Movie, startsIn}, &s.ID)

	err := a.DB.Run(context.Background(), func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, `
			INSERT INTO seat_instances (show_id, seat_id)
			SELECT $1, id FROM seats WHERE screen_id = 1 ORDER BY id RETURNING id`, s.ID)
		if err != nil {
			return err
		}
		s.Seats, err = pgx.CollectRows(rows, pgx.RowTo[int])
		return err
	})
	if err != nil {
		a.T.Fatal(err)
	}
	return s
}

// LockTable blocks every query on a table until the returned function is called,
// so a test can stop the app at a known point.
func (a *App) LockTable(table string) (unlock func()) {
	a.T.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, a.Cfg.DB.URL)
	if err != nil {
		a.T.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "BEGIN; LOCK TABLE "+table+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		a.T.Fatal(err)
	}
	unlock = sync.OnceFunc(func() { _ = conn.Close(ctx) })
	a.T.Cleanup(unlock)
	return unlock
}
