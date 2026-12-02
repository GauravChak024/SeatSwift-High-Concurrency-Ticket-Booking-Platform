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

// Reserve sends a reservation. Extra arguments are header pairs.
func (a *App) Reserve(u User, show Show, seats []int, headers ...string) Response {
	a.T.Helper()
	return a.Post("/api/bookings/reserve", u.Token, Map{"showId": show.ID, "seatIds": seats}, headers...)
}

// ReservationID reads the ID out of a successful Reserve.
func (r Response) ReservationID() int {
	r.t.Helper()
	return int(r.Want(200).JSON()["reservationId"].(float64))
}

// ExpireHold moves a reservation's deadline into the past.
func (a *App) ExpireHold(reservationID int) {
	a.T.Helper()
	a.Exec("UPDATE reservations SET hold_expires_at = now() - interval '1 minute' WHERE id = $1", reservationID)
	a.Exec("UPDATE seat_instances SET hold_until = now() - interval '1 minute' WHERE reservation_id = $1", reservationID)
}

func (a *App) SeatStatus(seat int) (status string) {
	a.T.Helper()
	a.One("SELECT status FROM seat_instances WHERE id = $1", []any{seat}, &status)
	return status
}

func (a *App) ReservationStatus(id int) (status string) {
	a.T.Helper()
	a.One("SELECT status FROM reservations WHERE id = $1", []any{id}, &status)
	return status
}

// audits count states that must never exist, however a run went.
var audits = map[string]string{
	"seats sold twice": `
		SELECT count(*) FROM (
			SELECT 1 FROM reservation_seats rs JOIN reservations r ON r.id = rs.reservation_id
			WHERE r.status IN ('pending', 'confirmed', 'checked_in')
			GROUP BY rs.seat_instance_id HAVING count(*) > 1) x`,
	"seats that disagree with their reservation": `
		SELECT count(*) FROM seat_instances si LEFT JOIN reservations r ON r.id = si.reservation_id
		WHERE (si.status IN ('booked', 'checked_in') AND r.status NOT IN ('confirmed', 'checked_in'))
		   OR (si.status = 'held' AND r.status <> 'pending')`,
	"active reservations missing a seat": `
		SELECT count(*) FROM reservations r
		JOIN reservation_seats rs ON rs.reservation_id = r.id
		JOIN seat_instances si ON si.id = rs.seat_instance_id
		WHERE r.status IN ('pending', 'confirmed', 'checked_in') AND si.reservation_id IS DISTINCT FROM r.id`,
	"users with two pending reservations": `
		SELECT count(*) FROM (
			SELECT 1 FROM reservations WHERE status = 'pending' GROUP BY user_id HAVING count(*) > 1) x`,
	"confirmed bookings nobody paid for": `
		SELECT count(*) FROM reservations r WHERE r.status IN ('confirmed', 'checked_in')
		AND NOT EXISTS (SELECT 1 FROM payments p WHERE p.reservation_id = r.id AND p.status = 'captured')`,
	"payments of the wrong amount": `
		SELECT count(*) FROM payments p JOIN reservations r ON r.id = p.reservation_id
		WHERE p.status = 'captured' AND p.amount_paise <> r.total_amount`,
	"refunds owed with no job to pay them": `
		SELECT count(*) FROM payments p WHERE p.status = 'refund_pending'
		AND NOT EXISTS (SELECT 1 FROM outbox_jobs j WHERE j.dedupe_key = 'refund:' || p.provider_payment_id)`,
	"transactions left open": `
		SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND state LIKE 'idle in transaction%'`,
	"deadlocks": "SELECT deadlocks::int FROM pg_stat_database WHERE datname = current_database()",
}

// Audit fails the test if the database holds anything inconsistent.
func (a *App) Audit() {
	a.T.Helper()
	for what, sql := range audits {
		if n := a.Count(sql); n != 0 {
			a.T.Errorf("audit: %d %s", n, what)
		}
	}
}

// ForgetRedis deletes this app's keys, as if Redis had lost its data. Tests share
// the server, so FlushDB would pull the rug from under whatever else is running.
func (a *App) ForgetRedis() {
	a.T.Helper()
	ctx := context.Background()
	keys, err := a.Redis.Keys(ctx, a.Cfg.Redis.Prefix+"*").Result()
	if err == nil && len(keys) > 0 {
		err = a.Redis.Del(ctx, keys...).Err()
	}
	if err != nil {
		a.T.Fatal(err)
	}
}
