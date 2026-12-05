package booking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"seatswift/internal/outbox"
)

// Payment is a successful charge, as reported by the provider itself.
type Payment struct {
	ReservationID int
	IntentID      string
	Amount        int
	Currency      string
	Raw           json.RawMessage
}

// Settlement says what happened to a payment.
type Settlement string

const (
	SettledNow      Settlement = "confirmed"
	SettledBefore   Settlement = "already_confirmed"
	RefundScheduled Settlement = "refund_scheduled"
)

// Settle applies a payment to its reservation. The browser's verify call and
// Stripe's webhook both end here, in any order and any number of times.
//
// Money is never kept for seats the customer doesn't get. If the hold has gone,
// or the amount is wrong, or the booking was already paid, the payment is
// recorded and a refund is queued in the same transaction.
func (e *Engine) Settle(ctx context.Context, p Payment) (Settlement, error) {
	var settlement Settlement
	var changes []Change

	err := e.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var (
			userID, total int
			status        string
			showStart     time.Time
			recorded      string
		)
		changes = nil

		// The first statement locks the reservation, and the rest see everything
		// that committed before that lock was granted. So the second of two
		// parallel deliveries finds the first one's payment.
		var read pgx.Batch
		read.Queue(`
			SELECT r.user_id, r.total_amount, r.status, s.start_at
			FROM reservations r JOIN shows s ON s.id = r.show_id
			WHERE r.id = $1 FOR UPDATE OF r`, p.ReservationID).
			QueryRow(func(row pgx.Row) error { return row.Scan(&userID, &total, &status, &showStart) })
		read.Queue("SELECT status FROM payments WHERE provider = 'stripe' AND provider_payment_id = $1", p.IntentID).
			QueryRow(func(row pgx.Row) error { return ignoreNoRows(row.Scan(&recorded)) })
		read.Queue(`
			SELECT show_id, id FROM seat_instances
			WHERE reservation_id = $1 AND status = 'held'
			ORDER BY id FOR UPDATE`, p.ReservationID).
			Query(func(rows pgx.Rows) (err error) {
				changes, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (c Change, err error) {
					err = row.Scan(&c.Show, &c.Seat)
					return c, err
				})
				return err
			})
		if err := tx.SendBatch(ctx, &read).Close(); errors.Is(err, pgx.ErrNoRows) {
			return errReservationNotFound()
		} else if err != nil {
			return err
		}
		for i := range changes {
			changes[i].User = userID
		}

		switch recorded {
		case "":
		case "captured":
			settlement = SettledBefore
			return nil
		default:
			settlement = RefundScheduled
			return nil
		}

		// Seats still attached means the sweeper hasn't released them, so a
		// payment that lands a moment after the deadline is still honoured.
		amountOK := p.Amount == total && p.Currency == e.cfg.Currency
		if status == Pending && len(changes) > 0 && amountOK {
			settlement = SettledNow
			return e.confirm(ctx, tx, p, showStart)
		}
		settlement = RefundScheduled
		return refund(ctx, tx, p, amountOK)
	})
	if err != nil {
		return "", err
	}

	e.jobQueued()
	e.metrics.Settlements.WithLabelValues(string(settlement)).Inc()
	switch settlement {
	case SettledNow:
		e.announce(ctx, Booked, changes)
		e.log.InfoContext(ctx, "booking confirmed", "reservationId", p.ReservationID)
	case RefundScheduled:
		e.log.WarnContext(ctx, "payment not applied, refund scheduled", "reservationId", p.ReservationID, "intent", p.IntentID)
	}
	return settlement, nil
}

func (e *Engine) confirm(ctx context.Context, tx pgx.Tx, p Payment, showStart time.Time) error {
	var write pgx.Batch
	write.Queue("UPDATE reservations SET status = 'confirmed' WHERE id = $1", p.ReservationID)
	write.Queue("UPDATE seat_instances SET status = 'booked', hold_until = NULL WHERE reservation_id = $1", p.ReservationID)
	recordPayment(&write, p, "captured")

	if err := outbox.Queue(&write, outbox.Job{
		Type:      outbox.ConfirmationEmail,
		Payload:   outbox.Payload{ReservationID: p.ReservationID},
		DedupeKey: fmt.Sprintf("confirmation:%d", p.ReservationID),
	}); err != nil {
		return err
	}
	if remindAt := showStart.Add(-e.cfg.RemindBefore); remindAt.After(time.Now()) {
		if err := outbox.Queue(&write, outbox.Job{
			Type:      outbox.ReminderEmail,
			Payload:   outbox.Payload{ReservationID: p.ReservationID},
			At:        remindAt,
			DedupeKey: fmt.Sprintf("reminder:%d", p.ReservationID),
		}); err != nil {
			return err
		}
	}
	return tx.SendBatch(ctx, &write).Close()
}

func refund(ctx context.Context, tx pgx.Tx, p Payment, amountOK bool) error {
	reason := "seats_unavailable"
	if !amountOK {
		reason = "amount_mismatch"
	}

	var write pgx.Batch
	recordPayment(&write, p, "refund_pending")
	if err := outbox.Queue(&write, outbox.Job{
		Type:        outbox.Refund,
		Payload:     outbox.Payload{ReservationID: p.ReservationID, PaymentIntentID: p.IntentID, Reason: reason},
		DedupeKey:   "refund:" + p.IntentID,
		MaxAttempts: outbox.RefundAttempts,
	}); err != nil {
		return err
	}
	return tx.SendBatch(ctx, &write).Close()
}

func recordPayment(batch *pgx.Batch, p Payment, status string) {
	batch.Queue(`
		INSERT INTO payments
			(reservation_id, provider_payment_id, amount_paise, currency, status, provider_response)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (provider, provider_payment_id) DO NOTHING`,
		p.ReservationID, p.IntentID, p.Amount, p.Currency, status, p.Raw)
}

// AttachIntent links a payment intent to a reservation that is still waiting for
// one. If the reservation ended while Stripe was being called, the intent is
// queued for cancellation instead, so nobody can pay for seats they lost.
func (e *Engine) AttachIntent(ctx context.Context, reservationID int, intentID string) (attached bool, err error) {
	err = e.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE reservations SET stripe_payment_intent_id = $2
			WHERE id = $1 AND status = 'pending'`, reservationID, intentID)
		if err != nil {
			return err
		}
		if attached = tag.RowsAffected() == 1; attached {
			return nil
		}
		var batch pgx.Batch
		if err := outbox.QueueCancelIntent(&batch, intentID); err != nil {
			return err
		}
		return tx.SendBatch(ctx, &batch).Close()
	})
	return attached, err
}
