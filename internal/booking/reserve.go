package booking

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"seatswift/internal/apperr"
	"seatswift/internal/ist"
	"seatswift/internal/postgres"
)

const (
	taxPercent = 5
	// One pass to find lapsed bookings in the way and one to take the seats, plus
	// one in case another lapsed in between. Anything left after that is taken.
	reserveAttempts = 3
	codeAttempts    = 5
)

type Request struct {
	UserID  int
	ShowID  int
	SeatIDs []int
	// IdempotencyKey is optional, and scoped to the user.
	IdempotencyKey string
}

// Receipt is the answer to a reservation. It is stored with the idempotency key,
// so a retry gets the same answer again.
type Receipt struct {
	Success       bool      `json:"success"`
	ReservationID int       `json:"reservationId"`
	BookingCode   string    `json:"bookingCode"`
	Amount        int       `json:"amount"`
	SeatCount     int       `json:"seatCount"`
	ExpiresAt     time.Time `json:"expiresAt"`
	ExpiresIn     int       `json:"expiresIn"`
}

func errSeatsUnavailable() error {
	return apperr.Conflict("SEATS_UNAVAILABLE", "Some seats are no longer available. Please choose different seats.")
}

// price adds tax in whole paise, rounding half up.
func price(subtotal int) (total int) { return subtotal + (subtotal*taxPercent+50)/100 }

func (r Request) hash() string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d:%v", r.ShowID, r.SeatIDs))
	return hex.EncodeToString(sum[:])
}

// Reserve holds seats for a user: all of them, or none.
//
// It goes through two layers. Redis turns most losers away at once, and then
// Postgres decides for real with row locks and constraints. The second layer is
// enough by itself, which is why losing Redis costs speed and not correctness.
func (e *Engine) Reserve(ctx context.Context, r Request) (Receipt, error) {
	slices.Sort(r.SeatIDs)
	r.SeatIDs = slices.Compact(r.SeatIDs)

	receipt, outcome, err := e.reserve(ctx, r)
	e.metrics.Reservations.WithLabelValues(outcome).Inc()
	return receipt, err
}

func (e *Engine) reserve(ctx context.Context, r Request) (_ Receipt, outcome string, _ error) {
	// Requests with the same key share an owner, so a parallel duplicate reaches
	// Postgres and is resolved there instead of failing here.
	token := r.IdempotencyKey
	if token == "" {
		token = rand.Text()
	}
	owner := ownerOf(r.UserID, token)

	if e.holds.takenLocally(r.ShowID, r.SeatIDs, r.UserID) {
		return Receipt{}, "rejected_local", errSeatsUnavailable()
	}
	hold := e.holds.acquire(ctx, r.ShowID, r.SeatIDs, owner)
	if hold.conflict() {
		// Only the user's own hold is worth a query: it may be their retry. A
		// stranger's hold means this request lost, and it ends here.
		if hold.blockedByUser(r.UserID) {
			receipt, outcome, err := e.resolveOwnHold(ctx, r)
			if outcome != "" {
				return receipt, outcome, err
			}
		}
		if e.holds.clearStale(ctx, r.ShowID, hold.blocked, e.freeSeats) {
			hold = e.holds.acquire(ctx, r.ShowID, r.SeatIDs, owner)
		}
		if hold.conflict() {
			return Receipt{}, "rejected_redis", errSeatsUnavailable()
		}
	}

	receipt, replayed, err := e.reserveInDatabase(ctx, r)
	if err == nil && !replayed {
		changes := make([]Change, len(r.SeatIDs))
		for i, seat := range r.SeatIDs {
			changes[i] = Change{r.ShowID, seat, r.UserID}
		}
		e.announce(ctx, Held, changes)
		return receipt, "succeeded", nil
	}

	if err != nil && r.IdempotencyKey != "" {
		// A parallel duplicate loses here, and the winner's answer is visible by
		// now. If this lookup fails too, the first error is the one to report.
		if earlier, found, lookupErr := e.findReplay(ctx, r); lookupErr == nil && found {
			return earlier, "replayed", nil
		}
	}

	// Replaying an old answer may have taken holds on seats it no longer covers.
	if hold.newly > 0 {
		e.holds.release(ctx, r.ShowID, r.SeatIDs, owner)
	}

	switch {
	case replayed:
		return receipt, "replayed", nil
	case postgres.IsUniqueViolation(err, onePendingPerUser):
		return Receipt{}, "pending_exists", e.pendingConflict(ctx, r.UserID)
	case errors.Is(err, errPendingExists):
		return Receipt{}, "pending_exists", e.pendingConflict(ctx, r.UserID)
	case errors.Is(err, errSeatsUnavailable()):
		return Receipt{}, "rejected_db", err
	default:
		return Receipt{}, "failed", err
	}
}

// resolveOwnHold handles a request blocked by the same user's earlier one. An
// empty outcome means there was nothing to find.
func (e *Engine) resolveOwnHold(ctx context.Context, r Request) (Receipt, string, error) {
	if r.IdempotencyKey != "" {
		receipt, found, err := e.findReplay(ctx, r)
		if err != nil {
			return Receipt{}, "failed", err
		}
		if found {
			return receipt, "replayed", nil
		}
	}
	pending, err := e.Pending(ctx, r.UserID)
	if err != nil {
		return Receipt{}, "failed", err
	}
	if pending != nil {
		return Receipt{}, "pending_exists", pendingError(pending)
	}
	return Receipt{}, "", nil
}

var (
	errPendingExists = errors.New("user has a pending reservation")
	errKeyTaken      = errors.New("idempotency key was used by a parallel request")
)

func (e *Engine) pendingConflict(ctx context.Context, userID int) error {
	pending, err := e.Pending(ctx, userID)
	if err != nil {
		return err
	}
	return pendingError(pending)
}

func pendingError(pending *PendingSummary) error {
	return apperr.Conflict("PENDING_RESERVATION_EXISTS", "You have a pending reservation. Please complete or cancel it first.").
		With("pendingReservation", pending)
}

// reserveInDatabase clears lapsed bookings out of the way when it meets them, so
// a seat never has to wait for the sweeper to come round.
func (e *Engine) reserveInDatabase(ctx context.Context, r Request) (receipt Receipt, replayed bool, err error) {
	for range reserveAttempts {
		var lapsed []int
		err = e.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			receipt, replayed, lapsed, err = e.tryReserve(ctx, tx, r)
			return err
		})
		if err != nil || len(lapsed) == 0 {
			return receipt, replayed, err
		}
		if _, err := e.expire(ctx, lapsed, len(lapsed)); err != nil {
			return Receipt{}, false, err
		}
	}
	return Receipt{}, false, errSeatsUnavailable()
}

type lockedSeat struct {
	ID     int
	Status string
	Holder *int
	Code   string
	Price  int
	Lapsed bool
}

// tryReserve makes one attempt. If lapsed bookings are in the way it changes
// nothing and returns their IDs.
func (e *Engine) tryReserve(ctx context.Context, tx pgx.Tx, r Request) (_ Receipt, replayed bool, lapsed []int, _ error) {
	var (
		receipt      Receipt
		showFound    bool
		startAt, end time.Time
		now          time.Time
		ownPending   int
		ownLapsed    bool
		alreadyHas   int
		seats        []lockedSeat
		mismatch     error
	)

	// Every check and every lock in one round trip. The queries still run in
	// order, so the seats are locked last and for as short a time as possible.
	var batch pgx.Batch
	if r.IdempotencyKey != "" {
		queueReplayLookup(&batch, r, func(found Receipt, err error) {
			receipt, replayed, mismatch = found, err == nil, err
		})
	}
	// The lock stops a line-up change removing the show from under us.
	batch.Queue("SELECT start_at, end_at, now() FROM shows WHERE id = $1 FOR KEY SHARE", r.ShowID).
		QueryRow(func(row pgx.Row) error {
			err := row.Scan(&startAt, &end, &now)
			showFound = err == nil
			return ignoreNoRows(err)
		})
	batch.Queue("SELECT id, hold_expires_at <= now() FROM reservations WHERE user_id = $1 AND status = 'pending'", r.UserID).
		QueryRow(func(row pgx.Row) error { return ignoreNoRows(row.Scan(&ownPending, &ownLapsed)) })
	batch.Queue(`
		SELECT count(*) FROM reservations r
		JOIN reservation_seats rs ON rs.reservation_id = r.id
		WHERE r.user_id = $1 AND r.show_id = $2 AND r.status IN ('confirmed', 'checked_in')`, r.UserID, r.ShowID).
		QueryRow(func(row pgx.Row) error { return row.Scan(&alreadyHas) })
	// ORDER BY gives every transaction the same lock order, so two requests for
	// overlapping seats queue up instead of deadlocking.
	batch.Queue(`
		SELECT si.id, si.status, si.reservation_id, s.seat_code, s.price_paise,
		       si.status = 'held' AND si.hold_until <= now()
		FROM seat_instances si
		JOIN seats s ON s.id = si.seat_id
		WHERE si.show_id = $1 AND si.id = ANY($2)
		ORDER BY si.id
		FOR UPDATE OF si`, r.ShowID, r.SeatIDs).
		Query(func(rows pgx.Rows) (err error) {
			seats, err = pgx.CollectRows(rows, pgx.RowToStructByPos[lockedSeat])
			return err
		})
	if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
		return Receipt{}, false, nil, err
	}

	switch {
	case mismatch != nil && !errors.Is(mismatch, pgx.ErrNoRows):
		return Receipt{}, false, nil, mismatch
	case replayed:
		return receipt, true, nil, nil
	case !showFound:
		return Receipt{}, false, nil, apperr.NotFound("SHOW_NOT_FOUND", "Show not found")
	case !now.Before(end):
		return Receipt{}, false, nil, apperr.BadRequest("SHOW_ENDED", "Cannot book seats for a show that has ended")
	case ist.Date(startAt) > ist.Date(now.AddDate(0, 0, e.cfg.WindowDays)):
		return Receipt{}, false, nil, apperr.BadRequest("BOOKING_WINDOW_CLOSED", "Bookings are only allowed for today's shows")
	case ownLapsed:
		return Receipt{}, false, []int{ownPending}, nil
	case ownPending != 0:
		return Receipt{}, false, nil, errPendingExists
	case alreadyHas+len(r.SeatIDs) > e.cfg.MaxSeatsPerShow:
		return Receipt{}, false, nil, apperr.BadRequest("SEAT_LIMIT_EXCEEDED", fmt.Sprintf(
			"Cannot book %d seats. You already have %d seats for this show. Maximum %d seats allowed per show.",
			len(r.SeatIDs), alreadyHas, e.cfg.MaxSeatsPerShow))
	case len(seats) != len(r.SeatIDs):
		return Receipt{}, false, nil, apperr.BadRequest("SEATS_NOT_FOUND", "Some seats do not exist for this show")
	}

	subtotal := 0
	codes, prices := make([]string, len(seats)), make([]int, len(seats))
	for i, seat := range seats {
		if seat.Lapsed {
			lapsed = append(lapsed, *seat.Holder)
		} else if seat.Status != Free {
			return Receipt{}, false, nil, errSeatsUnavailable()
		}
		subtotal += seat.Price
		codes[i], prices[i] = seat.Code, seat.Price
	}
	if len(lapsed) > 0 {
		slices.Sort(lapsed)
		return Receipt{}, false, slices.Compact(lapsed), nil
	}

	receipt, err := e.insertReservation(ctx, tx, r, subtotal, codes, prices)
	return receipt, false, nil, err
}

func (e *Engine) insertReservation(ctx context.Context, tx pgx.Tx, r Request, subtotal int, codes []string, prices []int) (Receipt, error) {
	receipt := Receipt{
		Success: true, Amount: price(subtotal), SeatCount: len(r.SeatIDs), ExpiresIn: int(e.cfg.HoldTTL.Seconds()),
	}

	for range codeAttempts {
		// DO NOTHING covers only a booking code collision, which returns no row
		// and is tried again. The one-pending-per-user index still raises.
		err := tx.QueryRow(ctx, `
			WITH r AS (
				INSERT INTO reservations
					(user_id, show_id, ticket_subtotal, total_amount, booking_code, hold_expires_at)
				VALUES ($1, $2, $3, $4, $5, now() + $6)
				ON CONFLICT (booking_code) DO NOTHING
				RETURNING id, booking_code, hold_expires_at
			),
			held AS (
				UPDATE seat_instances si
				SET status = 'held', reservation_id = r.id, hold_until = r.hold_expires_at
				FROM r WHERE si.id = ANY($7::int[])
			),
			history AS (
				INSERT INTO reservation_seats (reservation_id, seat_instance_id, seat_code, price_paise)
				SELECT r.id, seat.* FROM r, unnest($7::int[], $8::text[], $9::int[]) AS seat
			)
			SELECT id, booking_code, hold_expires_at FROM r`,
			r.UserID, r.ShowID, subtotal, receipt.Amount, newCode(), e.cfg.HoldTTL,
			r.SeatIDs, codes, prices,
		).Scan(&receipt.ReservationID, &receipt.BookingCode, &receipt.ExpiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return Receipt{}, err
		}
		return receipt, e.saveReplay(ctx, tx, r, receipt)
	}
	return Receipt{}, errors.New("could not allocate a unique booking code")
}

func ignoreNoRows(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// queueReplayLookup reports the stored receipt, pgx.ErrNoRows, or a 422 if the
// key was used for something else.
func queueReplayLookup(batch *pgx.Batch, r Request, report func(Receipt, error)) {
	batch.Queue(`
		SELECT request_hash, response_body FROM idempotency_keys
		WHERE user_id = $1 AND key = $2 AND created_at > now() - interval '24 hours'`, r.UserID, r.IdempotencyKey).
		QueryRow(func(row pgx.Row) error {
			var hash string
			var receipt Receipt
			err := row.Scan(&hash, &receipt)
			if err == nil && hash != r.hash() {
				err = apperr.New(422, "IDEMPOTENCY_KEY_REUSED", "This Idempotency-Key was already used for a different request")
			}
			report(receipt, err)

			// Those two are answers. Anything else is a failure.
			if _, reused := errors.AsType[*apperr.Error](err); reused {
				return nil
			}
			return ignoreNoRows(err)
		})
}

func (e *Engine) findReplay(ctx context.Context, r Request) (receipt Receipt, found bool, err error) {
	var answer error
	err = e.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		var batch pgx.Batch
		queueReplayLookup(&batch, r, func(stored Receipt, err error) { receipt, answer = stored, err })
		return q.SendBatch(ctx, &batch).Close()
	})
	if err != nil || errors.Is(answer, pgx.ErrNoRows) {
		return Receipt{}, false, err
	}
	return receipt, answer == nil, answer
}

func (e *Engine) saveReplay(ctx context.Context, tx pgx.Tx, r Request, receipt Receipt) error {
	if r.IdempotencyKey == "" {
		return nil
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO idempotency_keys (user_id, key, request_hash, response_body) VALUES ($1, $2, $3, $4)
		ON CONFLICT (user_id, key) DO UPDATE
		SET request_hash = EXCLUDED.request_hash, response_body = EXCLUDED.response_body, created_at = now()
		WHERE idempotency_keys.created_at <= now() - interval '24 hours'`,
		r.UserID, r.IdempotencyKey, r.hash(), raw)
	if err == nil && tag.RowsAffected() == 0 {
		// A parallel twin got there first. Roll back, and its answer is returned.
		return errKeyTaken
	}
	return err
}

// freeSeats returns which of the seats Postgres would sell right now.
func (e *Engine) freeSeats(ctx context.Context, show int, seats []int) (map[int]bool, error) {
	free := map[int]bool{}
	err := e.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		rows, err := q.Query(ctx, `
			SELECT id FROM seat_instances
			WHERE show_id = $1 AND id = ANY($2)
			  AND (status = 'free' OR (status = 'held' AND hold_until <= now()))`, show, seats)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
		for _, id := range ids {
			free[id] = true
		}
		return err
	})
	return free, err
}
