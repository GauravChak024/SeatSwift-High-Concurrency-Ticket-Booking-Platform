package testkit

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v87/webhook"
)

// Stripe is a small imitation of Stripe's HTTP API. The app under test uses the
// real SDK against it, so request encoding, retries and error parsing are all
// covered, not just a mocked interface.
type Stripe struct {
	URL string

	mu        sync.Mutex
	intents   map[string]*fakeIntent
	replies   map[string]string // Idempotency key to intent ID.
	refunds   map[string]int    // Intent ID to number of distinct refunds.
	cancelled []string
	down      bool
	calls     int
}

type fakeIntent struct {
	ID           string            `json:"id"`
	Object       string            `json:"object"`
	ClientSecret string            `json:"client_secret"`
	Status       string            `json:"status"`
	Amount       int               `json:"amount"`
	Currency     string            `json:"currency"`
	Metadata     map[string]string `json:"metadata"`
}

func NewStripe(t testing.TB) *Stripe {
	s := &Stripe{intents: map[string]*fakeIntent{}, replies: map[string]string{}, refunds: map[string]int{}}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/payment_intents", func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		if id, seen := s.replies[key]; seen {
			reply(w, 200, s.intents[id])
			return
		}
		amount, _ := strconv.Atoi(r.FormValue("amount"))
		intent := &fakeIntent{
			ID: "pi_" + token(), Object: "payment_intent", ClientSecret: "secret_" + token(),
			Status: "requires_payment_method", Amount: amount, Currency: r.FormValue("currency"),
			Metadata: map[string]string{"reservationId": r.FormValue("metadata[reservationId]")},
		}
		s.intents[intent.ID] = intent
		s.replies[key] = intent.ID
		reply(w, 200, intent)
	})
	mux.HandleFunc("GET /v1/payment_intents/{id}", func(w http.ResponseWriter, r *http.Request) {
		if intent := s.intents[r.PathValue("id")]; intent != nil {
			reply(w, 200, intent)
			return
		}
		fail(w, 404, "resource_missing")
	})
	mux.HandleFunc("POST /v1/payment_intents/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		intent := s.intents[r.PathValue("id")]
		if intent == nil {
			fail(w, 404, "resource_missing")
			return
		}
		if intent.Status == "succeeded" || intent.Status == "canceled" {
			fail(w, 400, "payment_intent_unexpected_state")
			return
		}
		intent.Status = "canceled"
		s.cancelled = append(s.cancelled, intent.ID)
		reply(w, 200, intent)
	})
	mux.HandleFunc("POST /v1/refunds", func(w http.ResponseWriter, r *http.Request) {
		if key := r.Header.Get("Idempotency-Key"); s.replies[key] == "" {
			s.replies[key] = "refunded"
			s.refunds[r.FormValue("payment_intent")]++
		}
		reply(w, 200, Map{"id": "re_" + token(), "object": "refund", "status": "succeeded"})
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls++
		if s.down {
			fail(w, 500, "api_error")
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	s.URL = server.URL
	return s
}

func token() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func reply(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, code string) {
	reply(w, status, Map{"error": Map{"type": "invalid_request_error", "code": code, "message": "internal detail " + code}})
}

// Pay marks an intent as paid, as a customer completing the form would.
func (s *Stripe) Pay(intentID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.intents[intentID].Status = "succeeded"
}

func (s *Stripe) SetDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

// Refunds returns how many separate refunds an intent has had.
func (s *Stripe) Refunds(intentID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refunds[intentID]
}

func (s *Stripe) Cancelled() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cancelled...)
}

func (s *Stripe) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// Charge is a payment Stripe reports as successful. Zero fields get defaults.
type Charge struct {
	EventID  string
	IntentID string
	Amount   int
	Currency string
}

// PaidEvent builds a payment_intent.succeeded event.
func PaidEvent(reservationID int, c Charge) Map {
	if c.EventID == "" {
		c.EventID = "evt_" + token()
	}
	if c.IntentID == "" {
		c.IntentID = "pi_" + token()
	}
	if c.Currency == "" {
		c.Currency = "inr"
	}
	return Map{
		"id": c.EventID, "object": "event", "type": "payment_intent.succeeded",
		"data": Map{"object": Map{
			"id": c.IntentID, "object": "payment_intent", "amount": c.Amount, "currency": c.Currency,
			"status": "succeeded", "metadata": Map{"reservationId": fmt.Sprint(reservationID)},
		}},
	}
}

// Webhook delivers an event the way Stripe does, signed over the raw bytes.
func (a *App) Webhook(event Map) Response {
	a.T.Helper()
	return a.SignedWebhook(event, a.Cfg.Payment.WebhookSecret)
}

func (a *App) SignedWebhook(event Map, secret string) Response {
	a.T.Helper()
	raw, err := json.Marshal(event)
	if err != nil {
		a.T.Fatal(err)
	}
	signed := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{Payload: raw, Secret: secret, Timestamp: time.Now()})
	return a.Do(http.MethodPost, "/api/payments/webhook", "", string(raw), "Stripe-Signature", signed.Header)
}

// Book reserves seats and pays for them. It returns the reservation ID.
func (a *App) Book(u User, show Show, seats []int) int {
	a.T.Helper()
	receipt := a.Reserve(u, show, seats).Want(200)
	id := receipt.ReservationID()
	a.Webhook(PaidEvent(id, Charge{Amount: int(receipt.JSON()["amount"].(float64))})).Want(200)
	return id
}
