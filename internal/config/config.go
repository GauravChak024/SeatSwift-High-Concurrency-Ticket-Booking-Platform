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

	DB DB
}

type DB struct {
	URL            string
	MaxConns       int
	AcquireTimeout time.Duration
	QueryTimeout   time.Duration
	// MaxQueue caps how many callers may wait for a connection at once.
	MaxQueue int
}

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
			AcquireTimeout: e.duration("DB_ACQUIRE_TIMEOUT", 2*time.Second),
			QueryTimeout:   e.duration("DB_QUERY_TIMEOUT", 8*time.Second),
			MaxQueue:       e.int("DB_MAX_QUEUE", 2000, 1),
		},
	}

	if c.IsProduction() {
		e.require("DATABASE_URL")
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
