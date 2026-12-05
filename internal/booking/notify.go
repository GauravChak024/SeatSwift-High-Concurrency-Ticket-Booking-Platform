package booking

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"seatswift/internal/ist"
	"seatswift/internal/mail"
	"seatswift/internal/outbox"
	"seatswift/internal/postgres"
)

// Emails handles the jobs that write to customers. Each one reads the booking
// again when it runs, because a reminder may have been queued days ago.
type Emails struct {
	db     *postgres.DB
	sender mail.Sender
	remind time.Duration
}

func NewEmails(db *postgres.DB, sender mail.Sender, remindBefore time.Duration) *Emails {
	return &Emails{db: db, sender: sender, remind: remindBefore}
}

type emailDetails struct {
	Status      string
	Email       string
	BookingCode string
	MovieTitle  string
	Screen      string
	StartAt     time.Time
	Seats       []string
	TotalAmount int
}

func (d emailDetails) ShowTime() string { return ist.ShowTime(d.StartAt) }

func (e *Emails) load(ctx context.Context, reservationID int) (d emailDetails, found bool, err error) {
	err = e.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, `
			SELECT r.status, u.email, r.booking_code, m.title, sc.name, s.start_at,
			       (SELECT array_agg(seat_code::text ORDER BY seat_instance_id)
			        FROM reservation_seats WHERE reservation_id = r.id),
			       r.total_amount
			FROM reservations r
			JOIN users u ON u.id = r.user_id
			JOIN shows s ON s.id = r.show_id
			JOIN screens sc ON sc.id = s.screen_id
			JOIN (SELECT m.id, e.title FROM movies m JOIN external_movies e ON e.id = m.external_movie_id) m
			  ON m.id = s.movie_id
			WHERE r.id = $1`, reservationID)
		if err != nil {
			return err
		}
		d, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[emailDetails])
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return d, false, nil
	}
	return d, err == nil, err
}

func (e *Emails) send(ctx context.Context, d emailDetails, subject, template string, data any) error {
	message, err := mail.Render(d.Email, subject, template, data)
	if err != nil {
		return err
	}
	return e.sender.Send(ctx, message)
}

func (e *Emails) Confirmation(ctx context.Context, p outbox.Payload) error {
	d, found, err := e.load(ctx, p.ReservationID)
	if err != nil || !found || (d.Status != Confirmed && d.Status != CheckedIn) {
		return err
	}
	return e.send(ctx, d, "Booking Confirmed - "+d.MovieTitle, "confirmation", d)
}

func (e *Emails) Reminder(ctx context.Context, p outbox.Payload) error {
	d, found, err := e.load(ctx, p.ReservationID)
	// After an outage the show may have begun, and then a reminder only annoys.
	if err != nil || !found || d.Status != Confirmed || time.Now().After(d.StartAt) {
		return err
	}
	minutes := int(e.remind.Minutes())
	return e.send(ctx, d, fmt.Sprintf("Reminder: %s - Show starts in %d minutes", d.MovieTitle, minutes), "reminder",
		map[string]any{"Booking": d, "Minutes": minutes})
}

func (e *Emails) Refund(ctx context.Context, p outbox.Payload) error {
	d, found, err := e.load(ctx, p.ReservationID)
	if err != nil || !found {
		return err
	}
	return e.send(ctx, d, "Refund started - "+d.MovieTitle, "refund", d)
}
