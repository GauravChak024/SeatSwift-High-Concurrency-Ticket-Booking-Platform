package catalog

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"seatswift/internal/ist"
	"seatswift/internal/postgres"
)

// GenerateShows fills in the next days of the schedule: four 4-hour slots a day,
// with the first five movies and the last five alternating on the five screens.
// It only ever adds what is missing, so it can run daily without touching
// anything already on sale.
//
// Each day is its own statement. All fourteen at once is 84,000 seat rows, long
// enough to run into the query deadline on a slow disk.
func (s *Service) GenerateShows(ctx context.Context, days int) (created int, err error) {
	for day := range days {
		n, err := s.generateDay(ctx, day)
		if err != nil {
			return created, fmt.Errorf("generate shows for day %d: %w", day, err)
		}
		created += n
	}
	return created, nil
}

func (s *Service) generateDay(ctx context.Context, offset int) (created int, err error) {
	err = s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		// AT TIME ZONE turns a wall clock time into an instant, so 08:00 means
		// 08:00 in the cinema whatever zone the servers run in.
		return q.QueryRow(ctx, `
			WITH local_today AS (
				SELECT (now() AT TIME ZONE $1)::date AS day
			),
			numbered_screens AS (
				SELECT id, row_number() OVER (ORDER BY id) AS number FROM screens
			),
			candidates AS (
				SELECT m.id AS movie_id, sc.id AS screen_id,
				       ((t.day + $2::int)::timestamp + slot.start_time) AT TIME ZONE $1 AS start_at
				FROM local_today t
				CROSS JOIN (VALUES
					('08:00'::time, 1, 5),
					('12:00'::time, 6, 10),
					('16:00'::time, 1, 5),
					('20:00'::time, 6, 10)
				) AS slot(start_time, first_position, last_position)
				JOIN movies m
				  ON m.is_active AND m.position BETWEEN slot.first_position AND slot.last_position
				JOIN numbered_screens sc ON sc.number = ((m.position - 1) % 5) + 1
			),
			new_shows AS (
				INSERT INTO shows (movie_id, screen_id, start_at, end_at)
				SELECT movie_id, screen_id, start_at, start_at + interval '4 hours' FROM candidates
				ON CONFLICT (screen_id, start_at) DO NOTHING
				RETURNING id, screen_id
			),
			new_seats AS (
				INSERT INTO seat_instances (show_id, seat_id)
				SELECT n.id, s.id FROM new_shows n JOIN seats s ON s.screen_id = n.screen_id
				ORDER BY n.id, s.id
			)
			SELECT count(*) FROM new_shows`, ist.Name, offset).Scan(&created)
	})
	return created, err
}

// ExtendSchedule rolls the current line-up forward. It needs no TMDb key, so the
// site keeps selling even if a sync never succeeds again.
func (s *Service) ExtendSchedule(ctx context.Context) (int, error) {
	if _, err := s.db.Exec(ctx, `
		UPDATE movies SET end_date = (now() AT TIME ZONE $1)::date + $2::int
		WHERE is_active`, ist.Name, ScheduleDays); err != nil {
		return 0, err
	}
	return s.GenerateShows(ctx, ScheduleDays)
}

// replaceLineUp retires the current movies and activates the new ones. Rows are
// never deleted, because bookings and payments hang off them.
func replaceLineUp(ctx context.Context, tx pgx.Tx, externalIDs []int) error {
	if _, err := tx.Exec(ctx, "UPDATE movies SET is_active = false WHERE is_active"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO movies (external_movie_id, position, start_date, end_date)
		SELECT id, position, today.day, today.day + $2::int
		FROM unnest($1::int[]) WITH ORDINALITY AS line_up(id, position),
		     (SELECT (now() AT TIME ZONE $3)::date AS day) today`,
		externalIDs, ScheduleDays, ist.Name); err != nil {
		return err
	}
	return removeUnbookedShows(ctx, tx)
}

// removeUnbookedShows drops upcoming shows of retired movies. A show with any
// reservation stays: it is someone's purchase.
func removeUnbookedShows(ctx context.Context, tx pgx.Tx) error {
	const unbooked = "NOT EXISTS (SELECT 1 FROM reservations r WHERE r.show_id = s.id)"

	rows, err := tx.Query(ctx, `
		SELECT s.id FROM shows s JOIN movies m ON m.id = s.movie_id
		WHERE NOT m.is_active AND s.start_at > now() AND `+unbooked+`
		ORDER BY s.id FOR UPDATE OF s`)
	if err != nil {
		return err
	}
	candidates, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return err
	}

	// Taking the lock waited for reservations in progress. They have committed
	// now, so look again. New ones can't start: they need a lock on the show.
	rows, err = tx.Query(ctx, "SELECT s.id FROM shows s WHERE s.id = ANY($1) AND "+unbooked, candidates)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil || len(ids) == 0 {
		return err
	}

	if _, err := tx.Exec(ctx, "DELETE FROM seat_instances WHERE show_id = ANY($1)", ids); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "DELETE FROM shows WHERE id = ANY($1)", ids)
	return err
}
