// Package chaos breaks things on purpose. These tests start the real binary as
// separate processes, kill them with SIGKILL at a chosen moment, and check that
// nothing was lost or sold twice.
//
// The moment is exact without any test code in the product. A test takes a row
// lock the server needs, waits until Postgres reports the server stuck behind it
// with its transaction half done, and only then pulls the trigger.
package chaos

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stripe/stripe-go/v87/webhook"

	"seatswift/internal/config"
	"seatswift/internal/testkit"
)

type Map = testkit.Map

const soon = 2 * time.Hour

var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "seatswift-chaos-")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "seatswift")
	if output, err := exec.Command("go", "build", "-o", binary, "seatswift/cmd/seatswift").CombinedOutput(); err != nil {
		panic(fmt.Sprintf("build: %v\n%s", err, output))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// world is one system under test: shared Postgres and Redis, a way to look
// inside, and whatever processes the test starts.
type world struct {
	*testkit.App
	t   *testing.T
	env []string
}

func newWorld(t *testing.T, extra ...string) *world {
	t.Helper()
	cfg := testkit.Config(t)
	w := &world{App: testkit.Start(t, cfg), t: t}
	w.env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"APP_ENV=" + config.Test,
		"DATABASE_URL=" + cfg.DB.URL,
		"REDIS_ADDR=" + cfg.Redis.Addr,
		"REDIS_PREFIX=" + cfg.Redis.Prefix,
		"JWT_SECRET=" + cfg.Auth.JWTSecret,
		"STRIPE_WEBHOOK_SECRET=" + cfg.Payment.WebhookSecret,
		"RATE_LIMIT_ENABLED=false",
		"BOOKING_WINDOW_DAYS=1",
		"RUN_WORKERS=false",
	}, extra...)
	return w
}

type process struct {
	t   *testing.T
	cmd *exec.Cmd
	url string
	log *safeBuffer
	// exited closes once the process is gone, and err holds how.
	exited chan struct{}
	err    error
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func freeAddr(t *testing.T) string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().String()
}

func (w *world) start(command string, extra ...string) *process {
	w.t.Helper()
	addr := freeAddr(w.t)
	p := &process{t: w.t, url: "http://" + addr, log: &safeBuffer{}, exited: make(chan struct{})}
	p.cmd = exec.Command(binary, command)
	p.cmd.Dir = w.t.TempDir() // No stray .env file.
	p.cmd.Env = append(append(w.env, "HTTP_ADDR="+addr, "ADMIN_ADDR="+freeAddr(w.t)), extra...)
	p.cmd.Stdout, p.cmd.Stderr = p.log, p.log
	if err := p.cmd.Start(); err != nil {
		w.t.Fatal(err)
	}
	go func() { p.err = p.cmd.Wait(); close(p.exited) }()
	w.t.Cleanup(func() {
		p.kill()
		if w.t.Failed() {
			w.t.Logf("%s log:\n%s", command, p.log)
		}
	})
	if command == "api" {
		testkit.Eventually(w.t, 10*time.Second, "the API to start", func() bool {
			r, err := http.Get(p.url + "/readyz")
			if err != nil {
				return false
			}
			r.Body.Close()
			return r.StatusCode == 200
		})
	}
	return p
}

func (p *process) kill() {
	_ = p.cmd.Process.Kill()
	<-p.exited
}

// call sends a request. A transport error comes back as status 0.
func (p *process) call(method, path, token string, payload any, headers ...string) (status int, body Map) {
	raw, _ := json.Marshal(payload)
	if s, ok := payload.(string); ok {
		raw = []byte(s)
	}
	request, err := http.NewRequest(method, p.url+path, bytes.NewReader(raw))
	if err != nil {
		p.t.Error(err)
		return 0, nil
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	client := http.Client{Timeout: 20 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil
	}
	defer response.Body.Close()
	raw, err = io.ReadAll(response.Body)
	if err != nil {
		return 0, nil
	}
	_ = json.Unmarshal(raw, &body)
	return response.StatusCode, body
}

func (p *process) reserve(u testkit.User, show testkit.Show, seats []int, headers ...string) (int, Map) {
	return p.call("POST", "/api/bookings/reserve", u.Token, Map{"showId": show.ID, "seatIds": seats}, headers...)
}

func (w *world) pay(p *process, reservation, amount int, intent string) int {
	raw, _ := json.Marshal(testkit.PaidEvent(reservation, testkit.Charge{Amount: amount, IntentID: intent, EventID: "evt_" + intent}))
	signed := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{
		Payload: raw, Secret: w.Cfg.Payment.WebhookSecret, Timestamp: time.Now(),
	})
	status, _ := p.call("POST", "/api/payments/webhook", "", string(raw), "Stripe-Signature", signed.Header)
	return status
}

// lockSeat holds a row lock on one seat until the returned function is called.
func (w *world) lockSeat(seat int) (unlock func()) {
	w.t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, w.Cfg.DB.URL)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, fmt.Sprintf("BEGIN; SELECT 1 FROM seat_instances WHERE id = %d FOR UPDATE", seat)); err != nil {
		w.t.Fatal(err)
	}
	unlock = sync.OnceFunc(func() { _ = conn.Close(ctx) })
	w.t.Cleanup(unlock)
	return unlock
}

func (w *world) waitUntilBlocked() {
	w.t.Helper()
	testkit.Eventually(w.t, 5*time.Second, "the server to block on the lock", func() bool {
		return w.Count(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`) > 0
	})
}

func TestKilledInsideAReservation(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "REQUEST_TIMEOUT=1s", "DB_QUERY_TIMEOUT=1500ms", "SEAT_HOLD_STALE_AFTER=3s")
	doomed, survivor := w.start("api"), w.start("api")
	show, victim, next := w.Show(soon), w.User(), w.User()

	unlock := w.lockSeat(show.Seats[1])
	go doomed.reserve(victim, show, show.Seats[:2])
	w.waitUntilBlocked()
	doomed.kill()
	unlock()

	if n := w.Count("SELECT count(*) FROM reservations"); n != 0 {
		t.Errorf("%d reservations survived a crash before commit", n)
	}
	if s := w.SeatStatus(show.Seats[0]); s != "free" {
		t.Errorf("the seat is %s", s)
	}
	// The dead process left its hold in Redis. For a moment that is respected,
	// because it looks just like a request still in progress.
	if status, _ := survivor.reserve(next, show, show.Seats[:2]); status != 409 {
		t.Errorf("status = %d while the hold is young", status)
	}
	testkit.Eventually(t, 10*time.Second, "the seats to come back on sale", func() bool {
		status, _ := survivor.reserve(next, show, show.Seats[:2])
		return status == 200
	})
	w.Audit()
}

func TestKilledWhileSettlingAPayment(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	doomed, survivor := w.start("api"), w.start("api")
	show, user := w.Show(soon), w.User()
	_, receipt := doomed.reserve(user, show, show.Seats[:2])
	id, amount := int(receipt["reservationId"].(float64)), int(receipt["amount"].(float64))

	unlock := w.lockSeat(show.Seats[0])
	go w.pay(doomed, id, amount, "pi_crash")
	w.waitUntilBlocked()
	doomed.kill()
	unlock()

	if s := w.ReservationStatus(id); s != "pending" {
		t.Errorf("half a settlement survived: %s", s)
	}
	// Stripe got no answer, so it sends the event again.
	for range 2 {
		if status := w.pay(survivor, id, amount, "pi_crash"); status != 200 {
			t.Fatalf("the retry got %d", status)
		}
	}
	if s := w.ReservationStatus(id); s != "confirmed" {
		t.Errorf("after the retry: %s", s)
	}
	if n := w.Count("SELECT count(*) FROM outbox_jobs WHERE type = 'booking.confirmation_email'"); n != 1 {
		t.Errorf("%d confirmation emails", n)
	}
	w.Audit()
}

func TestOneOfTwoInstancesDiesDuringASale(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	doomed, survivor := w.start("api"), w.start("api")
	show, users := w.Show(soon), w.Users(200)

	var mu sync.Mutex
	won, cutOff := map[int]int{}, 0 // Reservation ID by user ID.
	var customers sync.WaitGroup
	sold := make(chan struct{}, len(users))
	for i, u := range users {
		customers.Go(func() {
			seats := []int{show.Seats[i%60], show.Seats[(i+7)%60]}
			key := []string{"Idempotency-Key", fmt.Sprint("sale-", u.ID)}
			target := doomed
			if i%2 == 0 {
				target = survivor
			}
			status, body := target.reserve(u, show, seats, key...)
			if status == 0 {
				// No answer. It may or may not have happened, so ask again.
				mu.Lock()
				cutOff++
				mu.Unlock()
				status, body = survivor.reserve(u, show, seats, key...)
			}
			if status == 200 {
				sold <- struct{}{}
				mu.Lock()
				won[u.ID] = int(body["reservationId"].(float64))
				mu.Unlock()
			} else if status != 409 {
				t.Errorf("status %d: %v", status, body)
			}
		})
	}
	<-sold
	doomed.kill()
	customers.Wait()

	t.Logf("%d customers were cut off, and %d of 200 got seats", cutOff, len(won))
	for user, reservation := range won {
		if n := w.Count("SELECT count(*) FROM reservations WHERE id = $1 AND user_id = $2 AND status = 'pending'", reservation, user); n != 1 {
			t.Errorf("user %d was told they had seats, and doesn't", user)
		}
	}
	w.Audit()
}

// mailServer is an SMTP server that counts deliveries and can stall.
type mailServer struct {
	addr string
	mu   sync.Mutex
	got  map[string]int // By recipient.
	// stall holds every delivery until it closes.
	stall   chan struct{}
	stalled chan struct{}
}

func newMailServer(t *testing.T) *mailServer {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	m := &mailServer{addr: listener.Addr().String(), got: map[string]int{}, stalled: make(chan struct{}, 1000)}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go m.serve(conn)
		}
	}()
	return m
}

func (m *mailServer) serve(conn net.Conn) {
	defer conn.Close()
	say := func(s string) { _, _ = io.WriteString(conn, s+"\r\n") }
	buffer, pending, recipient := make([]byte, 64<<10), "", ""
	say("220 ready")
	for {
		n, err := conn.Read(buffer)
		if err != nil {
			return
		}
		pending += string(buffer[:n])
		for {
			line, rest, found := strings.Cut(pending, "\r\n")
			if !found {
				break
			}
			pending = rest
			switch {
			case strings.HasPrefix(line, "RCPT TO:"):
				recipient = line
				say("250 ok")
			case line == "DATA":
				say("354 go on")
			case line == ".":
				m.mu.Lock()
				stall := m.stall
				m.mu.Unlock()
				if stall != nil {
					m.stalled <- struct{}{}
					<-stall
				}
				m.mu.Lock()
				m.got[recipient]++
				m.mu.Unlock()
				say("250 accepted")
			case strings.HasPrefix(line, "EHLO"), strings.HasPrefix(line, "MAIL"):
				say("250 ok")
			case line == "QUIT":
				say("221 bye")
				return
			}
		}
	}
}

func (m *mailServer) deliveries() (recipients, total int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range m.got {
		recipients++
		total += n
	}
	return recipients, total
}

func (m *mailServer) env() []string {
	host, port, _ := net.SplitHostPort(m.addr)
	return []string{"MAIL_TRANSPORT=smtp", "SMTP_HOST=" + host, "SMTP_PORT=" + port, "OUTBOX_POLL=50ms"}
}

func TestWorkerKilledWhileSendingAnEmail(t *testing.T) {
	t.Parallel()
	mailbox := newMailServer(t)
	mailbox.stall = make(chan struct{})
	w := newWorld(t, mailbox.env()...)
	show := w.Show(soon)
	w.Book(w.User(), show, show.Seats[:1])

	doomed := w.start("worker")
	<-mailbox.stalled
	doomed.kill()
	if n := w.Count("SELECT count(*) FROM outbox_jobs WHERE status = 'processing'"); n != 1 {
		t.Fatalf("%d jobs are leased to the dead worker, want 1", n)
	}

	mailbox.mu.Lock()
	mailbox.stall = nil
	mailbox.mu.Unlock()
	w.Exec("UPDATE outbox_jobs SET locked_until = now() WHERE status = 'processing'") // Rather than wait a minute.
	w.start("worker")
	testkit.Eventually(t, 20*time.Second, "another worker to send it", func() bool {
		return w.Count("SELECT count(*) FROM outbox_jobs WHERE type = 'booking.confirmation_email' AND status = 'done' AND attempts = 2") == 1
	})
}

func TestWorkersShareAQueueWhileOneDies(t *testing.T) {
	t.Parallel()
	mailbox := newMailServer(t)
	w := newWorld(t, append(mailbox.env(), "WORKER_CONCURRENCY=3",
		// Lost leases are looked for every quarter of a lease.
		"OUTBOX_JOB_TIMEOUT=1s", "OUTBOX_LEASE=12s")...)
	show := w.Show(soon)
	const bookings = 60
	for i := range bookings {
		w.Book(w.User(), show, show.Seats[i:i+1])
	}

	doomed := w.start("worker")
	w.start("worker")
	w.start("worker")
	testkit.Eventually(t, 20*time.Second, "some emails", func() bool { _, n := mailbox.deliveries(); return n >= 10 })
	doomed.kill()
	time.Sleep(50 * time.Millisecond)
	w.Exec("UPDATE outbox_jobs SET locked_until = now() - interval '1 second' WHERE status = 'processing'")

	testkit.Eventually(t, 40*time.Second, "every confirmation", func() bool {
		return w.Count("SELECT count(*) FROM outbox_jobs WHERE type = 'booking.confirmation_email' AND status = 'done'") == bookings
	})
	recipients, total := mailbox.deliveries()
	if recipients != bookings {
		t.Errorf("%d customers got an email, want %d", recipients, bookings)
	}
	// At least once, with duplicates only for what was in flight: three jobs in
	// the dead worker, and up to six whose lease this test cut short.
	if total > bookings+9 {
		t.Errorf("%d emails for %d bookings", total, bookings)
	}
}

func TestSIGTERMFinishesRequestsInFlight(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	api := w.start("api", "RUN_WORKERS=true")
	show := w.Show(soon)

	// A stream that would never end by itself.
	stream, err := http.Get(fmt.Sprintf("%s/api/shows/%d/seats/stream", api.url, show.ID))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()

	unlock := w.lockSeat(show.Seats[0])
	answer := make(chan int, 1)
	go func() {
		status, _ := api.reserve(w.User(), show, show.Seats[:1])
		answer <- status
	}()
	w.waitUntilBlocked()
	if err := api.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, 3*time.Second, "new connections to be refused", func() bool {
		conn, err := net.DialTimeout("tcp", strings.TrimPrefix(api.url, "http://"), time.Second)
		if err == nil {
			conn.Close()
		}
		return err != nil
	})
	unlock()

	if status := <-answer; status != 200 {
		t.Errorf("the request in flight got %d", status)
	}
	select {
	case <-api.exited:
		if api.err != nil {
			t.Errorf("exit: %v", api.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still running")
	}
	w.Audit()
}
