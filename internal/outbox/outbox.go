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

// Types lists every job type.
var Types = []string{ConfirmationEmail, ReminderEmail, RefundEmail, Refund, CancelIntent}

const (
	// With the backoff in processor.go these keep trying for about 35 minutes and
	// 3 hours. Refunds get the long one: an outage at Stripe mustn't strand money.
	defaultAttempts = 12
	RefundAttempts  = 24
)

type Job struct {
	Type    string
	Payload Payload
	// At delays the job. The zero time means now.
	At time.Time
	// MaxAttempts is how often to try before giving up. Zero means the default.
	MaxAttempts int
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
	if j.MaxAttempts == 0 {
		j.MaxAttempts = defaultAttempts
	}
	batch.Queue(`
		INSERT INTO outbox_jobs (type, payload, available_at, dedupe_key, max_attempts)
		VALUES ($1, $2, COALESCE($3, now()), $4, $5)
		ON CONFLICT (dedupe_key) DO NOTHING`, j.Type, payload, at, j.DedupeKey, j.MaxAttempts)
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
