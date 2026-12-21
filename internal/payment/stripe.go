package payment

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/stripe/stripe-go/v87"

	"seatswift/internal/apperr"
	"seatswift/internal/breaker"
	"seatswift/internal/config"
)

const reservationMetadata = "reservationId"

// Intent is the part of a Stripe PaymentIntent this system cares about.
type Intent struct {
	ID            string
	ClientSecret  string
	Status        string
	Amount        int
	Currency      string
	ReservationID int
}

// Gateway talks to Stripe. Every call has a deadline, and a breaker stops a
// Stripe outage from tying up requests that could be doing something useful.
type Gateway struct {
	client  *stripe.Client
	timeout time.Duration
	breaker *breaker.Breaker
	log     *slog.Logger
}

func NewGateway(cfg config.Payment, log *slog.Logger) *Gateway {
	g := &Gateway{timeout: cfg.Timeout, log: log}
	g.breaker = breaker.New(5, 10*time.Second, func(s breaker.State) {
		log.Warn("stripe breaker changed", "state", s.String())
	})
	if cfg.StripeSecretKey == "" {
		return g
	}

	backend := &stripe.BackendConfig{
		MaxNetworkRetries: stripe.Int64(int64(cfg.Retries)),
		LeveledLogger:     &stripe.LeveledLogger{Level: stripe.LevelNull},
		EnableTelemetry:   stripe.Bool(false),
	}
	if cfg.StripeBaseURL != "" {
		backend.URL = stripe.String(cfg.StripeBaseURL)
	}
	g.client = stripe.NewClient(cfg.StripeSecretKey, stripe.WithBackends(stripe.NewBackendsWithConfig(backend)))
	return g
}

// call runs one Stripe request and translates what comes back.
func (g *Gateway) call(ctx context.Context, what string, request func(context.Context) error) error {
	if g.client == nil {
		return apperr.Unavailable("PAYMENTS_NOT_CONFIGURED", "Payments are not configured")
	}
	done, ok := g.breaker.Allow()
	if !ok {
		return apperr.Unavailable("PAYMENT_PROVIDER_UNAVAILABLE", "The payment provider is not responding. Please try again shortly.")
	}
	outcome := breaker.Failure
	defer func() { done(outcome) }()

	callCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()
	err := request(callCtx)

	stripeErr, replied := errors.AsType[*stripe.Error](err)
	switch {
	case err == nil:
		outcome = breaker.Success
		return nil
	case replied && stripeErr.HTTPStatusCode > 0 && stripeErr.HTTPStatusCode < 500 && stripeErr.HTTPStatusCode != 429:
		// Stripe is up and said no.
		outcome = breaker.Success
	case ctx.Err() != nil:
		outcome = breaker.Inconclusive
		return err
	}
	return fmt.Errorf("stripe %s: %w", what, err)
}

func toIntent(pi *stripe.PaymentIntent) Intent {
	// Zero if the metadata is missing or isn't ours, which matches nothing.
	reservationID, _ := strconv.Atoi(pi.Metadata[reservationMetadata])
	return Intent{
		ID: pi.ID, ClientSecret: pi.ClientSecret, Status: string(pi.Status),
		Amount: int(pi.Amount), Currency: string(pi.Currency), ReservationID: reservationID,
	}
}

type IntentRequest struct {
	ReservationID  int
	Amount         int
	Currency       string
	Description    string
	IdempotencyKey string
}

func (g *Gateway) CreateIntent(ctx context.Context, r IntentRequest) (intent Intent, err error) {
	err = g.call(ctx, "create intent", func(ctx context.Context) error {
		params := &stripe.PaymentIntentCreateParams{
			Amount:      stripe.Int64(int64(r.Amount)),
			Currency:    stripe.String(r.Currency),
			Description: stripe.String(r.Description),
			Metadata:    map[string]string{reservationMetadata: strconv.Itoa(r.ReservationID)},
			AutomaticPaymentMethods: &stripe.PaymentIntentCreateAutomaticPaymentMethodsParams{
				Enabled: stripe.Bool(true),
			},
		}
		params.SetIdempotencyKey(r.IdempotencyKey)
		pi, err := g.client.V1PaymentIntents.Create(ctx, params)
		if err == nil {
			intent = toIntent(pi)
		}
		return err
	})
	return intent, err
}

func (g *Gateway) GetIntent(ctx context.Context, id string) (intent Intent, err error) {
	err = g.call(ctx, "get intent", func(ctx context.Context) error {
		pi, err := g.client.V1PaymentIntents.Retrieve(ctx, id, nil)
		if err == nil {
			intent = toIntent(pi)
		}
		return err
	})
	return intent, err
}

// CancelIntent succeeds if the intent is already cancelled or paid. There is
// nothing left to cancel, and a late payment is refunded when it arrives.
func (g *Gateway) CancelIntent(ctx context.Context, id string) error {
	err := g.call(ctx, "cancel intent", func(ctx context.Context) error {
		_, err := g.client.V1PaymentIntents.Cancel(ctx, id, nil)
		return err
	})
	if stripeErr, ok := errors.AsType[*stripe.Error](err); ok && stripeErr.Code == stripe.ErrorCodePaymentIntentUnexpectedState {
		return nil
	}
	return err
}

// Refund returns the full amount. The idempotency key makes Stripe answer a
// retry with the original refund instead of paying out twice.
func (g *Gateway) Refund(ctx context.Context, intentID string) error {
	err := g.call(ctx, "refund", func(ctx context.Context) error {
		params := &stripe.RefundCreateParams{PaymentIntent: stripe.String(intentID)}
		params.SetIdempotencyKey("refund-" + intentID)
		_, err := g.client.V1Refunds.Create(ctx, params)
		return err
	})
	// Stripe only remembers idempotency keys for a day or so. After that, this is
	// how it says the refund already happened.
	if stripeErr, ok := errors.AsType[*stripe.Error](err); ok && stripeErr.Code == stripe.ErrorCodeChargeAlreadyRefunded {
		return nil
	}
	return err
}

// Health says whether recent calls worked: up, down, or off without a key.
func (g *Gateway) Health() string {
	switch {
	case g.client == nil:
		return "off"
	case g.breaker.State() == breaker.Open:
		return "down"
	}
	return "up"
}
