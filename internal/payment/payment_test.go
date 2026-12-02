package payment_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"seatswift/internal/config"
	"seatswift/internal/testkit"
)

type Map = testkit.Map

const soon = 2 * time.Hour

// held is a reservation waiting for payment.
type held struct {
	user   testkit.User
	show   testkit.Show
	id     int
	amount int
}

func hold(a *testkit.App, seats int) held {
	a.T.Helper()
	h := held{user: a.User(), show: a.Show(soon)}
	r := a.Reserve(h.user, h.show, h.show.Seats[:seats]).Want(200)
	h.id, h.amount = r.ReservationID(), int(r.JSON()["amount"].(float64))
	return h
}

func jobs(a *testkit.App, kind string) int {
	a.T.Helper()
	return a.Count("SELECT count(*) FROM outbox_jobs WHERE type = $1", kind)
}

func start(a *testkit.App, h held) testkit.Response {
	a.T.Helper()
	return a.Post("/api/payments/create-intent", h.user.Token, Map{"reservationId": h.id})
}

func verify(a *testkit.App, h held, intent string) testkit.Response {
	a.T.Helper()
	return a.Post("/api/payments/verify", h.user.Token, Map{"reservationId": h.id, "paymentIntentId": intent})
}

func TestBrowserCheckout(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	h := hold(a, 2)

	checkout := start(a, h).Want(200).JSON()
	intent := checkout["paymentIntentId"].(string)
	if checkout["amount"] != float64(h.amount) || checkout["currency"] != "INR" || checkout["clientSecret"] == "" {
		t.Errorf("checkout: %v", checkout)
	}
	if again := start(a, h).Want(200).JSON()["paymentIntentId"]; again != intent {
		t.Error("refreshing the page opened a second payment")
	}

	// The browser claims success before Stripe agrees.
	verify(a, h, intent).Want(402, "PAYMENT_INCOMPLETE")
	if s := a.ReservationStatus(h.id); s != "pending" {
		t.Fatalf("an unpaid reservation is %s", s)
	}

	a.Stripe.Pay(intent)
	verify(a, h, intent).Want(200)
	verify(a, h, intent).Want(200)
	if a.ReservationStatus(h.id) != "confirmed" || a.SeatStatus(h.show.Seats[0]) != "booked" {
		t.Error("the booking was not confirmed")
	}
	if jobs(a, "booking.confirmation_email") != 1 || jobs(a, "booking.reminder_email") != 1 {
		t.Error("want exactly one confirmation and one reminder")
	}
	if n := a.Count(`SELECT extract(epoch FROM s.start_at - j.available_at)::int / 60
		FROM outbox_jobs j, shows s WHERE j.type = 'booking.reminder_email'`); n != 30 {
		t.Errorf("the reminder is %d minutes before the show, want 30", n)
	}
	start(a, h).Want(409, "RESERVATION_NOT_PENDING")
	a.Do("DELETE", fmt.Sprintf("/api/bookings/%d", h.id), h.user.Token, nil).Want(409, "RESERVATION_NOT_CANCELLABLE")
	a.Audit()
}

func TestWebhookAuthenticity(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	h := hold(a, 1)
	event := testkit.PaidEvent(h.id, testkit.Charge{Amount: h.amount})

	a.Post("/api/payments/webhook", "", event).Want(400, "INVALID_SIGNATURE")
	a.Post("/api/payments/webhook", "", event, "Stripe-Signature", "t=1,v1=forged").Want(400, "INVALID_SIGNATURE")
	a.SignedWebhook(event, "whsec_someone_else").Want(400, "INVALID_SIGNATURE")
	if s := a.ReservationStatus(h.id); s != "pending" {
		t.Fatalf("a forged webhook moved the reservation to %s", s)
	}
	a.Webhook(event).Want(200)
	if s := a.ReservationStatus(h.id); s != "confirmed" {
		t.Errorf("status = %s", s)
	}

	open := testkit.New(t, func(c *config.Config) { c.Payment.WebhookSecret = "" })
	open.SignedWebhook(event, "").Want(503, "WEBHOOK_NOT_CONFIGURED")
}

func TestEverySettlementHappensOnce(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	for range 10 {
		h := hold(a, 2)
		intent := start(a, h).Want(200).JSON()["paymentIntentId"].(string)
		a.Stripe.Pay(intent)

		// Stripe repeats itself, under the same and different event IDs, while
		// the browser checks for itself.
		var wg sync.WaitGroup
		for i := range 4 {
			charge := testkit.Charge{IntentID: intent, Amount: h.amount, EventID: fmt.Sprintf("evt_%d_%d", h.id, i/2)}
			wg.Go(func() { a.Webhook(testkit.PaidEvent(h.id, charge)).Want(200) })
			wg.Go(func() { verify(a, h, intent).Want(200) })
		}
		wg.Wait()

		if n := a.Count("SELECT count(*) FROM payments WHERE reservation_id = $1", h.id); n != 1 {
			t.Fatalf("%d payments recorded", n)
		}
	}
	if jobs(a, "booking.confirmation_email") != 10 || jobs(a, "payment.refund") != 0 {
		t.Errorf("%d confirmations, %d refunds", jobs(a, "booking.confirmation_email"), jobs(a, "payment.refund"))
	}
	a.Audit()
}

func TestMoneyThatCannotBeHonouredIsRefunded(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		before func(*testkit.App, held)
		charge func(held) testkit.Charge
		status string
	}{
		"the seats were released": {
			before: func(a *testkit.App, h held) {
				a.ExpireHold(h.id)
				if _, err := a.Bookings().ExpireLapsed(context.Background(), 10); err != nil {
					a.T.Fatal(err)
				}
			},
			charge: func(h held) testkit.Charge { return testkit.Charge{Amount: h.amount} },
			status: "expired",
		},
		"the amount is wrong": {
			charge: func(h held) testkit.Charge { return testkit.Charge{Amount: h.amount - 1} },
			status: "pending",
		},
		"the currency is wrong": {
			charge: func(h held) testkit.Charge { return testkit.Charge{Amount: h.amount, Currency: "usd"} },
			status: "pending",
		},
		"it was already paid": {
			before: func(a *testkit.App, h held) {
				a.Webhook(testkit.PaidEvent(h.id, testkit.Charge{Amount: h.amount})).Want(200)
			},
			charge: func(h held) testkit.Charge { return testkit.Charge{Amount: h.amount} },
			status: "confirmed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := testkit.New(t)
			h := hold(a, 1)
			if test.before != nil {
				test.before(a, h)
			}
			event := testkit.PaidEvent(h.id, test.charge(h))
			a.Webhook(event).Want(200)
			a.Webhook(event).Want(200)

			if n := jobs(a, "payment.refund"); n != 1 {
				t.Errorf("%d refunds queued, want 1", n)
			}
			if s := a.ReservationStatus(h.id); s != test.status {
				t.Errorf("reservation is %s, want %s", s, test.status)
			}
			a.Audit()
		})
	}
}

func TestTheBrowserIsToldAboutARefund(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	h := hold(a, 1)
	intent := start(a, h).Want(200).JSON()["paymentIntentId"].(string)
	a.ExpireHold(h.id)
	if _, err := a.Bookings().ExpireLapsed(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	a.Stripe.Pay(intent)
	verify(a, h, intent).Want(409, "PAYMENT_REFUNDED")
	verify(a, h, intent).Want(409, "PAYMENT_REFUNDED")
}

func TestASlightlyLatePaymentIsHonoured(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	h := hold(a, 1)
	a.ExpireHold(h.id) // Out of time, but nobody has taken the seat back yet.
	a.Webhook(testkit.PaidEvent(h.id, testkit.Charge{Amount: h.amount})).Want(200)
	if s := a.ReservationStatus(h.id); s != "confirmed" {
		t.Errorf("status = %s", s)
	}
	a.Audit()
}

func TestPaymentsBelongToTheirReservation(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	mine, theirs := hold(a, 1), hold(a, 1)

	a.Post("/api/payments/create-intent", mine.user.Token, Map{"reservationId": theirs.id}).Want(404, "RESERVATION_NOT_FOUND")
	intent := start(a, theirs).Want(200).JSON()["paymentIntentId"].(string)
	a.Stripe.Pay(intent)
	verify(a, mine, intent).Want(400, "PAYMENT_MISMATCH")
	a.Post("/api/payments/verify", mine.user.Token, Map{"reservationId": theirs.id, "paymentIntentId": intent}).Want(404, "RESERVATION_NOT_FOUND")
	verify(a, mine, "pi_unknown").Want(502)

	a.ExpireHold(mine.id)
	start(a, mine).Want(410, "HOLD_EXPIRED")
}

func TestPaymentRacesRelease(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	for i := range 25 {
		h := hold(a, 3)
		event := testkit.PaidEvent(h.id, testkit.Charge{Amount: h.amount})
		sweep := i%2 == 0
		if sweep {
			a.ExpireHold(h.id)
		}
		var wg sync.WaitGroup
		wg.Go(func() { a.Webhook(event).Want(200) })
		if sweep {
			wg.Go(func() { _, _ = a.Bookings().ExpireLapsed(context.Background(), 100) })
		} else {
			wg.Go(func() { a.Do("DELETE", fmt.Sprintf("/api/bookings/%d", h.id), h.user.Token, nil) })
		}
		wg.Wait()

		confirmed := a.ReservationStatus(h.id) == "confirmed"
		refunds := a.Count("SELECT count(*) FROM payments WHERE reservation_id = $1 AND status = 'refund_pending'", h.id)
		if confirmed == (refunds == 1) {
			t.Fatalf("confirmed = %v with %d refunds, want exactly one of the two", confirmed, refunds)
		}
	}
	a.Audit()
}

func TestAbandonedCheckoutsCloseTheirPayment(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)

	cancelled := hold(a, 1)
	start(a, cancelled).Want(200)
	a.Do("DELETE", fmt.Sprintf("/api/bookings/%d", cancelled.id), cancelled.user.Token, nil).Want(200)
	if n := jobs(a, "payment.cancel_intent"); n != 1 {
		t.Errorf("%d cancellations queued after a cancel, want 1", n)
	}

	// Taken over by someone else before the sweeper came round.
	lapsed := hold(a, 1)
	start(a, lapsed).Want(200)
	a.ExpireHold(lapsed.id)
	a.ForgetRedis()
	a.Reserve(a.User(), lapsed.show, lapsed.show.Seats[:1]).Want(200)
	if n := jobs(a, "payment.cancel_intent"); n != 2 {
		t.Errorf("%d cancellations queued after a takeover, want 2", n)
	}

	// Cancelled while Stripe was still opening the payment.
	late := hold(a, 1)
	a.Do("DELETE", fmt.Sprintf("/api/bookings/%d", late.id), late.user.Token, nil).Want(200)
	attached, err := a.Bookings().AttachIntent(context.Background(), late.id, "pi_late")
	if err != nil || attached {
		t.Fatalf("attached = %v, err = %v", attached, err)
	}
	if n := jobs(a, "payment.cancel_intent"); n != 3 {
		t.Errorf("an intent opened too late was left open")
	}
}

func TestStripeOutage(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	h := hold(a, 1)
	a.Stripe.SetDown(true)

	for range 5 {
		r := start(a, h).Want(502, "PAYMENT_PROVIDER_ERROR")
		if strings.Contains(string(r.Raw), "internal detail") {
			t.Fatal("Stripe's error reached the client")
		}
	}
	calls := a.Stripe.Calls()
	start(a, h).Want(503, "PAYMENT_PROVIDER_UNAVAILABLE")
	if a.Stripe.Calls() != calls {
		t.Error("the breaker should stop calls while Stripe is down")
	}

	none := testkit.New(t, func(c *config.Config) { c.Payment.StripeSecretKey = "" })
	start(none, hold(none, 1)).Want(503, "PAYMENTS_NOT_CONFIGURED")
}

func TestOtherWebhooks(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	h := hold(a, 1)
	const intent = "pi_refunded"
	a.Webhook(testkit.PaidEvent(h.id, testkit.Charge{Amount: h.amount, IntentID: intent})).Want(200)

	refunded := func(id string, full bool) Map {
		return Map{"id": id, "object": "event", "type": "charge.refunded",
			"data": Map{"object": Map{"object": "charge", "payment_intent": intent, "refunded": full}}}
	}
	status := func() (s string) {
		a.One("SELECT status FROM payments WHERE provider_payment_id = $1", []any{intent}, &s)
		return s
	}
	a.Webhook(refunded("evt_partial", false)).Want(200)
	if s := status(); s != "captured" {
		t.Errorf("a partial refund marked the payment %s", s)
	}
	a.Webhook(refunded("evt_full", true)).Want(200)
	if s := status(); s != "refunded" {
		t.Errorf("status = %s", s)
	}

	a.Webhook(Map{"id": "evt_other", "object": "event", "type": "customer.created", "data": Map{"object": Map{}}}).Want(200)
	a.Webhook(testkit.PaidEvent(0, testkit.Charge{Amount: 5})).Want(200)
	a.Webhook(testkit.PaidEvent(999999, testkit.Charge{Amount: 5})).Want(200)
	if r := a.Webhook(refunded("evt_full", true)).Want(200); r.JSON()["duplicate"] != true {
		t.Error("a repeated event should be recognised")
	}

	if r := a.Get("/api/payments/config", "").Want(200); r.JSON()["publishableKey"] != "pk_test_fake" || strings.Contains(string(r.Raw), "sk_") {
		t.Errorf("config: %s", r.Raw)
	}
}

func TestRandomTrafficKeepsEveryInvariant(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	show, users := a.Show(soon), a.Users(40)
	ctx := context.Background()

	stop := make(chan struct{})
	var sweepers sync.WaitGroup
	for range 2 {
		sweepers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = a.Bookings().ExpireLapsed(ctx, 5)
					time.Sleep(2 * time.Millisecond)
				}
			}
		})
	}

	var customers sync.WaitGroup
	for i, u := range users {
		customers.Go(func() {
			for round := range 6 {
				first := (i*7 + round*3) % 20
				r := a.Reserve(u, show, []int{show.Seats[first], show.Seats[(first+5)%20]})
				if r.Status == 409 {
					continue
				}
				id, amount := r.ReservationID(), int(r.JSON()["amount"].(float64))
				switch (i + round) % 4 {
				case 0:
					a.Webhook(testkit.PaidEvent(id, testkit.Charge{Amount: amount})).Want(200)
				case 1:
					a.Do("DELETE", fmt.Sprintf("/api/bookings/%d", id), u.Token, nil)
				case 2:
					a.Exec("UPDATE reservations SET hold_expires_at = now() WHERE id = $1 AND status = 'pending'", id)
				case 3:
					a.Exec("UPDATE reservations SET hold_expires_at = now() WHERE id = $1 AND status = 'pending'", id)
					a.Webhook(testkit.PaidEvent(id, testkit.Charge{Amount: amount})).Want(200)
				}
			}
		})
	}
	customers.Wait()
	close(stop)
	sweepers.Wait()
	a.Audit()
}
