package testkit

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"seatswift/internal/app"
	"seatswift/internal/config"
	"seatswift/internal/mail"
	"seatswift/internal/postgres"
)

// RedisConfig gives a test its own key prefix on the shared server.
func RedisConfig(t testing.TB) config.Redis {
	t.Helper()
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_REDIS_ADDR must be set in CI")
		}
		t.Skip("TEST_REDIS_ADDR is not set, see docker-compose.yml")
	}
	return config.Redis{
		Addr: addr, PoolSize: 50, Timeout: 2 * time.Second,
		Prefix: "t:" + strings.ToLower(rand.Text())[:12] + ":",
	}
}

// Config is a working configuration on a fresh database, with rate limiting off
// and cheap password hashing.
func Config(t testing.TB) config.Config {
	t.Helper()
	cfg, err := config.Load(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg.Env = config.Test
	cfg.HTTPAddr, cfg.AdminAddr = "127.0.0.1:0", "127.0.0.1:0"
	cfg.DB = DBConfig(Database(t))
	cfg.Redis = RedisConfig(t)
	cfg.RateLimit.Enabled = false
	cfg.StatusCacheTTL = 0
	cfg.Auth.BcryptCost = 4
	// "In two hours" is tomorrow when the tests run late in the evening.
	cfg.Booking.WindowDays = 1
	cfg.Payment.StripeSecretKey = "sk_test_fake"
	cfg.Payment.StripePublishableKey = "pk_test_fake"
	cfg.Payment.WebhookSecret = "whsec_test"
	cfg.Payment.Retries = 0
	return cfg
}

// App is the real application with only external services replaced.
type App struct {
	*app.App
	T     testing.TB
	Cfg   config.Config
	DB    *postgres.DB
	Redis *redis.Client
	Mail  *mail.Outbox
	// Stripe is nil if the test brought its own configuration.
	Stripe *Stripe
}

// New starts an app. Functions in tweak adjust the configuration first.
func New(t testing.TB, tweak ...func(*config.Config)) *App {
	t.Helper()
	cfg := Config(t)
	stripe := NewStripe(t)
	cfg.Payment.StripeBaseURL = stripe.URL
	for _, f := range tweak {
		f(&cfg)
	}
	a := Start(t, cfg)
	a.Stripe = stripe
	return a
}

// Start runs an app on cfg. Two apps on one cfg behave like two instances
// behind a load balancer.
func Start(t testing.TB, cfg config.Config) *App {
	t.Helper()
	a := &App{T: t, Cfg: cfg, Mail: &mail.Outbox{}}

	var err error
	a.App, err = app.New(cfg, slog.New(slog.DiscardHandler), app.WithMailer(a.Mail))
	if err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithCancel(context.Background())
	var listeners sync.WaitGroup
	listeners.Go(func() { a.Listen(ctx) })
	t.Cleanup(func() {
		stop()
		listeners.Wait()
		a.Close()
	})

	// Separate connections, so a test can look without competing for the app's.
	inspect := DBConfig(cfg.DB.URL)
	inspect.MaxConns = 4
	a.DB = OpenDB(t, inspect)
	a.Redis = redis.NewClient(&redis.Options{Addr: cfg.Redis.Addr})
	t.Cleanup(func() { _ = a.Redis.Close() })
	return a
}

type Response struct {
	t      testing.TB
	Status int
	Header http.Header
	Raw    []byte
}

// JSON decodes the body. Nested values come out as map[string]any.
func (r Response) JSON() map[string]any {
	r.t.Helper()
	var value map[string]any
	if err := json.Unmarshal(r.Raw, &value); err != nil {
		r.t.Fatalf("response is not JSON: %v\n%s", err, r.Raw)
	}
	return value
}

func (r Response) Code() string {
	code, _ := r.JSON()["code"].(string)
	return code
}

// Want fails the test unless the status, and optionally the error code, match.
func (r Response) Want(status int, code ...string) Response {
	r.t.Helper()
	if r.Status != status {
		r.t.Fatalf("status = %d, want %d\n%s", r.Status, status, r.Raw)
	}
	if len(code) > 0 && r.Code() != code[0] {
		r.t.Fatalf("code = %q, want %q\n%s", r.Code(), code[0], r.Raw)
	}
	return r
}

// Do sends one request through the full middleware stack. headers are pairs.
func (a *App) Do(method, path, token string, payload any, headers ...string) Response {
	a.T.Helper()
	var requestBody string
	switch p := payload.(type) {
	case nil:
	case string:
		requestBody = p
	default:
		raw, err := json.Marshal(p)
		if err != nil {
			a.T.Fatal(err)
		}
		requestBody = string(raw)
	}

	r := httptest.NewRequest(method, path, strings.NewReader(requestBody))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	return Response{t: a.T, Status: w.Code, Header: w.Header(), Raw: w.Body.Bytes()}
}

func (a *App) Get(path, token string, headers ...string) Response {
	a.T.Helper()
	return a.Do(http.MethodGet, path, token, nil, headers...)
}

func (a *App) Post(path, token string, payload any, headers ...string) Response {
	a.T.Helper()
	return a.Do(http.MethodPost, path, token, payload, headers...)
}

// Map is shorthand for a JSON object.
type Map = map[string]any

func (a *App) Exec(sql string, args ...any) {
	a.T.Helper()
	if _, err := a.DB.Exec(context.Background(), sql, args...); err != nil {
		a.T.Fatalf("%s: %v", sql, err)
	}
}

// One reads a single row into dest.
func (a *App) One(sql string, args []any, dest ...any) {
	a.T.Helper()
	err := a.DB.Run(context.Background(), func(ctx context.Context, q postgres.Querier) error {
		return q.QueryRow(ctx, sql, args...).Scan(dest...)
	})
	if err != nil {
		a.T.Fatalf("%s: %v", sql, err)
	}
}

func (a *App) Count(sql string, args ...any) (n int) {
	a.T.Helper()
	a.One(sql, args, &n)
	return n
}

type User struct {
	ID    int
	Email string
	Token string
}

var userCounter atomic.Int64

// User creates an account directly, skipping the signup flow.
func (a *App) User(role ...string) User {
	a.T.Helper()
	u := User{Email: fmt.Sprintf("user%d@example.test", userCounter.Add(1))}
	assigned := "user"
	if len(role) > 0 {
		assigned = role[0]
	}
	a.One("INSERT INTO users (email, name, role) VALUES ($1, 'Test User', $2) RETURNING id", []any{u.Email, assigned}, &u.ID)

	var err error
	if u.Token, err = a.Auth().IssueToken(u.ID, 0); err != nil {
		a.T.Fatal(err)
	}
	return u
}

func (a *App) Users(n int) []User {
	users := make([]User, n)
	for i := range users {
		users[i] = a.User()
	}
	return users
}
