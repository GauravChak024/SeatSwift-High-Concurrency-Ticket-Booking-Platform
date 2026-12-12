// Package booking owns the life of a seat: free, held, booked, checked in, and
// back to free when a hold is cancelled or lapses.
//
// Lock order, which is what keeps these paths free of deadlocks:
//
//   - Seats are always locked in ID order.
//   - Cancelling, expiring and confirming lock the reservation, then its seats.
//   - Reserving locks only the seats it was asked for. A lapsed booking in its
//     way is released in a transaction of its own, because that booking may own
//     other seats, and taking those while holding these would break ID order.
//
// Redis is updated only after Postgres has committed.
package booking

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"seatswift/internal/apperr"
	"seatswift/internal/config"
	"seatswift/internal/metrics"
	"seatswift/internal/postgres"
	"seatswift/internal/realtime"
	"seatswift/internal/redisx"
	"seatswift/internal/seatmap"
)

// Seat and reservation states, as stored.
const (
	Free      = "free"
	Held      = "held"
	Booked    = "booked"
	CheckedIn = "checked_in"

	Pending   = "pending"
	Confirmed = "confirmed"
	Cancelled = "cancelled"
	Expired   = "expired"
)

const onePendingPerUser = "reservations_one_pending_per_user"

type Engine struct {
	db      *postgres.DB
	redis   *redisx.Client
	seats   *seatmap.Store
	hub     *realtime.Hub
	holds   *holds
	metrics *metrics.Metrics
	cfg     config.Booking
	log     *slog.Logger
	// jobQueued nudges a worker in this process, so an email doesn't wait for
	// the next poll.
	jobQueued func()
}

// OnJobQueued sets a function to call after a commit that queued work.
func (e *Engine) OnJobQueued(f func()) { e.jobQueued = f }

func NewEngine(db *postgres.DB, client *redisx.Client, seats *seatmap.Store, hub *realtime.Hub, m *metrics.Metrics, cfg config.Booking, log *slog.Logger) *Engine {
	e := &Engine{
		db: db, redis: client, seats: seats, hub: hub, metrics: m, cfg: cfg, log: log,
		holds:     newHolds(client, m, cfg),
		jobQueued: func() {},
	}
	// Seats can be released by another instance, or by the sweeper.
	hub.OnFree(e.holds.forget)
	return e
}

// Change is one seat that moved to a new state. User is who held it.
type Change struct {
	Show, Seat, User int
}

// announce tells everyone about a commit: holds, then cached seat maps, then
// browsers, who may fetch the map the moment they hear. It is one pipeline, so
// the cost is a single round trip however many seats moved.
//
// It is detached from the request. The commit has happened, and a browser that
// disconnects at this point shouldn't leave everyone else with an old map.
func (e *Engine) announce(ctx context.Context, status string, changes []Change) {
	if len(changes) == 0 {
		return
	}
	if status == Free {
		// Not left to the broadcast, which takes a moment to come back round.
		for _, c := range changes {
			e.holds.forget(c.Show, c.Seat)
		}
	}
	byShow := map[int][]Change{}
	news := map[int][]realtime.SeatChange{}
	for _, c := range changes {
		byShow[c.Show] = append(byShow[c.Show], c)
		news[c.Show] = append(news[c.Show], realtime.SeatChange{ID: c.Seat, Status: status})
	}

	told := e.redis.Try(context.WithoutCancel(ctx), "announce seat changes", func(ctx context.Context, rdb *redis.Client) error {
		_, err := rdb.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for show, seats := range byShow {
				switch status {
				case Booked:
					for _, c := range seats {
						e.holds.markBookedIn(ctx, pipe, c)
					}
				case Free:
					e.holds.releaseIn(ctx, pipe, show, seats)
				}
				e.seats.InvalidateIn(ctx, pipe, show)
				e.hub.PublishIn(ctx, pipe, show, news[show])
			}
			return nil
		})
		return err
	})
	if !told {
		for show, seats := range news {
			e.hub.DeliverLocally(show, seats)
		}
	}
}

type Reservation struct {
	ID              int       `json:"id"`
	UserID          int       `json:"user_id"`
	ShowID          int       `json:"show_id"`
	Status          string    `json:"status"`
	TicketSubtotal  int       `json:"ticket_subtotal"`
	TotalAmount     int       `json:"total_amount"`
	BookingCode     string    `json:"booking_code"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	PaymentIntentID *string   `json:"stripe_payment_intent_id"`
	ExpiresAt       time.Time `json:"expires_at"`
	StartAt         time.Time `json:"start_at"`
	ScreenID        int       `json:"screen_id"`
	ScreenName      string    `json:"screen_name"`
	MovieTitle      string    `json:"movie_title"`
	// Read from reservation_seats, so cancelled and expired bookings still show
	// which seats they covered.
	SeatIDs    []int    `json:"seat_ids"`
	SeatLabels []string `json:"seat_labels"`
}

func errReservationNotFound() error {
	return apperr.NotFound("RESERVATION_NOT_FOUND", "Reservation not found")
}

// Get returns a reservation if it belongs to the user. Someone else's looks the
// same as one that doesn't exist, so IDs, which count up, can't be probed.
func (e *Engine) Get(ctx context.Context, userID, reservationID int) (Reservation, error) {
	var r Reservation
	err := e.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, `
			SELECT r.id, r.user_id, r.show_id, r.status, r.ticket_subtotal, r.total_amount,
			       r.booking_code, r.created_at, r.updated_at, r.stripe_payment_intent_id,
			       r.hold_expires_at, sh.start_at, sh.screen_id, sc.name, e.title,
			       array_agg(rs.seat_instance_id ORDER BY rs.seat_instance_id),
			       array_agg(rs.seat_code::text ORDER BY rs.seat_instance_id)
			FROM reservations r
			JOIN reservation_seats rs ON rs.reservation_id = r.id
			JOIN shows sh ON sh.id = r.show_id
			JOIN screens sc ON sc.id = sh.screen_id
			JOIN movies m ON m.id = sh.movie_id
			JOIN external_movies e ON e.id = m.external_movie_id
			WHERE r.id = $1
			GROUP BY r.id, sh.id, sc.id, e.id`, reservationID)
		if err != nil {
			return err
		}
		r, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Reservation])
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return r, errReservationNotFound()
	}
	if err != nil {
		return r, err
	}
	if r.UserID != userID {
		return Reservation{}, errReservationNotFound()
	}
	return r, nil
}

// PendingSummary is what the UI needs to offer "resume or cancel".
type PendingSummary struct {
	ID              int       `json:"id"`
	ShowID          int       `json:"show_id"`
	TotalAmount     int       `json:"total_amount"`
	TicketSubtotal  int       `json:"ticket_subtotal"`
	CreatedAt       time.Time `json:"created_at"`
	ExpiresAt       time.Time `json:"expires_at"`
	StartAt         time.Time `json:"start_at"`
	ScreenName      string    `json:"screen_name"`
	MovieTitle      string    `json:"movie_title"`
	PosterURL       *string   `json:"poster_url"`
	SeatInstanceIDs []int     `json:"seat_instance_ids"`
	SeatCodes       []string  `json:"seat_codes"`
}

// Pending returns the user's unfinished checkout, or nil.
func (e *Engine) Pending(ctx context.Context, userID int) (*PendingSummary, error) {
	var p *PendingSummary
	err := e.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, `
			SELECT r.id, r.show_id, r.total_amount, r.ticket_subtotal, r.created_at,
			       r.hold_expires_at, s.start_at, sc.name, e.title, e.poster_url,
			       array_agg(rs.seat_instance_id ORDER BY rs.seat_instance_id),
			       array_agg(rs.seat_code::text ORDER BY rs.seat_instance_id)
			FROM reservations r
			JOIN shows s ON s.id = r.show_id
			JOIN movies m ON m.id = s.movie_id
			JOIN external_movies e ON e.id = m.external_movie_id
			JOIN screens sc ON sc.id = s.screen_id
			JOIN reservation_seats rs ON rs.reservation_id = r.id
			WHERE r.user_id = $1 AND r.status = 'pending' AND r.hold_expires_at > now()
			GROUP BY r.id, s.id, sc.id, e.id`, userID)
		if err != nil {
			return err
		}
		p, err = pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByPos[PendingSummary])
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// HistoryItem is one line of "my bookings".
type HistoryItem struct {
	ReservationID int       `json:"reservationId"`
	BookingCode   string    `json:"bookingCode"`
	Status        string    `json:"status"`
	MovieTitle    string    `json:"movieTitle"`
	PosterURL     *string   `json:"posterUrl"`
	ShowTime      time.Time `json:"showTime"`
	ScreenName    string    `json:"screenName"`
	Seats         []string  `json:"seats"`
	TotalAmount   int       `json:"totalAmount"`
	BookingDate   time.Time `json:"bookingDate"`
	PaymentID     *string   `json:"paymentId"`
	PaymentStatus *string   `json:"paymentStatus"`
}

func (e *Engine) History(ctx context.Context, userID int) (items []HistoryItem, err error) {
	err = e.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, `
			SELECT r.id, r.booking_code, r.status, e.title, e.poster_url, s.start_at, sc.name,
			       seats.labels, r.total_amount, r.created_at, pay.provider_payment_id, pay.status
			FROM reservations r
			JOIN shows s ON s.id = r.show_id
			JOIN screens sc ON sc.id = s.screen_id
			JOIN movies m ON m.id = s.movie_id
			JOIN external_movies e ON e.id = m.external_movie_id
			CROSS JOIN LATERAL (
				SELECT array_agg(rs.seat_code::text ORDER BY rs.seat_instance_id) AS labels
				FROM reservation_seats rs WHERE rs.reservation_id = r.id
			) seats
			LEFT JOIN LATERAL (
				SELECT p.provider_payment_id, p.status
				FROM payments p WHERE p.reservation_id = r.id
				ORDER BY p.id DESC LIMIT 1
			) pay ON true
			WHERE r.user_id = $1
			ORDER BY r.created_at DESC
			LIMIT 50`, userID)
		if err != nil {
			return err
		}
		items, err = pgx.CollectRows(rows, pgx.RowToStructByPos[HistoryItem])
		return err
	})
	if items == nil {
		items = []HistoryItem{}
	}
	return items, err
}
