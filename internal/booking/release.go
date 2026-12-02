package booking

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"seatswift/internal/apperr"
	"seatswift/internal/outbox"
)

// release frees the seats of pending reservations the caller has locked, and
// closes any payment left open for them.
func release(ctx context.Context, tx pgx.Tx, reservationIDs []int, intents []string, status string) (changes []Change, err error) {
	if len(reservationIDs) == 0 {
		return nil, nil
	}

	var batch pgx.Batch
	batch.Queue("UPDATE reservations SET status = $2 WHERE id = ANY($1) AND status = 'pending'", reservationIDs, status)
	// An UPDATE takes rows in whatever order it finds them, so lock them first.
	batch.Queue("SELECT id FROM seat_instances WHERE reservation_id = ANY($1) ORDER BY id FOR UPDATE", reservationIDs)
	batch.Queue(`
		UPDATE seat_instances si
		SET status = 'free', reservation_id = NULL, hold_until = NULL
		FROM reservations r
		WHERE r.id = si.reservation_id AND r.id = ANY($1)
		RETURNING si.show_id, si.id, r.user_id`, reservationIDs).
		Query(func(rows pgx.Rows) error {
			changes, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Change])
			return err
		})
	for _, intent := range intents {
		if err := outbox.QueueCancelIntent(&batch, intent); err != nil {
			return nil, err
		}
	}
	// The callback above fills changes while the batch closes, so this can't be
	// one return statement: Go doesn't say which of the two is evaluated first.
	if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
		return nil, err
	}
	return changes, nil
}

// Cancel releases an unpaid reservation. Paid ones can't be cancelled here.
func (e *Engine) Cancel(ctx context.Context, userID, reservationID int) error {
	var changes []Change
	err := e.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var owner int
		var status string
		var intent *string
		err := tx.QueryRow(ctx, `
			SELECT user_id, status, stripe_payment_intent_id
			FROM reservations WHERE id = $1 FOR UPDATE`, reservationID).Scan(&owner, &status, &intent)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return errReservationNotFound()
		case err != nil:
			return err
		case owner != userID:
			return errReservationNotFound()
		case status != Pending:
			return apperr.Conflict("RESERVATION_NOT_CANCELLABLE",
				fmt.Sprintf("Only pending reservations can be cancelled. This one is %s.", status))
		}
		var intents []string
		if intent != nil {
			intents = append(intents, *intent)
		}
		changes, err = release(ctx, tx, []int{reservationID}, intents, Cancelled)
		return err
	})
	if err != nil {
		return err
	}
	e.announce(ctx, Free, changes)
	return nil
}

// ExpireResult is what one sweep did.
type ExpireResult struct {
	Expired       int `json:"expired"`
	SeatsReleased int `json:"seatsReleased"`
}

// ExpireLapsed releases up to limit checkouts whose time ran out, oldest first.
func (e *Engine) ExpireLapsed(ctx context.Context, limit int) (ExpireResult, error) {
	return e.expire(ctx, nil, limit)
}

// expire releases the given lapsed reservations, or any if ids is nil. SKIP
// LOCKED lets several sweepers share the work, and steps around a reservation
// that is being paid for at this moment.
func (e *Engine) expire(ctx context.Context, ids []int, limit int) (ExpireResult, error) {
	var lapsed []int
	var changes []Change
	err := e.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, stripe_payment_intent_id FROM reservations
			WHERE status = 'pending' AND hold_expires_at <= now()
			  AND ($1::int[] IS NULL OR id = ANY($1))
			ORDER BY hold_expires_at, id
			LIMIT $2
			FOR UPDATE SKIP LOCKED`, ids, limit)
		if err != nil {
			return err
		}
		var id int
		var intent *string
		var intents []string
		lapsed = nil
		if _, err := pgx.ForEachRow(rows, []any{&id, &intent}, func() error {
			lapsed = append(lapsed, id)
			if intent != nil {
				intents = append(intents, *intent)
			}
			return nil
		}); err != nil {
			return err
		}
		changes, err = release(ctx, tx, lapsed, intents, Expired)
		return err
	})
	if err != nil {
		return ExpireResult{}, fmt.Errorf("expire reservations: %w", err)
	}
	e.announce(ctx, Free, changes)
	e.metrics.SeatsReleased.Add(float64(len(changes)))
	return ExpireResult{Expired: len(lapsed), SeatsReleased: len(changes)}, nil
}
