package booking

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"seatswift/internal/apperr"
	"seatswift/internal/postgres"
)

const (
	badCode     = "Invalid booking code format. Must be 6 alphanumeric characters."
	unknownCode = "Booking not found. Please check the code and try again."
)

// Entry is the gate's answer. If Allow is false, Reason says why in words an
// operator can read out.
type Entry struct {
	Allow   bool
	Reason  string
	Details *EntryDetails
}

type EntryDetails struct {
	BookingID        int       `json:"bookingId"`
	MovieTitle       string    `json:"movieTitle"`
	ScreenName       string    `json:"screenName"`
	ShowTime         time.Time `json:"showTime"`
	UserName         string    `json:"userName"`
	UserEmail        string    `json:"userEmail"`
	CheckedInSeats   []string  `json:"checkedInSeats"`
	AlreadyCheckedIn []string  `json:"alreadyCheckedIn"`
	RemainingSeats   []string  `json:"remainingSeats"`
	FullyCheckedIn   bool      `json:"fullyCheckedIn"`
	TotalSeats       int       `json:"totalSeats"`
}

func denied(format string, args ...any) Entry { return Entry{Reason: fmt.Sprintf(format, args...)} }

// CheckIn admits a booking, or only some of its seats if any are named. A group
// can arrive in parts. Two gates scanning one code at the same moment queue on
// the reservation's row lock, and the second sees the seats already used.
func (e *Engine) CheckIn(ctx context.Context, rawCode string, only []int) (Entry, error) {
	code, valid := ParseCode(rawCode)
	if !valid {
		return denied(badCode), nil
	}

	var entry Entry
	var changes []Change
	err := e.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var (
			d                         EntryDetails
			userID, show              int
			status                    string
			opensAt, endsAt, checkNow time.Time
		)
		err := tx.QueryRow(ctx, `
			SELECT r.id, r.user_id, r.status, s.id, s.start_at, s.start_at - $2::interval, s.end_at, now(),
			       sc.name, e.title, u.name, u.email
			FROM reservations r
			JOIN shows s ON s.id = r.show_id
			JOIN screens sc ON sc.id = s.screen_id
			JOIN movies m ON m.id = s.movie_id
			JOIN external_movies e ON e.id = m.external_movie_id
			JOIN users u ON u.id = r.user_id
			WHERE r.booking_code = $1
			FOR UPDATE OF r`, code, e.cfg.CheckInWindow).Scan(
			&d.BookingID, &userID, &status, &show, &d.ShowTime, &opensAt, &endsAt, &checkNow,
			&d.ScreenName, &d.MovieTitle, &d.UserName, &d.UserEmail)

		switch {
		case errors.Is(err, pgx.ErrNoRows):
			entry = denied(unknownCode)
			return nil
		case err != nil:
			return err
		case status == CheckedIn:
			entry = denied("Booking already fully checked in")
			return nil
		case status != Confirmed:
			entry = denied("Booking status is '%s'. Only confirmed bookings can be checked in.", status)
			return nil
		case checkNow.Before(opensAt):
			wait := int(math.Ceil(opensAt.Sub(checkNow).Minutes()))
			entry = denied("Check-in window opens %d minutes before show start. Please come back in %d minutes.",
				int(e.cfg.CheckInWindow.Minutes()), wait)
			return nil
		case checkNow.After(endsAt):
			entry = denied("Show has ended. Check-in not allowed.")
			return nil
		}

		rows, err := tx.Query(ctx, `
			SELECT si.id, si.status, s.seat_code
			FROM seat_instances si JOIN seats s ON s.id = si.seat_id
			WHERE si.reservation_id = $1
			ORDER BY si.id FOR UPDATE OF si`, d.BookingID)
		if err != nil {
			return err
		}
		var id int
		var seatStatus, label string
		var admit []int
		d.CheckedInSeats, d.AlreadyCheckedIn, d.RemainingSeats = []string{}, []string{}, []string{}
		if _, err := pgx.ForEachRow(rows, []any{&id, &seatStatus, &label}, func() error {
			d.TotalSeats++
			switch {
			case seatStatus == CheckedIn:
				d.AlreadyCheckedIn = append(d.AlreadyCheckedIn, label)
			case len(only) == 0 || slices.Contains(only, id):
				d.CheckedInSeats = append(d.CheckedInSeats, label)
				admit = append(admit, id)
				changes = append(changes, Change{show, id, userID})
			default:
				d.RemainingSeats = append(d.RemainingSeats, label)
			}
			return nil
		}); err != nil {
			return err
		}
		if len(admit) == 0 {
			entry = denied("None of the selected seats are available for check-in")
			return nil
		}

		d.FullyCheckedIn = len(d.RemainingSeats) == 0
		var write pgx.Batch
		write.Queue("UPDATE seat_instances SET status = 'checked_in' WHERE id = ANY($1)", admit)
		if d.FullyCheckedIn {
			write.Queue("UPDATE reservations SET status = 'checked_in' WHERE id = $1", d.BookingID)
		}
		if err := tx.SendBatch(ctx, &write).Close(); err != nil {
			return err
		}
		entry = Entry{Allow: true, Details: &d}
		return nil
	})
	if err != nil {
		return Entry{}, err
	}
	e.announce(ctx, CheckedIn, changes)
	return entry, nil
}

// GateView is a booking as the operator's screen shows it before check-in.
type GateView struct {
	ID          int        `json:"id"`
	BookingCode string     `json:"booking_code"`
	Status      string     `json:"status"`
	TotalAmount int        `json:"total_amount"`
	StartAt     time.Time  `json:"start_at"`
	EndAt       time.Time  `json:"end_at"`
	ScreenName  string     `json:"screen_name"`
	MovieTitle  string     `json:"movie_title"`
	UserName    string     `json:"user_name"`
	UserEmail   string     `json:"user_email"`
	Seats       []GateSeat `json:"seats"`
}

type GateSeat struct {
	ID       int    `json:"id"`
	SeatCode string `json:"seat_code"`
	Status   string `json:"status"`
}

func (e *Engine) Preview(ctx context.Context, rawCode string) (GateView, error) {
	var v GateView
	code, valid := ParseCode(rawCode)
	if !valid {
		return v, apperr.NotFound("BOOKING_NOT_FOUND", badCode)
	}
	err := e.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, `
			SELECT r.id, r.booking_code, r.status, r.total_amount, s.start_at, s.end_at,
			       sc.name, e.title, u.name, u.email,
			       (SELECT json_agg(json_build_object('id', rs.seat_instance_id, 'seat_code', rs.seat_code, 'status', si.status)
			                        ORDER BY rs.seat_instance_id)
			        FROM reservation_seats rs JOIN seat_instances si ON si.id = rs.seat_instance_id
			        WHERE rs.reservation_id = r.id)
			FROM reservations r
			JOIN shows s ON s.id = r.show_id
			JOIN screens sc ON sc.id = s.screen_id
			JOIN movies m ON m.id = s.movie_id
			JOIN external_movies e ON e.id = m.external_movie_id
			JOIN users u ON u.id = r.user_id
			WHERE r.booking_code = $1`, code)
		if err != nil {
			return err
		}
		v, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[GateView])
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return v, apperr.NotFound("BOOKING_NOT_FOUND", unknownCode)
	}
	return v, err
}
