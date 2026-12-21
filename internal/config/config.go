// Package config parses the environment once, at startup. A bad deployment
// fails on boot with every problem listed, not at the first request that needs
// a missing value.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	Development = "development"
	Test        = "test"
	Production  = "production"
)

type Config struct {
	Env             string
	LogLevel        slog.Level
	HTTPAddr        string
	AdminAddr       string
	RequestTimeout  time.Duration
	ShutdownTimeout time.Duration
	// DrainDelay keeps serving after readiness has gone false, so a load
	// balancer notices before connections start being refused.
	DrainDelay time.Duration

	// TrustedProxies is how many of our own proxies sit in front.
	TrustedProxies int
	AllowedOrigins []string
	MetricsToken   string
	// StatusCacheTTL is how long one answer on the public status page is reused.
	StatusCacheTTL time.Duration

	DB        DB
	Redis     Redis
	Auth      Auth
	Mail      Mail
	RateLimit RateLimit
	Catalog   Catalog
	Booking   Booking
	Payment   Payment
	Worker    Worker
	Realtime  Realtime
}

type DB struct {
	URL      string
	MaxConns int
	// MinConns are kept open, so the first seconds of a sale don't go on
	// connecting.
	MinConns       int
	AcquireTimeout time.Duration
	QueryTimeout   time.Duration
	// MaxQueue caps how many callers may wait for a connection at once.
	MaxQueue int
}

type Redis struct {
	Addr     string
	Password string
	DB       int
	PoolSize int
	// Timeout covers one command, including waiting for a connection.
	Timeout time.Duration
	// Prefix goes in front of every key and channel.
	Prefix string
}

type Auth struct {
	JWTSecret       string
	TokenTTL        time.Duration
	BcryptCost      int
	SessionCacheTTL time.Duration
	OTP             OTP
}

type OTP struct {
	TTL            time.Duration
	MaxAttempts    int
	Lockout        time.Duration
	ResendCooldown time.Duration
}

const (
	MailSMTP = "smtp"
	MailLog  = "log"
)

type Mail struct {
	Transport  string
	Host       string
	Port       int
	User       string
	Password   string
	FromName   string
	FromEmail  string
	AllowTLS12 bool
}

type RateLimit struct {
	Enabled    bool
	API        int
	APIWindow  time.Duration
	Auth       int
	AuthWindow time.Duration
}

type Catalog struct {
	TMDBKey      string
	TMDBBaseURL  string
	RefreshEvery time.Duration
}

type Booking struct {
	HoldTTL            time.Duration
	MaxSeatsPerBooking int
	MaxSeatsPerShow    int
	// WindowDays is how many days ahead can be booked. 0 means only today.
	WindowDays int
	// FastPath off makes Postgres decide everything. It exists to measure what
	// the Redis layer is worth.
	FastPath bool
	// LocalTTL is how long a process remembers that a seat was taken, so it can
	// refuse the next request for it without asking Redis. Zero turns that off.
	LocalTTL time.Duration
	// StaleAfter is the age at which a hold in someone's way gets checked. It has
	// to outlast the slowest reservation: a transaction that starts just before
	// the request deadline and then uses its whole query deadline.
	StaleAfter time.Duration
	// RemindBefore is how long before the show the reminder email goes out.
	RemindBefore time.Duration
	// CheckInWindow is how long before the show the gate opens.
	CheckInWindow time.Duration
	// Currency is what a payment has to be in to be accepted.
	Currency string
}

type Worker struct {
	// Enabled runs the workers inside the API process. Turn it off to run them
	// separately with "seatswift worker".
	Enabled     bool
	Concurrency int
	// DBConns is a pool of its own, so a sale can't starve refunds and emails.
	DBConns int
	Poll    time.Duration
	// Lease is how long a claimed job belongs to its worker. If the worker dies,
	// nobody else touches the job until it runs out.
	Lease        time.Duration
	JobTimeout   time.Duration
	DrainTimeout time.Duration
	ExpiryEvery  time.Duration
}

type Realtime struct {
	MaxClients int
	// Buffer is how many events a slow browser may fall behind before it is
	// disconnected and made to start again.
	Buffer    int
	Heartbeat time.Duration
}

type Payment struct {
	StripeSecretKey      string
	StripePublishableKey string
	WebhookSecret        string
	Currency             string
	// Timeout covers one call including its retries.
	Timeout time.Duration
	Retries int
	// StripeBaseURL points somewhere else in tests.
	StripeBaseURL string
}

const (
	devJWTSecret    = "dev-only-secret-change-me-dev-only-secret"
	minSecretLength = 32
)

func (c Config) IsProduction() bool { return c.Env == Production }

// Load reads settings through getenv, so tests don't touch the process
// environment.
func Load(getenv func(string) string) (Config, error) {
	e := &env{get: getenv}

	c := Config{
		Env:             e.oneOf("APP_ENV", Development, Development, Test, Production),
		LogLevel:        e.level("LOG_LEVEL", slog.LevelInfo),
		HTTPAddr:        e.str("HTTP_ADDR", ":3000"),
		AdminAddr:       e.str("ADMIN_ADDR", "127.0.0.1:6060"),
		RequestTimeout:  e.duration("REQUEST_TIMEOUT", 10*time.Second),
		ShutdownTimeout: e.duration("SHUTDOWN_TIMEOUT", 15*time.Second),
		DrainDelay:      e.duration("DRAIN_DELAY", 0),
		DB: DB{
			URL:            e.str("DATABASE_URL", "postgres://postgres:password@localhost:5432/seatswift"),
			MaxConns:       e.int("DB_MAX_CONNS", 20, 1),
			MinConns:       e.int("DB_MIN_CONNS", 10, 0),
			AcquireTimeout: e.duration("DB_ACQUIRE_TIMEOUT", 2*time.Second),
			QueryTimeout:   e.duration("DB_QUERY_TIMEOUT", 8*time.Second),
			MaxQueue:       e.int("DB_MAX_QUEUE", 2000, 1),
		},
		TrustedProxies: e.int("TRUSTED_PROXIES", 0, 0),
		AllowedOrigins: strings.Split(e.str("ALLOWED_ORIGINS", "http://localhost:8080"), ","),
		MetricsToken:   e.str("METRICS_TOKEN", ""),
		StatusCacheTTL: e.duration("STATUS_CACHE_TTL", 5*time.Second),
		Redis: Redis{
			Addr:     e.str("REDIS_ADDR", "localhost:6379"),
			Password: e.str("REDIS_PASSWORD", ""),
			DB:       e.int("REDIS_DB", 0, 0),
			PoolSize: e.int("REDIS_POOL_SIZE", 100, 1),
			Timeout:  e.duration("REDIS_TIMEOUT", 250*time.Millisecond),
			Prefix:   e.str("REDIS_PREFIX", "ss:"),
		},
		Auth: Auth{
			JWTSecret:       e.str("JWT_SECRET", devJWTSecret),
			TokenTTL:        e.duration("JWT_TTL", 7*24*time.Hour),
			BcryptCost:      e.int("BCRYPT_COST", 12, 4),
			SessionCacheTTL: e.duration("SESSION_CACHE_TTL", 2*time.Second),
			OTP: OTP{
				TTL:            e.duration("OTP_TTL", 10*time.Minute),
				MaxAttempts:    e.int("OTP_MAX_ATTEMPTS", 3, 1),
				Lockout:        e.duration("OTP_LOCKOUT", 15*time.Minute),
				ResendCooldown: e.duration("OTP_RESEND_COOLDOWN", time.Minute),
			},
		},
		Mail: Mail{
			Transport:  e.oneOf("MAIL_TRANSPORT", MailLog, MailSMTP, MailLog),
			Host:       e.str("SMTP_HOST", "smtp.gmail.com"),
			Port:       e.int("SMTP_PORT", 587, 1),
			User:       e.str("SMTP_USER", ""),
			Password:   e.str("SMTP_PASSWORD", ""),
			FromName:   e.str("SMTP_FROM_NAME", "SeatSwift"),
			FromEmail:  e.str("SMTP_FROM_EMAIL", "noreply@seatswift.com"),
			AllowTLS12: e.bool("SMTP_ALLOW_TLS12", false),
		},
		RateLimit: RateLimit{
			Enabled:    e.bool("RATE_LIMIT_ENABLED", true),
			API:        e.int("RATE_LIMIT_API", 300, 1),
			APIWindow:  e.duration("RATE_LIMIT_API_WINDOW", time.Minute),
			Auth:       e.int("RATE_LIMIT_AUTH", 10, 1),
			AuthWindow: e.duration("RATE_LIMIT_AUTH_WINDOW", time.Minute),
		},
		Catalog: Catalog{
			TMDBKey:      e.str("TMDB_API_KEY", ""),
			TMDBBaseURL:  e.str("TMDB_BASE_URL", "https://api.themoviedb.org/3"),
			RefreshEvery: e.duration("MOVIE_REFRESH_EVERY", 14*24*time.Hour),
		},
		Booking: Booking{
			HoldTTL:            e.duration("HOLD_TTL", 10*time.Minute),
			MaxSeatsPerBooking: e.int("MAX_SEATS_PER_BOOKING", 10, 1),
			MaxSeatsPerShow:    e.int("MAX_SEATS_PER_SHOW", 75, 1),
			WindowDays:         e.int("BOOKING_WINDOW_DAYS", 0, 0),
			FastPath:           e.bool("SEAT_HOLD_FAST_PATH", true),
			LocalTTL:           e.duration("SEAT_HOLD_LOCAL_TTL", 500*time.Millisecond),
			StaleAfter:         e.duration("SEAT_HOLD_STALE_AFTER", 20*time.Second),
			RemindBefore:       e.duration("REMIND_BEFORE", 30*time.Minute),
			CheckInWindow:      e.duration("CHECK_IN_WINDOW", 30*time.Minute),
			Currency:           strings.ToLower(e.str("PAYMENT_CURRENCY", "inr")),
		},
		Worker: Worker{
			Enabled:      e.bool("RUN_WORKERS", true),
			Concurrency:  e.int("WORKER_CONCURRENCY", 16, 1),
			DBConns:      e.int("WORKER_DB_CONNS", 6, 3),
			Poll:         e.duration("OUTBOX_POLL", time.Second),
			Lease:        e.duration("OUTBOX_LEASE", time.Minute),
			JobTimeout:   e.duration("OUTBOX_JOB_TIMEOUT", 30*time.Second),
			DrainTimeout: e.duration("OUTBOX_DRAIN_TIMEOUT", 10*time.Second),
			ExpiryEvery:  e.duration("EXPIRY_EVERY", 15*time.Second),
		},
		Realtime: Realtime{
			MaxClients: e.int("STREAM_MAX_CLIENTS", 10_000, 1),
			Buffer:     e.int("STREAM_BUFFER", 64, 1),
			Heartbeat:  e.duration("STREAM_HEARTBEAT", 20*time.Second),
		},
		Payment: Payment{
			StripeSecretKey:      e.str("STRIPE_SECRET_KEY", ""),
			StripePublishableKey: e.str("STRIPE_PUBLISHABLE_KEY", ""),
			WebhookSecret:        e.str("STRIPE_WEBHOOK_SECRET", ""),
			Currency:             strings.ToLower(e.str("PAYMENT_CURRENCY", "inr")),
			Timeout:              e.duration("STRIPE_TIMEOUT", 8*time.Second),
			Retries:              e.int("STRIPE_RETRIES", 2, 0),
			StripeBaseURL:        e.str("STRIPE_BASE_URL", ""),
		},
	}

	if c.Booking.StaleAfter <= c.RequestTimeout+c.DB.QueryTimeout {
		e.fail("SEAT_HOLD_STALE_AFTER", "must be longer than REQUEST_TIMEOUT plus DB_QUERY_TIMEOUT")
	}
	if c.Worker.Lease <= c.Worker.JobTimeout+10*time.Second {
		e.fail("OUTBOX_LEASE", "must be at least 10s longer than OUTBOX_JOB_TIMEOUT, or a slow job runs twice")
	}
	if c.Booking.HoldTTL <= c.Booking.StaleAfter {
		e.fail("HOLD_TTL", "must be longer than SEAT_HOLD_STALE_AFTER")
	}
	if c.IsProduction() {
		e.require("DATABASE_URL")
		e.require("STRIPE_SECRET_KEY")
		e.require("STRIPE_PUBLISHABLE_KEY")
		e.require("STRIPE_WEBHOOK_SECRET")
		if len(e.get("JWT_SECRET")) < minSecretLength {
			e.fail("JWT_SECRET", fmt.Sprintf("must be set in production, with at least %d characters", minSecretLength))
		}
	}

	if len(e.errs) > 0 {
		return Config{}, fmt.Errorf("invalid configuration:\n%w", errors.Join(e.errs...))
	}
	return c, nil
}

// env collects every problem instead of stopping at the first.
type env struct {
	get  func(string) string
	errs []error
}

// Values are never echoed: some of them are secrets.
func (e *env) fail(key, problem string) {
	e.errs = append(e.errs, fmt.Errorf("  %s: %s", key, problem))
}

func (e *env) str(key, fallback string) string {
	if v := strings.TrimSpace(e.get(key)); v != "" {
		return v
	}
	return fallback
}

func (e *env) require(key string) {
	if strings.TrimSpace(e.get(key)) == "" {
		e.fail(key, "must be set in production")
	}
}

func (e *env) oneOf(key, fallback string, allowed ...string) string {
	v := e.str(key, fallback)
	for _, a := range allowed {
		if v == a {
			return v
		}
	}
	e.fail(key, "must be one of "+strings.Join(allowed, ", "))
	return fallback
}

func (e *env) int(key string, fallback, minimum int) int {
	v := e.str(key, "")
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < minimum {
		e.fail(key, fmt.Sprintf("must be a whole number, at least %d", minimum))
		return fallback
	}
	return n
}

func (e *env) bool(key string, fallback bool) bool {
	switch e.str(key, "") {
	case "":
		return fallback
	case "true":
		return true
	case "false":
		return false
	}
	e.fail(key, "must be true or false")
	return fallback
}

func (e *env) duration(key string, fallback time.Duration) time.Duration {
	v := e.str(key, "")
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		e.fail(key, "must be a duration such as 500ms or 10s")
		return fallback
	}
	return d
}

func (e *env) level(key string, fallback slog.Level) slog.Level {
	var level slog.Level
	if v := e.str(key, ""); v == "" {
		return fallback
	} else if err := level.UnmarshalText([]byte(v)); err != nil {
		e.fail(key, "must be debug, info, warn or error")
		return fallback
	}
	return level
}

// WithDotEnv layers a .env file under the real environment, which always wins.
// A missing file is fine: containers don't have one.
func WithDotEnv(path string, getenv func(string) string) func(string) string {
	file, err := os.Open(path)
	if err != nil {
		return getenv
	}
	defer file.Close()

	values := map[string]string{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if key, value, ok := strings.Cut(line, "="); ok {
			values[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}

	return func(key string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return values[key]
	}
}
