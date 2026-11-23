// Package ratelimit counts requests in Redis, so a limit holds across every API
// instance.
package ratelimit

import (
	"context"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"seatswift/internal/redisx"
)

// A sliding window estimated from two fixed ones: the current count, plus the
// previous count scaled by how much of that window still overlaps. A plain fixed
// window lets a caller burst twice the limit across a boundary, and an exact log
// of timestamps costs memory for every request.
var hit = redis.NewScript(`
local current = tonumber(redis.call('GET', KEYS[1]) or '0')
local previous = tonumber(redis.call('GET', KEYS[2]) or '0')
local limit = tonumber(ARGV[1])
local used = current + math.floor(previous * tonumber(ARGV[2]))
if used >= limit then
	return {0, 0}
end
redis.call('INCR', KEYS[1])
redis.call('PEXPIRE', KEYS[1], ARGV[3])
return {1, limit - used - 1}
`)

var undo = redis.NewScript(`
if tonumber(redis.call('GET', KEYS[1]) or '0') > 0 then
	return redis.call('DECR', KEYS[1])
end
return 0
`)

type Limiter struct {
	redis  *redisx.Client
	name   string
	limit  int
	window time.Duration
	now    func() time.Time
}

func New(client *redisx.Client, name string, limit int, window time.Duration) *Limiter {
	return &Limiter{redis: client, name: name, limit: limit, window: window, now: time.Now}
}

type Result struct {
	Allowed   bool
	Limit     int
	Remaining int
	Reset     time.Duration
	Window    time.Duration

	undoKey string
}

func (l *Limiter) key(id string, window int64) string {
	return l.redis.Key("rate:", l.name, ":{", id, "}:", strconv.FormatInt(window, 10))
}

// Hit counts one request from id. If Redis is down the request is allowed: an
// outage of the limiter shouldn't become an outage of the site.
func (l *Limiter) Hit(ctx context.Context, id string) Result {
	now := l.now()
	window := now.UnixNano() / int64(l.window)
	elapsed := time.Duration(now.UnixNano() % int64(l.window))
	overlap := 1 - float64(elapsed)/float64(l.window)

	result := Result{
		Allowed: true, Limit: l.limit, Remaining: l.limit - 1,
		Reset: l.window - elapsed, Window: l.window,
	}

	var reply []int64
	if !l.redis.Try(ctx, "rate limit", func(ctx context.Context, rdb *redis.Client) (err error) {
		reply, err = hit.Run(ctx, rdb,
			[]string{l.key(id, window), l.key(id, window-1)},
			l.limit, overlap, (2 * l.window).Milliseconds(),
		).Int64Slice()
		return err
	}) {
		return result
	}

	result.Allowed = reply[0] == 1
	result.Remaining = int(reply[1])
	if result.Allowed {
		result.undoKey = l.key(id, window)
	}
	return result
}

// Undo gives a hit back, for limits that only count failures. Counting first and
// refunding later is what stops a burst of parallel guesses from all passing a
// check that none of them had been counted against yet.
func (l *Limiter) Undo(ctx context.Context, r Result) {
	if r.undoKey == "" {
		return
	}
	l.redis.Try(ctx, "rate limit undo", func(ctx context.Context, rdb *redis.Client) error {
		return undo.Run(ctx, rdb, []string{r.undoKey}).Err()
	})
}
