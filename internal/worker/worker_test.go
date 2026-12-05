package worker_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"seatswift/internal/config"
	"seatswift/internal/mail"
	"seatswift/internal/testkit"
)

type Map = testkit.Map

const soon = 2 * time.Hour

func run(a *testkit.App, name string) any {
	a.T.Helper()
	result, err := a.Workers().RunNow(context.Background(), name)
	if err != nil {
		a.T.Fatal(err)
	}
	return result
}

func dueNow(a *testkit.App) {
	a.Exec("UPDATE outbox_jobs SET available_at = now() WHERE status = 'pending'")
}

func TestBookingEmails(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	user, show := a.User(), a.Show(soon)
	a.Exec("UPDATE external_movies SET title = '<script>alert(1)</script>' || E'\\nBcc: x@evil.test'")
	a.Book(user, show, show.Seats[:2])

	run(a, "outbox")
	sent := a.Mail.Sent()
	if len(sent) != 1 || sent[0].To != user.Email {
		t.Fatalf("sent %d emails, want only the confirmation: the reminder isn't due", len(sent))
	}
	if html := sent[0].HTML; strings.Contains(html, "<script>") || !strings.Contains(html, "A1, A2") || !strings.Contains(html, "₹420.00") {
		t.Errorf("confirmation:\n%s", html)
	}
	if strings.Contains(sent[0].Subject, "\n") {
		t.Error("a title was able to add a mail header")
	}

	dueNow(a)
	run(a, "outbox")
	if sent = a.Mail.Sent(); len(sent) != 2 || !strings.HasPrefix(sent[1].Subject, "Reminder: ") {
		t.Fatalf("the reminder was not sent: %d emails", len(sent))
	}
}

func TestRemindersCheckTheBookingAgain(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	started := a.Show(soon)
	a.Book(a.User(), started, started.Seats[:1])
	a.Exec("UPDATE shows SET start_at = now() - interval '5 minutes' WHERE id = $1", started.ID)
	dueNow(a)
	run(a, "outbox")
	if n := len(a.Mail.Sent()); n != 1 {
		t.Errorf("%d emails, want the confirmation and no reminder for a show that has begun", n)
	}
}

func TestRefundSurvivesAStripeOutage(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	user, show := a.User(), a.Show(soon)
	id := a.Reserve(user, show, show.Seats[:1]).ReservationID()
	a.ExpireHold(id)
	if r := run(a, "expiry"); fmt.Sprint(r) != "{1 1}" {
		t.Fatalf("sweep: %v", r)
	}
	a.Webhook(testkit.PaidEvent(id, testkit.Charge{Amount: 21000, IntentID: "pi_late"})).Want(200)

	a.Stripe.SetDown(true)
	run(a, "outbox")
	if a.Count("SELECT count(*) FROM payments WHERE status = 'refund_pending'") != 1 {
		t.Fatal("the payment must stay owed while Stripe is down")
	}

	// The process dies after Stripe has paid but before that is written down.
	a.Stripe.SetDown(false)
	dueNow(a)
	run(a, "outbox")
	a.Exec("UPDATE payments SET status = 'refund_pending'")
	a.Exec("UPDATE outbox_jobs SET status = 'pending', available_at = now() WHERE type = 'payment.refund'")
	run(a, "outbox")
	run(a, "outbox")

	if n := a.Stripe.Refunds("pi_late"); n != 1 {
		t.Errorf("refunded %d times", n)
	}
	if a.Count("SELECT count(*) FROM payments WHERE status = 'refunded'") != 1 {
		t.Error("the refund was not recorded")
	}
	if sent := a.Mail.Sent(); len(sent) != 1 || !strings.HasPrefix(sent[0].Subject, "Refund started") {
		t.Errorf("%d emails", len(sent))
	}
}

func TestCancellingAnIntent(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	open := func() (user testkit.User, reservation int, intent string) {
		show := a.Show(soon)
		user = a.User()
		reservation = a.Reserve(user, show, show.Seats[:1]).ReservationID()
		r := a.Post("/api/payments/create-intent", user.Token, Map{"reservationId": reservation}).Want(200)
		return user, reservation, r.JSON()["paymentIntentId"].(string)
	}

	user, id, intent := open()
	a.Do("DELETE", fmt.Sprintf("/api/bookings/%d", id), user.Token, nil).Want(200)
	user, id, paid := open()
	a.Stripe.Pay(paid) // Paid just as they cancelled. The webhook will refund it.
	a.Do("DELETE", fmt.Sprintf("/api/bookings/%d", id), user.Token, nil).Want(200)

	run(a, "outbox")
	if got := a.Stripe.Cancelled(); len(got) != 1 || got[0] != intent {
		t.Errorf("cancelled %v, want only %s", got, intent)
	}
	if n := a.Count("SELECT count(*) FROM outbox_jobs WHERE status <> 'done'"); n != 0 {
		t.Errorf("%d jobs are stuck on an intent that is already settled", n)
	}
}

func TestMaintenance(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	user := a.User()
	a.Exec(`INSERT INTO idempotency_keys VALUES
		($1, 'old', 'x', '{}', now() - interval '3 days'), ($1, 'new', 'x', '{}', now())`, user.ID)
	a.Exec(`INSERT INTO processed_webhook_events VALUES
		('old', 'x', now() - interval '31 days'), ('new', 'x', now())`)
	a.Exec(`INSERT INTO outbox_jobs (type, payload, status, finished_at) VALUES
		('old', '{}', 'done', now() - interval '31 days'), ('new', '{}', 'done', now()),
		('kept', '{}', 'dead', now() - interval '31 days')`)

	run(a, "maintenance")
	for table, want := range map[string]int{"idempotency_keys": 1, "processed_webhook_events": 1, "outbox_jobs": 2} {
		if n := a.Count("SELECT count(*) FROM " + table); n != want {
			t.Errorf("%s has %d rows, want %d", table, n, want)
		}
	}
}

func TestTheWholeWorkerLoop(t *testing.T) {
	t.Parallel()
	a := testkit.New(t, func(c *config.Config) {
		c.Worker.ExpiryEvery, c.Worker.Poll = 50*time.Millisecond, time.Hour
	})
	ctx, stop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { a.Workers().Run(ctx) })
	defer wg.Wait()
	defer stop()

	show := a.Show(soon)
	lapsed := a.Reserve(a.User(), show, show.Seats[5:6]).ReservationID()
	a.ExpireHold(lapsed)
	testkit.Eventually(t, 5*time.Second, "the sweeper", func() bool { return a.ReservationStatus(lapsed) == "expired" })

	// With an hour between polls, only the nudge after commit can explain this.
	a.Book(a.User(), show, show.Seats[:1])
	testkit.Eventually(t, 5*time.Second, "the confirmation email", func() bool { return len(a.Mail.Sent()) == 1 })
}

func TestAdminAPI(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	admin, user, show := a.User("admin"), a.User(), a.Show(soon)
	get := func(path string) Map { return a.Get(path, admin.Token).Want(200).JSON() }
	health := func(name string) any {
		for _, w := range get("/api/admin/workers")["workers"].([]any) {
			if w.(Map)["name"] == name {
				return w.(Map)["health"]
			}
		}
		return nil
	}

	for _, path := range []string{"/api/admin/overview", "/api/admin/workers", "/api/admin/jobs", "/api/admin/webhooks"} {
		a.Get(path, "").Want(401)
		a.Get(path, user.Token).Want(403)
		a.Get(path, a.User("operator").Token).Want(403)
	}
	if h := health("outbox"); h != "never_run" {
		t.Errorf("before any run: %v", h)
	}

	a.Mail.Fail = func(mail.Message) error { return errors.New("mailbox full") }
	a.Book(user, show, show.Seats[:1])
	a.Post("/api/admin/workers/outbox/run", admin.Token, nil).Want(200)
	a.Post("/api/admin/workers/nonsense/run", admin.Token, nil).Want(400)
	if h := health("outbox"); h != "healthy" {
		t.Errorf("after a run: %v", h)
	}
	a.Exec("UPDATE worker_runs SET last_finished_at = now() - interval '1 hour'")
	if h := health("outbox"); h != "stale" {
		t.Errorf("after an hour of silence: %v", h)
	}
	a.Exec("UPDATE worker_runs SET last_failure_at = now()")
	if h := health("outbox"); h != "failing" {
		t.Errorf("after a failure: %v", h)
	}

	stats := get("/api/admin/jobs/stats")
	if stats["pending"] != float64(2) || stats["scheduled"] != float64(2) || stats["dead"] != float64(0) {
		t.Errorf("stats: %v", stats)
	}
	listed := get("/api/admin/jobs?type=booking.confirmation_email&limit=1")
	job := listed["jobs"].([]any)[0].(Map)
	if listed["total"] != float64(1) || job["last_error"] != "mailbox full" {
		t.Errorf("jobs: %v", listed)
	}
	a.Get("/api/admin/jobs?status=lost", admin.Token).Want(400)
	a.Get("/api/admin/jobs?limit=1000", admin.Token).Want(400)
	a.Get("/api/admin/jobs/999999", admin.Token).Want(404)

	// It dies, the mailbox is emptied, and an admin sends it round again.
	path := fmt.Sprintf("/api/admin/jobs/%v", job["id"])
	a.Exec("UPDATE outbox_jobs SET status = 'dead', attempts = 12 WHERE id = $1", job["id"])
	if s := get("/api/admin/overview")["status"]; s != "degraded" {
		t.Errorf("a dead job should show: %v", s)
	}
	a.Mail.Fail = nil
	a.Post(path+"/retry", admin.Token, nil).Want(200)
	run(a, "outbox")
	if s := get(path)["job"].(Map)["status"]; s != "done" {
		t.Errorf("after the retry: %v", s)
	}
	if n := a.Count("SELECT attempts FROM outbox_jobs WHERE id = $1", job["id"]); n != 13 {
		t.Errorf("attempts = %d: it must keep rising, because it is the fencing token", n)
	}
	a.Post(path+"/retry", admin.Token, nil).Want(409, "JOB_NOT_RETRYABLE")

	overview := get("/api/admin/overview")
	if overview["status"] != "ok" || overview["payments"].(Map)["captured"].(Map)["amountPaise"] != float64(21000) {
		t.Errorf("overview: %v", overview)
	}
	if events := get("/api/admin/webhooks")["events"].([]any); len(events) != 1 {
		t.Errorf("webhooks: %v", events)
	}
}

func TestGateCheckIn(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	gate, user, show := a.User("operator"), a.User(), a.Show(10*time.Minute)
	id := a.Book(user, show, show.Seats[:3])
	code := func(id int) (c string) {
		a.One("SELECT upper(booking_code) FROM reservations WHERE id = $1", []any{id}, &c)
		return c
	}
	scan := func(code string, seats ...int) testkit.Response {
		return a.Post("/api/operator/validate", gate.Token, Map{"bookingCode": code, "seatInstanceIds": seats})
	}
	reason := func(r testkit.Response) string { return r.Want(400).JSON()["reason"].(string) }

	a.Post("/api/operator/validate", user.Token, Map{"bookingCode": code(id)}).Want(403)
	preview := a.Get("/api/operator/booking/"+code(id), gate.Token).Want(200).JSON()["booking"].(Map)
	if len(preview["seats"].([]any)) != 3 || preview["status"] != "confirmed" {
		t.Errorf("preview: %v", preview)
	}

	first := scan(code(id), show.Seats[0]).Want(200).JSON()["details"].(Map)
	if fmt.Sprint(first["checkedInSeats"], first["remainingSeats"], first["fullyCheckedIn"]) != "[A1] [A2 A3] false" {
		t.Errorf("partial check-in: %v", first)
	}
	if r := reason(scan(code(id), show.Seats[0])); !strings.Contains(r, "None of the selected") {
		t.Errorf("scanning the same seat again: %s", r)
	}
	rest := scan(code(id)).Want(200).JSON()["details"].(Map)
	if rest["fullyCheckedIn"] != true || len(rest["alreadyCheckedIn"].([]any)) != 1 {
		t.Errorf("the rest: %v", rest)
	}
	if r := reason(scan(code(id))); !strings.Contains(r, "already fully") {
		t.Errorf("after everyone is in: %s", r)
	}

	if r := reason(scan("nope")); !strings.Contains(r, "Invalid booking code") {
		t.Error(r)
	}
	if r := reason(scan("zzzzzz")); !strings.Contains(r, "not found") {
		t.Error(r)
	}
	a.Get("/api/operator/booking/zzzzzz", gate.Token).Want(404, "BOOKING_NOT_FOUND")

	unpaid := a.Reserve(a.User(), show, show.Seats[10:11]).ReservationID()
	if r := reason(scan(code(unpaid))); !strings.Contains(r, "'pending'") {
		t.Errorf("an unpaid booking: %s", r)
	}
	early := a.Show(soon)
	if r := reason(scan(code(a.Book(a.User(), early, early.Seats[:1])))); !strings.Contains(r, "opens 30 minutes") {
		t.Errorf("too early: %s", r)
	}
	over := a.Show(soon)
	late := a.Book(a.User(), over, over.Seats[:1])
	a.Exec("UPDATE shows SET start_at = now() - interval '5 hours', end_at = now() - interval '1 hour' WHERE id = $1", over.ID)
	if r := reason(scan(code(late))); !strings.Contains(r, "ended") {
		t.Errorf("too late: %s", r)
	}
	a.Audit()
}

func TestTwoGatesScanOneCode(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	gate, show := a.User("operator"), a.Show(10*time.Minute)
	for i := range 10 {
		id := a.Book(a.User(), show, show.Seats[i*2:i*2+2])
		var code string
		a.One("SELECT booking_code FROM reservations WHERE id = $1", []any{id}, &code)

		var mu sync.Mutex
		admitted := 0
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				r := a.Post("/api/operator/validate", gate.Token, Map{"bookingCode": code})
				mu.Lock()
				defer mu.Unlock()
				if r.Status == 200 {
					admitted++
				}
			})
		}
		wg.Wait()
		if admitted != 1 {
			t.Fatalf("admitted %d times", admitted)
		}
	}
	a.Audit()
}
