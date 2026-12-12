// Command loadgen sends a crowd at one show and then audits the database. The
// audit is the point: speed means nothing unless every seat was sold once and
// every sale matches a payment.
//
// Against fresh processes on a throwaway database, which is the usual way:
//
//	loadgen -spawn 2 -binary bin/seatswift -db postgres://.../postgres -redis localhost:6379
//
// Against something already running:
//
//	loadgen -urls http://localhost:3001,http://localhost:3002 -db postgres://.../seatswift
//
// It only relies on the HTTP contract, the schema, and the two secrets, so it can
// measure any implementation that shares them. Never point it at a database you
// care about: it adds users, shows and bookings.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stripe/stripe-go/v87/webhook"
)

type options struct {
	urls          []string
	db            string
	jwtSecret     string
	webhookSecret string
	users         int
	concurrency   int
	racers        int
	readers       int
	readFor       time.Duration
	streams       int
	shows         int
	only          string
	// onSale runs when the fixtures are ready and the sale is about to start.
	onSale func()
}

func main() {
	var o options
	var urls string
	flag.StringVar(&urls, "urls", "http://localhost:3000", "API instances, comma separated, used in turn")
	flag.StringVar(&o.db, "db", "", "database URL, for fixtures and the audit")
	flag.StringVar(&o.jwtSecret, "jwt-secret", "load-test-secret-load-test-secret-load-test", "the server's JWT_SECRET")
	flag.StringVar(&o.webhookSecret, "webhook-secret", "whsec_load_test", "the server's STRIPE_WEBHOOK_SECRET")
	flag.IntVar(&o.users, "users", 3000, "customers in the sale")
	flag.IntVar(&o.concurrency, "concurrency", 200, "customers active at once")
	flag.IntVar(&o.racers, "racers", 1000, "customers racing for one seat")
	flag.IntVar(&o.readers, "readers", 100, "connections reading the seat map")
	flag.DurationVar(&o.readFor, "read-for", 5*time.Second, "how long to read the seat map")
	flag.IntVar(&o.streams, "streams", 0, "live streams to hold open during the sale")
	instances := flag.Int("spawn", 0, "start this many API processes on a new database, instead of using -urls")
	binary := flag.String("binary", "bin/seatswift", "the server to start with -spawn")
	redisAddr := flag.String("redis", "localhost:6379", "Redis for spawned servers")
	profiles := flag.String("profile", "", "with -spawn, save CPU and heap profiles of one instance in this directory")
	flag.IntVar(&o.shows, "shows", 1, "spread the sale over this many shows: with enough, nearly everyone gets seats")
	flag.StringVar(&o.only, "only", "", "run one part: sale, race or reads")
	flag.Parse()
	o.urls = strings.Split(urls, ",")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	finish := func() {}
	if *instances > 0 {
		c, err := spawn(ctx, o, *instances, *binary, o.db, *redisAddr)
		if err != nil {
			fmt.Fprintln(os.Stderr, "loadgen:", err)
			os.Exit(2)
		}
		o.urls, o.db, finish = c.urls, c.db, c.stop
		if *profiles != "" {
			var profiling sync.WaitGroup
			o.onSale = func() {
				profiling.Go(func() {
					saveProfile(c.admin[0], "/debug/pprof/profile?seconds=3", filepath.Join(*profiles, "cpu.pprof"))
				})
			}
			finish = func() {
				profiling.Wait()
				saveProfile(c.admin[0], "/debug/pprof/heap", filepath.Join(*profiles, "heap.pprof"))
				c.stop()
			}
		}
	}
	report, err := run(ctx, o)
	finish()
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(2)
	}
	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")
	_ = out.Encode(report)
	if !report.Passed {
		os.Exit(1)
	}
}

type report struct {
	Users       int            `json:"users"`
	Concurrency int            `json:"concurrency"`
	Instances   int            `json:"instances"`
	Sale        *saleReport    `json:"sale,omitempty"`
	Race        *raceReport    `json:"race,omitempty"`
	Reads       *readReport    `json:"reads,omitempty"`
	Audit       map[string]int `json:"audit"`
	Passed      bool           `json:"passed"`
}

type runner struct {
	options
	pool   *pgxpool.Pool
	client *http.Client
	next   atomic.Uint64
}

func run(ctx context.Context, o options) (*report, error) {
	pool, err := pgxpool.New(ctx, o.db)
	if err != nil {
		return nil, err
	}
	defer pool.Close()

	idle := max(o.concurrency, o.racers, o.readers) + 10
	r := &runner{options: o, pool: pool, client: &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{MaxIdleConns: 0, MaxIdleConnsPerHost: idle, IdleConnTimeout: time.Minute},
	}}

	result := &report{Users: o.users, Concurrency: o.concurrency, Instances: len(o.urls), Passed: true}
	wants := func(part string) bool { return o.only == "" || o.only == part }

	if wants("sale") {
		if result.Sale, err = r.sale(ctx); err != nil {
			return nil, fmt.Errorf("sale: %w", err)
		}
		result.Passed = result.Passed && result.Sale.Errors == 0
	}
	if wants("race") {
		if result.Race, err = r.race(ctx); err != nil {
			return nil, fmt.Errorf("race: %w", err)
		}
		result.Passed = result.Passed && result.Race.Winners == 1 && result.Race.Errors == 0
	}
	if wants("reads") {
		if result.Reads, err = r.reads(ctx); err != nil {
			return nil, fmt.Errorf("reads: %w", err)
		}
		result.Passed = result.Passed && result.Reads.Errors == 0
	}
	if result.Audit, err = r.audit(ctx); err != nil {
		return nil, fmt.Errorf("audit: %w", err)
	}
	for _, problems := range result.Audit {
		result.Passed = result.Passed && problems == 0
	}
	return result, nil
}

type customer struct {
	id    int
	token string
}

// fixtures adds customers and a show of 300 seats.
func (r *runner) fixtures(ctx context.Context, customers int) (show int, seats []int, crowd []customer, err error) {
	run := fmt.Sprintf("%x", rand.Uint64())
	err = r.pool.QueryRow(ctx, `
		WITH screen AS (
			INSERT INTO screens (name) VALUES ('Load ' || $1) RETURNING id
		), external AS (
			INSERT INTO external_movies (external_id, title, runtime_minutes)
			VALUES ($2, 'Opening Night', 120) RETURNING id
		), movie AS (
			INSERT INTO movies (external_movie_id, position, start_date, end_date, is_active)
			SELECT id, 1, CURRENT_DATE, CURRENT_DATE + 14, false FROM external RETURNING id
		)
		INSERT INTO shows (movie_id, screen_id, start_at, end_at)
		SELECT movie.id, screen.id, now() + interval '3 hours', now() + interval '7 hours'
		FROM movie, screen RETURNING id`, run, -rand.Int32()).Scan(&show)
	if err != nil {
		return 0, nil, nil, err
	}
	if _, err = r.pool.Exec(ctx, `
		INSERT INTO seats (screen_id, row_number, col_number, seat_code, price_paise)
		SELECT s.screen_id, r, c, chr(64 + r) || c, CASE WHEN r <= 5 THEN 20000 WHEN r <= 10 THEN 30000 ELSE 40000 END
		FROM shows s, generate_series(1, 15) r, generate_series(1, 20) c WHERE s.id = $1`, show); err != nil {
		return 0, nil, nil, err
	}

	ints := func(sql string, args ...any) ([]int, error) {
		rows, err := r.pool.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowTo[int])
	}
	if seats, err = ints(`
		INSERT INTO seat_instances (show_id, seat_id)
		SELECT sh.id, s.id FROM shows sh JOIN seats s ON s.screen_id = sh.screen_id WHERE sh.id = $1
		ORDER BY s.id RETURNING id`, show); err != nil {
		return 0, nil, nil, err
	}
	ids, err := ints(`
		INSERT INTO users (email, name) SELECT 'load-' || $1::text || '-' || n || '@example.test', 'Load ' || n
		FROM generate_series(1, $2::int) n RETURNING id`, run, customers)
	if err != nil {
		return 0, nil, nil, err
	}
	// Real tables are analysed long before a sale starts.
	if _, err = r.pool.Exec(ctx, "ANALYZE"); err != nil {
		return 0, nil, nil, err
	}

	for _, id := range ids {
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"id": id, "tv": 0, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
		}).SignedString([]byte(r.jwtSecret))
		if err != nil {
			return 0, nil, nil, err
		}
		crowd = append(crowd, customer{id, token})
	}
	return show, seats, crowd, nil
}

// call sends a request to the next instance and returns status, body and time.
func (r *runner) call(ctx context.Context, method, path string, payload []byte, headers ...string) (int, []byte, time.Duration, error) {
	base := r.urls[r.next.Add(1)%uint64(len(r.urls))]
	request, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, 0, err
	}
	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	started := time.Now()
	response, err := r.client.Do(request)
	if err != nil {
		return 0, nil, time.Since(started), err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return response.StatusCode, body, time.Since(started), err
}

func (r *runner) reserve(ctx context.Context, c customer, show int, seats []int, key string) (int, []byte, time.Duration, error) {
	payload, _ := json.Marshal(map[string]any{"showId": show, "seatIds": seats})
	headers := []string{"Content-Type", "application/json", "Authorization", "Bearer " + c.token}
	if key != "" {
		headers = append(headers, "Idempotency-Key", key)
	}
	return r.call(ctx, http.MethodPost, "/api/bookings/reserve", payload, headers...)
}

func (r *runner) pay(ctx context.Context, reservation, amount int) (int, time.Duration, error) {
	payload := fmt.Appendf(nil, `{"id":"evt_%d","object":"event","type":"payment_intent.succeeded","data":{"object":{`+
		`"id":"pi_%d","object":"payment_intent","amount":%d,"currency":"inr","status":"succeeded",`+
		`"metadata":{"reservationId":"%d"}}}}`, reservation, reservation, amount, reservation)
	signed := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{
		Payload: payload, Secret: r.webhookSecret, Timestamp: time.Now(),
	})
	status, _, took, err := r.call(ctx, http.MethodPost, "/api/payments/webhook", payload,
		"Content-Type", "application/json", "Stripe-Signature", signed.Header)
	return status, took, err
}

// samples collects latencies from many goroutines.
type samples struct {
	mu   sync.Mutex
	list []time.Duration
}

func (s *samples) add(d time.Duration) {
	s.mu.Lock()
	s.list = append(s.list, d)
	s.mu.Unlock()
}

type latency struct {
	Count int     `json:"count"`
	P50   float64 `json:"p50_ms"`
	P95   float64 `json:"p95_ms"`
	P99   float64 `json:"p99_ms"`
	Max   float64 `json:"max_ms"`
}

func (s *samples) summary() latency {
	if len(s.list) == 0 {
		return latency{}
	}
	slices.Sort(s.list)
	at := func(p float64) float64 {
		i := min(len(s.list)-1, int(float64(len(s.list))*p))
		return float64(s.list[i].Microseconds()) / 1000
	}
	return latency{Count: len(s.list), P50: at(.50), P95: at(.95), P99: at(.99), Max: at(1)}
}

type saleReport struct {
	Seconds    float64        `json:"seconds"`
	Requests   int            `json:"requests"`
	PerSecond  float64        `json:"requests_per_second"`
	Bookings   float64        `json:"paid_bookings_per_second"`
	Outcomes   map[string]int `json:"outcomes"`
	Errors     int            `json:"errors"`
	SeatsSold  int            `json:"seats_sold"`
	Reserve    latency        `json:"reserve"`
	Won        latency        `json:"reserve_won"`
	Lost       latency        `json:"reserve_lost"`
	Pay        latency        `json:"pay"`
	Streams    int            `json:"streams,omitempty"`
	StreamSeen int64          `json:"stream_events,omitempty"`
}

const (
	seatsEach   = 2
	maxAttempts = 3
)

// sale is the flash sale: every customer tries up to three times for two random
// seats, and pays if they get them.
func (r *runner) sale(ctx context.Context) (*saleReport, error) {
	type stock struct {
		show  int
		seats []int
	}
	show, seats, crowd, err := r.fixtures(ctx, r.users)
	if err != nil {
		return nil, err
	}
	shows, ids := []stock{{show, seats}}, []int{show}
	for range r.shows - 1 {
		show, seats, _, err := r.fixtures(ctx, 0)
		if err != nil {
			return nil, err
		}
		shows, ids = append(shows, stock{show, seats}), append(ids, show)
	}

	var all, won, lost, paid samples
	var requests atomic.Int64
	var mu sync.Mutex
	result := &saleReport{Outcomes: map[string]int{}, Streams: r.streams}
	count := func(what string, failed bool) {
		mu.Lock()
		defer mu.Unlock()
		result.Outcomes[what]++
		if failed {
			result.Errors++
		}
	}

	events, closeStreams, err := r.openStreams(ctx, show)
	if err != nil {
		return nil, err
	}

	shop := func(c customer) {
		for attempt := range maxAttempts {
			s := shows[rand.IntN(len(shows))]
			first := rand.IntN(len(s.seats))
			second := (first + 1 + rand.IntN(len(s.seats)-1)) % len(s.seats)
			status, body, took, err := r.reserve(ctx, c, s.show, []int{s.seats[first], s.seats[second]}, fmt.Sprintf("load-%d-%d", c.id, attempt))
			requests.Add(1)
			all.add(took)
			switch {
			case err != nil:
				count("transport_error", true)
			case status == http.StatusConflict:
				count("lost", false)
				lost.add(took)
			case status != http.StatusOK:
				count(fmt.Sprintf("reserve_%d", status), true)
			default:
				count("reserved", false)
				won.add(took)
				var receipt struct{ ReservationID, Amount int }
				if err := json.Unmarshal(body, &receipt); err != nil {
					count("bad_receipt", true)
					return
				}
				status, took, err := r.pay(ctx, receipt.ReservationID, receipt.Amount)
				requests.Add(1)
				paid.add(took)
				if err != nil || status != http.StatusOK {
					count(fmt.Sprintf("pay_%d", status), true)
				} else {
					count("paid", false)
				}
				return
			}
		}
		count("gave_up", false)
	}

	if r.onSale != nil {
		r.onSale()
	}
	queue := make(chan customer)
	var active sync.WaitGroup
	started := time.Now()
	for range r.concurrency {
		active.Go(func() {
			for c := range queue {
				shop(c)
			}
		})
	}
	for _, c := range crowd {
		queue <- c
	}
	close(queue)
	active.Wait()
	elapsed := time.Since(started)

	closeStreams()
	result.StreamSeen = events.Load()
	result.Seconds = elapsed.Seconds()
	result.Requests = int(requests.Load())
	result.PerSecond = float64(result.Requests) / elapsed.Seconds()
	result.Bookings = float64(result.Outcomes["paid"]) / elapsed.Seconds()
	result.Reserve, result.Won, result.Lost, result.Pay = all.summary(), won.summary(), lost.summary(), paid.summary()
	err = r.pool.QueryRow(ctx, "SELECT count(*) FROM seat_instances WHERE show_id = ANY($1) AND status = 'booked'", ids).Scan(&result.SeatsSold)
	return result, err
}

// openStreams holds live seat map streams open and counts the events they get.
func (r *runner) openStreams(ctx context.Context, show int) (events *atomic.Int64, stop func(), err error) {
	events = &atomic.Int64{}
	ctx, cancel := context.WithCancel(ctx)
	var open sync.WaitGroup
	client := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 0}}
	for i := range r.streams {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet,
			fmt.Sprintf("%s/api/shows/%d/seats/stream", r.urls[i%len(r.urls)], show), nil)
		if err != nil {
			cancel()
			return nil, nil, err
		}
		response, err := client.Do(request)
		if err != nil || response.StatusCode != http.StatusOK {
			cancel()
			return nil, nil, errors.Join(err, fmt.Errorf("stream %d was refused", i))
		}
		open.Go(func() {
			defer response.Body.Close()
			buffer := make([]byte, 16<<10)
			for {
				n, err := response.Body.Read(buffer)
				events.Add(int64(bytes.Count(buffer[:n], []byte("event: seats"))))
				if err != nil {
					return
				}
			}
		})
	}
	return events, func() {
		time.Sleep(200 * time.Millisecond) // Let the last events arrive.
		cancel()
		open.Wait()
	}, nil
}

type raceReport struct {
	Racers   int     `json:"racers"`
	Winners  int     `json:"winners"`
	Rejected int     `json:"rejected"`
	Errors   int     `json:"errors"`
	Latency  latency `json:"latency"`
}

// race sends everyone at one seat at the same moment.
func (r *runner) race(ctx context.Context) (*raceReport, error) {
	show, seats, crowd, err := r.fixtures(ctx, r.racers)
	if err != nil {
		return nil, err
	}
	result := &raceReport{Racers: r.racers}
	var times samples
	var mu sync.Mutex
	var racers sync.WaitGroup
	gun := make(chan struct{})
	for _, c := range crowd {
		racers.Go(func() {
			<-gun
			status, _, took, err := r.reserve(ctx, c, show, seats[:1], "")
			times.add(took)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil && status == http.StatusOK:
				result.Winners++
			case err == nil && status == http.StatusConflict:
				result.Rejected++
			default:
				result.Errors++
			}
		})
	}
	close(gun)
	racers.Wait()
	result.Latency = times.summary()
	return result, nil
}

type readReport struct {
	Connections int     `json:"connections"`
	PerSecond   float64 `json:"requests_per_second"`
	Errors      int64   `json:"errors"`
	Latency     latency `json:"latency"`
}

func (r *runner) reads(ctx context.Context) (*readReport, error) {
	show, _, _, err := r.fixtures(ctx, 1)
	if err != nil {
		return nil, err
	}
	var times samples
	var failures atomic.Int64
	var readers sync.WaitGroup
	deadline := time.Now().Add(r.readFor)
	started := time.Now()
	path := fmt.Sprintf("/api/shows/%d/seats", show)
	for range r.readers {
		readers.Go(func() {
			for time.Now().Before(deadline) && ctx.Err() == nil {
				status, _, took, err := r.call(ctx, http.MethodGet, path, nil)
				times.add(took)
				if err != nil || status != http.StatusOK {
					failures.Add(1)
				}
			}
		})
	}
	readers.Wait()
	elapsed := time.Since(started).Seconds()
	summary := times.summary()
	return &readReport{
		Connections: r.readers, PerSecond: float64(summary.Count) / elapsed, Errors: failures.Load(), Latency: summary,
	}, nil
}

// audit counts states that must never exist, over everything in the database.
func (r *runner) audit(ctx context.Context) (map[string]int, error) {
	checks := map[string]string{
		"seats_sold_twice": `SELECT count(*) FROM (
			SELECT 1 FROM reservation_seats rs JOIN reservations r ON r.id = rs.reservation_id
			WHERE r.status IN ('pending', 'confirmed', 'checked_in')
			GROUP BY rs.seat_instance_id HAVING count(*) > 1) x`,
		"seats_disagreeing_with_reservation": `SELECT count(*) FROM seat_instances si
			LEFT JOIN reservations r ON r.id = si.reservation_id
			WHERE (si.status = 'booked' AND r.status <> 'confirmed') OR (si.status = 'held' AND r.status <> 'pending')`,
		"confirmed_without_payment": `SELECT count(*) FROM reservations r WHERE r.status = 'confirmed'
			AND NOT EXISTS (SELECT 1 FROM payments p WHERE p.reservation_id = r.id AND p.status = 'captured')`,
		"payments_of_the_wrong_amount": `SELECT count(*) FROM payments p JOIN reservations r ON r.id = p.reservation_id
			WHERE p.status = 'captured' AND p.amount_paise <> r.total_amount`,
		"users_with_two_pending": `SELECT count(*) FROM (
			SELECT 1 FROM reservations WHERE status = 'pending' GROUP BY user_id HAVING count(*) > 1) x`,
		"open_transactions": `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND state LIKE 'idle in transaction%'`,
		"deadlocks": "SELECT deadlocks::int FROM pg_stat_database WHERE datname = current_database()",
	}
	results := map[string]int{}
	for name, sql := range checks {
		var n int
		if err := r.pool.QueryRow(ctx, sql).Scan(&n); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		results[name] = n
	}
	return results, nil
}
