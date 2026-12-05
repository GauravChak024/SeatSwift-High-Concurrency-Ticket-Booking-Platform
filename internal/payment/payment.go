// Package payment connects bookings to Stripe.
//
// The browser's report of success is only a hint. A booking is confirmed from
// what Stripe itself says, either fetched directly or delivered by a signed
// webhook. Both end in booking.Settle, so it doesn't matter which comes first.
package payment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stripe/stripe-go/v87"
	"github.com/stripe/stripe-go/v87/webhook"

	"seatswift/internal/apperr"
	"seatswift/internal/booking"
	"seatswift/internal/config"
	"seatswift/internal/metrics"
	"seatswift/internal/outbox"
	"seatswift/internal/postgres"
)

const succeeded = "succeeded"

type Service struct {
	db       *postgres.DB
	bookings *booking.Engine
	gateway  *Gateway
	metrics  *metrics.Metrics
	cfg      config.Payment
	log      *slog.Logger
}

func NewService(db *postgres.DB, bookings *booking.Engine, gateway *Gateway, m *metrics.Metrics, cfg config.Payment, log *slog.Logger) *Service {
	return &Service{db: db, bookings: bookings, gateway: gateway, metrics: m, cfg: cfg, log: log}
}

// Checkout is what Stripe's payment form needs.
type Checkout struct {
	Success         bool   `json:"success"`
	ClientSecret    string `json:"clientSecret"`
	PaymentIntentID string `json:"paymentIntentId"`
	Amount          int    `json:"amount"`
	Currency        string `json:"currency"`
}

func errNotPending(status string) error {
	return apperr.Conflict("RESERVATION_NOT_PENDING", "Reservation is not awaiting payment. Status: "+status)
}

// Start opens a payment for a held reservation. Refreshing the page reuses the
// same intent, because a second one could also be paid.
func (s *Service) Start(ctx context.Context, userID, reservationID int) (Checkout, error) {
	r, err := s.bookings.Get(ctx, userID, reservationID)
	if err != nil {
		return Checkout{}, err
	}
	if r.Status != booking.Pending {
		return Checkout{}, errNotPending(r.Status)
	}
	if !time.Now().Before(r.ExpiresAt) {
		return Checkout{}, apperr.Gone("HOLD_EXPIRED", "Your booking time expired. Please try again.")
	}

	intent, err := s.gateway.CreateIntent(ctx, IntentRequest{
		ReservationID: r.ID,
		Amount:        r.TotalAmount,
		Currency:      s.cfg.Currency,
		Description:   "Movie Booking - " + r.MovieTitle,
		// The booking code is in there because IDs start again at 1 in a new
		// database, and Stripe would replay the answer for someone else's booking.
		IdempotencyKey: fmt.Sprintf("reservation-%d-%s", r.ID, r.BookingCode),
	})
	if err != nil {
		return Checkout{}, s.providerError(ctx, err)
	}

	attached, err := s.bookings.AttachIntent(ctx, r.ID, intent.ID)
	if err != nil {
		return Checkout{}, err
	}
	if !attached {
		return Checkout{}, errNotPending("no longer pending")
	}
	return Checkout{
		Success: true, ClientSecret: intent.ClientSecret, PaymentIntentID: intent.ID,
		Amount: r.TotalAmount, Currency: strings.ToUpper(s.cfg.Currency),
	}, nil
}

// providerError keeps Stripe's details in the log. Its failures are a bad
// gateway, not a bug in this service.
func (s *Service) providerError(ctx context.Context, err error) error {
	if _, expected := errors.AsType[*apperr.Error](err); expected || ctx.Err() != nil {
		return err
	}
	s.log.ErrorContext(ctx, "payment provider error", "err", err)
	return apperr.New(http.StatusBadGateway, "PAYMENT_PROVIDER_ERROR",
		"The payment provider could not process this request. Please try again.")
}

func (s *Service) settle(ctx context.Context, i Intent) (booking.Settlement, error) {
	raw, err := json.Marshal(map[string]any{
		"id": i.ID, "amount": i.Amount, "currency": i.Currency, "status": i.Status,
	})
	if err != nil {
		return "", err
	}
	return s.bookings.Settle(ctx, booking.Payment{
		ReservationID: i.ReservationID, IntentID: i.ID, Amount: i.Amount, Currency: i.Currency, Raw: raw,
	})
}

// Verify is called by the browser after checkout. It asks Stripe directly and
// returns the amount paid, in paise.
func (s *Service) Verify(ctx context.Context, userID, reservationID int, intentID string) (amount int, err error) {
	if _, err := s.bookings.Get(ctx, userID, reservationID); err != nil {
		return 0, err
	}
	intent, err := s.gateway.GetIntent(ctx, intentID)
	if err != nil {
		return 0, s.providerError(ctx, err)
	}
	if intent.ReservationID != reservationID {
		return 0, apperr.BadRequest("PAYMENT_MISMATCH", "Payment does not match reservation")
	}
	if intent.Status != succeeded {
		return 0, apperr.New(http.StatusPaymentRequired, "PAYMENT_INCOMPLETE", "Payment not successful. Status: "+intent.Status)
	}

	settlement, err := s.settle(ctx, intent)
	if err != nil {
		return 0, err
	}
	if settlement == booking.RefundScheduled {
		return 0, apperr.Conflict("PAYMENT_REFUNDED",
			"Your seats were released before the payment completed. A full refund has been started.")
	}
	return intent.Amount, nil
}

// ParseEvent authenticates a webhook. body must be the exact bytes received,
// since the signature covers those and not their meaning.
func (s *Service) ParseEvent(ctx context.Context, body []byte, signature string) (stripe.Event, error) {
	// Fail closed. Without a secret, Stripe and a forger look the same.
	if s.cfg.WebhookSecret == "" {
		return stripe.Event{}, apperr.Unavailable("WEBHOOK_NOT_CONFIGURED", "Webhook verification is not configured")
	}
	event, err := webhook.ConstructEventWithOptions(body, signature, s.cfg.WebhookSecret, webhook.ConstructEventOptions{
		// Only fields that are stable across API versions are read below.
		IgnoreAPIVersionMismatch: true,
	})
	if err != nil {
		s.metrics.Webhooks.WithLabelValues("rejected").Inc()
		s.log.WarnContext(ctx, "rejected webhook", "err", err)
		return event, apperr.BadRequest("INVALID_SIGNATURE", "Invalid webhook signature")
	}
	return event, nil
}

// HandleEvent processes a webhook and reports whether it was seen before. The
// event is recorded last, so a crash halfway lets Stripe's retry run it again.
// Settling twice is harmless, and losing a payment isn't.
func (s *Service) HandleEvent(ctx context.Context, event stripe.Event) (duplicate bool, err error) {
	err = s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
		return q.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM processed_webhook_events WHERE event_id = $1)", event.ID).Scan(&duplicate)
	})
	if err != nil {
		return false, err
	}
	if duplicate {
		s.metrics.Webhooks.WithLabelValues("duplicate").Inc()
		return true, nil
	}

	switch event.Type {
	case stripe.EventTypePaymentIntentSucceeded:
		err = s.intentSucceeded(ctx, event)
	case stripe.EventTypeChargeRefunded:
		err = s.chargeRefunded(ctx, event)
	default:
		s.log.DebugContext(ctx, "ignored webhook", "type", event.Type)
	}
	if err != nil {
		s.metrics.Webhooks.WithLabelValues("failed").Inc()
		return false, fmt.Errorf("webhook %s: %w", event.Type, err)
	}

	if _, err := s.db.Exec(ctx, `
		INSERT INTO processed_webhook_events (event_id, type) VALUES ($1, $2)
		ON CONFLICT (event_id) DO NOTHING`, event.ID, string(event.Type)); err != nil {
		return false, err
	}
	s.metrics.Webhooks.WithLabelValues("processed").Inc()
	return false, nil
}

func (s *Service) intentSucceeded(ctx context.Context, event stripe.Event) error {
	var pi stripe.PaymentIntent
	if err := json.Unmarshal(event.Data.Raw, &pi); err != nil {
		return apperr.BadRequest("BAD_REQUEST", "Invalid payment intent")
	}
	intent := toIntent(&pi)
	if intent.ReservationID <= 0 {
		return nil // Another product on the same Stripe account.
	}

	_, err := s.settle(ctx, intent)
	if errors.Is(err, apperr.NotFound("RESERVATION_NOT_FOUND", "")) {
		// Retrying won't help, so accept the event, but make sure it is noticed.
		s.log.ErrorContext(ctx, "payment for an unknown reservation", "intent", intent.ID, "reservationId", intent.ReservationID)
		return nil
	}
	return err
}

func (s *Service) chargeRefunded(ctx context.Context, event stripe.Event) error {
	var charge struct {
		Refunded      bool   `json:"refunded"`
		PaymentIntent string `json:"payment_intent"`
	}
	if err := json.Unmarshal(event.Data.Raw, &charge); err != nil {
		return apperr.BadRequest("BAD_REQUEST", "Invalid charge")
	}
	// The same event is sent for a partial refund, which isn't the end of it.
	if !charge.Refunded || charge.PaymentIntent == "" {
		return nil
	}
	return s.markRefunded(ctx, charge.PaymentIntent, nil)
}

// markRefunded records a refund, and runs also in the same transaction.
func (s *Service) markRefunded(ctx context.Context, intentID string, also func(*pgx.Batch) error) error {
	return s.db.InTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var batch pgx.Batch
		batch.Queue("UPDATE payments SET status = 'refunded' WHERE provider = 'stripe' AND provider_payment_id = $1", intentID)
		if also != nil {
			if err := also(&batch); err != nil {
				return err
			}
		}
		return tx.SendBatch(ctx, &batch).Close()
	})
}

// RefundJob returns a payment that bought nothing, then tells the customer.
func (s *Service) RefundJob(ctx context.Context, p outbox.Payload) error {
	if err := s.gateway.Refund(ctx, p.PaymentIntentID); err != nil {
		return err
	}
	// If the process dies here the job runs again, and Stripe answers with the
	// refund it already made.
	err := s.markRefunded(ctx, p.PaymentIntentID, func(batch *pgx.Batch) error {
		return outbox.Queue(batch, outbox.Job{
			Type:      outbox.RefundEmail,
			Payload:   outbox.Payload{ReservationID: p.ReservationID},
			DedupeKey: "refund-email:" + p.PaymentIntentID,
		})
	})
	if err == nil {
		s.metrics.Refunds.Inc()
	}
	return err
}

// CancelIntentJob closes a payment nobody should complete any more.
func (s *Service) CancelIntentJob(ctx context.Context, p outbox.Payload) error {
	return s.gateway.CancelIntent(ctx, p.PaymentIntentID)
}
