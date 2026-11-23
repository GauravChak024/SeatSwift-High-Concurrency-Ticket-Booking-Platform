// Package redisx wraps the Redis client with a deadline per command and a
// circuit breaker.
//
// Redis makes SeatSwift faster but never decides who owns a seat, so every
// caller has to be ready for ErrUnavailable. Failing fast must cover silence as
// well as errors: a partitioned Redis refuses nothing, it just never answers.
package redisx

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"

	"seatswift/internal/breaker"
	"seatswift/internal/config"
)

var ErrUnavailable = errors.New("redis: unavailable")

const (
	failuresToOpen = 5
	cooldown       = 3 * time.Second
)

type Client struct {
	rdb     *redis.Client
	breaker *breaker.Breaker
	timeout time.Duration
	prefix  string
	log     *slog.Logger
}

// silent drops the client library's own logging. Failures are reported here,
// where they can be counted and rate-limited by the breaker.
type silent struct{}

func (silent) Printf(context.Context, string, ...any) {}

func init() { redis.SetLogger(silent{}) }

func New(cfg config.Redis, log *slog.Logger) *Client {
	c := &Client{timeout: cfg.Timeout, prefix: cfg.Prefix, log: log}
	c.breaker = breaker.New(failuresToOpen, cooldown, func(s breaker.State) {
		log.Warn("redis breaker changed", "state", s.String())
	})
	c.rdb = redis.NewClient(&redis.Options{
		Addr:                  cfg.Addr,
		Password:              cfg.Password,
		DB:                    cfg.DB,
		PoolSize:              cfg.PoolSize,
		DialTimeout:           time.Second,
		ContextTimeoutEnabled: true,
		// Retrying inside the client would spend the whole deadline on a dead
		// server. The breaker decides when it's worth trying again.
		MaxRetries:               -1,
		DialerRetries:            1,
		DisableIdentity:          true,
		MaintNotificationsConfig: &maintnotifications.Config{Mode: maintnotifications.ModeDisabled},
	})
	return c
}

// Key adds the deployment's prefix, so environments can share a server.
func (c *Client) Key(parts ...string) string { return c.prefix + strings.Join(parts, "") }

// Do runs one operation under the command deadline. It returns ErrUnavailable,
// possibly wrapping a cause, whenever Redis can't be used. redis.Nil and errors
// Redis itself replied with are passed through: the server is fine.
func (c *Client) Do(ctx context.Context, op func(context.Context, *redis.Client) error) error {
	done, ok := c.breaker.Allow()
	if !ok {
		return ErrUnavailable
	}
	outcome := breaker.Failure
	defer func() { done(outcome) }() // Deferred, so a panic still gives back the probe.

	opCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	err := op(opCtx, c.rdb)

	_, replied := errors.AsType[redis.Error](err)
	switch {
	case err == nil, replied:
		outcome = breaker.Success
		return err
	case ctx.Err() != nil:
		outcome = breaker.Inconclusive
		return err
	default:
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
}

// Try is Do for work that is only an optimisation. It reports whether the
// operation succeeded, and logs a failure instead of returning it.
func (c *Client) Try(ctx context.Context, what string, op func(context.Context, *redis.Client) error) bool {
	err := c.Do(ctx, op)
	if err == nil {
		return true
	}
	// While the breaker is open this would log once per request.
	if err != ErrUnavailable && !errors.Is(err, redis.Nil) && ctx.Err() == nil { //nolint:errorlint // only the bare sentinel means "skipped"
		c.log.WarnContext(ctx, "redis operation failed", "op", what, "err", err)
	}
	return false
}

func (c *Client) Ping(ctx context.Context) error {
	return c.Do(ctx, func(ctx context.Context, rdb *redis.Client) error { return rdb.Ping(ctx).Err() })
}

func (c *Client) Close() { _ = c.rdb.Close() }

// Subscribe listens on every channel that starts with prefix until ctx ends.
// The library reconnects by itself. Pub/Sub keeps nothing for an absent
// subscriber, so onReady runs after each (re)subscription, to let the caller
// catch up on whatever it missed.
func (c *Client) Subscribe(ctx context.Context, prefix string, onReady func(), onMessage func(channel, payload string)) {
	full := c.Key(prefix)
	pubsub := c.rdb.PSubscribe(ctx, full+"*")
	defer pubsub.Close()

	events := pubsub.ChannelWithSubscriptions(
		redis.WithChannelSize(4096),
		redis.WithChannelHealthCheckInterval(3*time.Second),
	)
	for {
		select {
		case <-ctx.Done():
			return
		case event, open := <-events:
			if !open {
				return
			}
			switch e := event.(type) {
			case *redis.Subscription:
				if e.Kind == "psubscribe" {
					onReady()
				}
			case *redis.Message:
				onMessage(strings.TrimPrefix(e.Channel, full), e.Payload)
			}
		}
	}
}

// Publish sends to a channel under the same prefix rules as Subscribe.
func (c *Client) Publish(ctx context.Context, channel string, payload []byte) error {
	return c.Do(ctx, func(ctx context.Context, rdb *redis.Client) error {
		return rdb.Publish(ctx, c.Key(channel), payload).Err()
	})
}
