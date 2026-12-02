// Package outbox queues side effects in Postgres. A job is written in the same
// transaction as the change that caused it, so either both exist or neither
// does. Delivery is at least once, so handlers have to be idempotent.
package outbox

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Job types.
const (
	ConfirmationEmail = "booking.confirmation_email"
	ReminderEmail     = "booking.reminder_email"
	RefundEmail       = "booking.refund_email"
	Refund            = "payment.refund"
	CancelIntent      = "payment.cancel_intent"
)

type Job struct {
	Type    string
	Payload Payload
	// At delays the job. The zero time means now.
	At time.Time
	// DedupeKey makes queueing the same logical job twice a no-op.
	DedupeKey string
}

// Payload covers every job type. Jobs carry IDs rather than data, and handlers
// read the current state when they run.
type Payload struct {
	ReservationID   int    `json:"reservationId,omitempty"`
	PaymentIntentID string `json:"paymentIntentId,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// Queue adds the job to a batch that the caller sends inside its transaction.
func Queue(batch *pgx.Batch, j Job) error {
	payload, err := json.Marshal(j.Payload)
	if err != nil {
		return fmt.Errorf("encode %s job: %w", j.Type, err)
	}
	var at *time.Time
	if !j.At.IsZero() {
		at = &j.At
	}
	batch.Queue(`
		INSERT INTO outbox_jobs (type, payload, available_at, dedupe_key)
		VALUES ($1, $2, COALESCE($3, now()), $4)
		ON CONFLICT (dedupe_key) DO NOTHING`, j.Type, payload, at, j.DedupeKey)
	return nil
}

// QueueCancelIntent closes a payment that should no longer be possible.
func QueueCancelIntent(batch *pgx.Batch, intentID string) error {
	return Queue(batch, Job{
		Type:      CancelIntent,
		Payload:   Payload{PaymentIntentID: intentID},
		DedupeKey: "cancel-intent:" + intentID,
	})
}
