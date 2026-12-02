package httpapi

import (
	"io"
	"net/http"

	"seatswift/internal/apperr"
)

const maxWebhookBytes = 1 << 20

func (s *Server) paymentRoutes(route router) {
	route("POST /api/payments/create-intent", s.createIntent, s.authenticate)
	route("POST /api/payments/verify", s.verifyPayment, s.authenticate)
	route("GET /api/payments/config", s.paymentConfig)
}

func (s *Server) createIntent(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct{ ReservationID recordID }](w, r)
	if err != nil {
		return err
	}
	if err := check(in.ReservationID > 0, "reservationId: must be a positive whole number"); err != nil {
		return err
	}
	checkout, err := s.payments.Start(r.Context(), principal(r).ID, int(in.ReservationID))
	if err != nil {
		return err
	}
	return ok(w, checkout)
}

func (s *Server) verifyPayment(w http.ResponseWriter, r *http.Request) error {
	in, err := decode[struct {
		PaymentIntentID string
		ReservationID   recordID
	}](w, r)
	if err != nil {
		return err
	}
	if err := firstError(
		check(in.PaymentIntentID != "" && len(in.PaymentIntentID) <= 255, "paymentIntentId: must be 1 to 255 characters"),
		check(in.ReservationID > 0, "reservationId: must be a positive whole number"),
	); err != nil {
		return err
	}
	amount, err := s.payments.Verify(r.Context(), principal(r).ID, int(in.ReservationID), in.PaymentIntentID)
	if err != nil {
		return err
	}
	return ok(w, body{
		"success": true, "message": "Payment verified and booking confirmed",
		"reservationId": in.ReservationID, "amount": float64(amount) / 100,
	})
}

func (s *Server) paymentConfig(w http.ResponseWriter, _ *http.Request) error {
	var key *string
	if k := s.cfg.Payment.StripePublishableKey; k != "" {
		key = &k
	}
	return ok(w, body{"success": true, "publishableKey": key})
}

// webhook sits outside the rate limiter: Stripe's retries are not abuse, and
// turning them away would delay someone's ticket.
func (s *Server) webhook(w http.ResponseWriter, r *http.Request) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBytes))
	if err != nil {
		return apperr.BadRequest("BAD_REQUEST", "Could not read the request body")
	}
	event, err := s.payments.ParseEvent(r.Context(), raw, r.Header.Get("Stripe-Signature"))
	if err != nil {
		return err
	}
	duplicate, err := s.payments.HandleEvent(r.Context(), event)
	if err != nil {
		return err
	}
	response := body{"received": true}
	if duplicate {
		response["duplicate"] = true
	}
	return ok(w, response)
}
