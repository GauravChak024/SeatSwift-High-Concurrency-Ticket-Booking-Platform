package booking

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"seatswift/internal/config"
	"seatswift/internal/metrics"
	"seatswift/internal/redisx"
	"seatswift/internal/ttlcache"
)

// holds is the first layer of the reservation engine. In a flash sale most
// requests for a popular seat are going to lose, and a Lua script tells them so
// before they queue for a connection or a row lock. Postgres is still the
// authority. This layer only rejects early, and is skipped when Redis is down.
//
// Keys live apart from the data, so they can be left behind: a process can die
// between Redis and Postgres, or a release can fail during an outage. An old key
// that blocks someone is checked against Postgres and removed if the seat is
// really free. See clearStale.
type holds struct {
	redis   *redisx.Client
	metrics *metrics.Metrics
	cfg     config.Booking
	// local remembers seats other people were seen holding a moment ago, or is
	// nil. A popular seat is asked for again and again, and this answers without
	// leaving the process. Forgetting early costs one trip to Redis. Remembering
	// too long would hide a free seat, so entries live for a fraction of a second
	// and are dropped when the seat is released.
	local *ttlcache.Cache[seatRef, string]
}

type seatRef struct{ show, seat int }

func newHolds(client *redisx.Client, m *metrics.Metrics, cfg config.Booking) *holds {
	h := &holds{redis: client, metrics: m, cfg: cfg}
	if cfg.LocalTTL > 0 {
		h.local = ttlcache.New[seatRef, string](cfg.LocalTTL, 100_000)
	}
	return h
}

// takenLocally reports whether someone else was just seen holding one of these.
func (h *holds) takenLocally(show int, seats []int, userID int) bool {
	if h.local == nil {
		return false
	}
	for _, seat := range seats {
		if owner, ok := h.local.Get(seatRef{show, seat}); ok && !ownedBy(owner, userID) {
			h.metrics.SeatHolds.WithLabelValues("conflict_local").Inc()
			return true
		}
	}
	return false
}

func (h *holds) forget(show, seat int) {
	if h.local != nil {
		h.local.Delete(seatRef{show, seat})
	}
}

const (
	bookedToken     = "booked"
	bookedMarkerTTL = 24 * time.Hour
	// staleCheckEvery limits each seat to one Postgres check per interval, across
	// all instances, so the losers of a sale stay out of the database.
	staleCheckEvery = 2 * time.Second
)

// An owner is "<user>|<token>". Having the user in it answers "is this mine?"
// without a query.
func ownerOf(userID int, token string) string { return strconv.Itoa(userID) + "|" + token }

func ownedBy(owner string, userID int) bool {
	return strings.HasPrefix(owner, strconv.Itoa(userID)+"|")
}

// The {show} hash tag keeps one show's keys in one Redis Cluster slot, which
// scripts with several keys need.
func (h *holds) key(show, seat int) string {
	return h.redis.Key("hold:{", strconv.Itoa(show), "}:", strconv.Itoa(seat))
}

func (h *holds) keys(show int, seats []int) []string {
	keys := make([]string, len(seats))
	for i, seat := range seats {
		keys[i] = h.key(show, seat)
	}
	return keys
}

// Takes every seat or none. Taking a seat you already hold succeeds, so a retry
// with the same idempotency key gets through to Postgres and its first answer.
// Replies {1, newly taken} or {0, index, owner, ttl, index, owner, ttl, ...}.
var acquireScript = redis.NewScript(`
local blocked = {0}
local taken = 0
for i = 1, #KEYS do
	local owner = redis.call('GET', KEYS[i])
	if not owner then
		taken = taken + 1
	elseif owner ~= ARGV[1] then
		blocked[#blocked + 1] = i
		blocked[#blocked + 1] = owner
		blocked[#blocked + 1] = redis.call('TTL', KEYS[i])
	end
end
if #blocked > 1 then
	return blocked
end
for i = 1, #KEYS do
	redis.call('SET', KEYS[i], ARGV[1], 'EX', ARGV[2])
end
return {1, taken}
`)

// Deletes each key only while it still has the owner we expect.
const releaseExact = `
for i = 1, #KEYS do
	if redis.call('GET', KEYS[i]) == ARGV[i] then
		redis.call('DEL', KEYS[i])
	end
end
return 1
`

// Deletes each key only if it belongs to the given user, whatever the token.
const releaseByUser = `
for i = 1, #KEYS do
	local owner = redis.call('GET', KEYS[i])
	if owner and string.sub(owner, 1, string.len(ARGV[i])) == ARGV[i] then
		redis.call('DEL', KEYS[i])
	end
end
return 1
`

type blocker struct {
	seat  int
	owner string
	ttl   time.Duration
}

type holdResult struct {
	// skipped means Redis had no say, and Postgres has to do all the work.
	skipped bool
	// newly counts seats that were not already held by this owner.
	newly   int
	blocked []blocker
}

func (r holdResult) conflict() bool { return len(r.blocked) > 0 }

func (r holdResult) blockedByUser(userID int) bool {
	for _, b := range r.blocked {
		if ownedBy(b.owner, userID) {
			return true
		}
	}
	return false
}

func (h *holds) acquire(ctx context.Context, show int, seats []int, owner string) holdResult {
	if !h.cfg.FastPath {
		return holdResult{skipped: true}
	}

	var reply []any
	if !h.redis.Try(ctx, "seat hold", func(ctx context.Context, rdb *redis.Client) (err error) {
		reply, err = acquireScript.Run(ctx, rdb, h.keys(show, seats), owner, int(h.cfg.HoldTTL.Seconds())).Slice()
		return err
	}) {
		h.metrics.SeatHolds.WithLabelValues("skipped").Inc()
		return holdResult{skipped: true}
	}

	if reply[0].(int64) == 1 {
		h.metrics.SeatHolds.WithLabelValues("acquired").Inc()
		return holdResult{newly: int(reply[1].(int64))}
	}

	h.metrics.SeatHolds.WithLabelValues("conflict").Inc()
	var r holdResult
	for i := 1; i+2 < len(reply); i += 3 {
		b := blocker{
			seat:  seats[reply[i].(int64)-1],
			owner: reply[i+1].(string),
			ttl:   time.Duration(reply[i+2].(int64)) * time.Second,
		}
		r.blocked = append(r.blocked, b)
		if h.local != nil {
			h.local.Set(seatRef{show, b.seat}, b.owner)
		}
	}
	return r
}

// release gives back seats this exact owner took.
func (h *holds) release(ctx context.Context, show int, seats []int, owner string) {
	args := make([]any, len(seats))
	for i := range args {
		args[i] = owner
	}
	h.redis.Try(context.WithoutCancel(ctx), "seat hold release", func(ctx context.Context, rdb *redis.Client) error {
		return rdb.Eval(ctx, releaseExact, h.keys(show, seats), args...).Err()
	})
}

// clearStale decides whether the keys in a request's way were left behind by a
// crash or an outage, and removes the ones that were. It reports whether nothing
// is in the way any more.
//
// A young key is never questioned. Its owner may still be inside a Postgres
// transaction, where the seat would wrongly look free.
func (h *holds) clearStale(
	ctx context.Context, show int, blocked []blocker,
	freeSeats func(context.Context, int, []int) (map[int]bool, error),
) bool {
	seats := make([]int, len(blocked))
	for i, b := range blocked {
		age := h.cfg.HoldTTL - b.ttl
		if !strings.HasSuffix(b.owner, "|"+bookedToken) && age < h.cfg.StaleAfter {
			return false
		}
		seats[i] = b.seat
	}

	if !h.claimCheck(ctx, show, seats) {
		return false
	}
	free, err := freeSeats(ctx, show, seats)
	if err != nil || len(free) == 0 {
		return false
	}

	var keys []string
	var owners []any
	for _, b := range blocked {
		if free[b.seat] {
			keys = append(keys, h.key(show, b.seat))
			owners = append(owners, b.owner)
		}
	}
	cleared := h.redis.Try(ctx, "stale hold release", func(ctx context.Context, rdb *redis.Client) error {
		return rdb.Eval(ctx, releaseExact, keys, owners...).Err()
	})
	if !cleared {
		return false
	}
	h.metrics.SeatHolds.WithLabelValues("stale_cleared").Add(float64(len(keys)))
	for seat := range free {
		h.forget(show, seat)
	}
	return len(keys) == len(blocked)
}

func (h *holds) claimCheck(ctx context.Context, show int, seats []int) (claimed bool) {
	var claims []*redis.BoolCmd
	ok := h.redis.Try(ctx, "stale hold check", func(ctx context.Context, rdb *redis.Client) error {
		_, err := rdb.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, seat := range seats {
				key := h.redis.Key("hold-check:{", strconv.Itoa(show), "}:", strconv.Itoa(seat))
				claims = append(claims, pipe.SetNX(ctx, key, "1", staleCheckEvery))
			}
			return nil
		})
		return err
	})
	for _, c := range claims {
		claimed = claimed || c.Val()
	}
	return ok && claimed
}

// markBookedIn leaves a marker on sold seats, so later requests for them are
// still rejected in Redis. That is the common case once a show sells out.
func (h *holds) markBookedIn(ctx context.Context, pipe redis.Pipeliner, c Change) {
	pipe.Set(ctx, h.key(c.Show, c.Seat), ownerOf(c.User, bookedToken), bookedMarkerTTL)
}

// releaseIn clears seats Postgres has just freed. It compares the user, because
// a lapsed hold may have expired here already and been taken by someone else.
func (h *holds) releaseIn(ctx context.Context, pipe redis.Pipeliner, show int, changes []Change) {
	keys := make([]string, len(changes))
	users := make([]any, len(changes))
	for i, c := range changes {
		keys[i] = h.key(show, c.Seat)
		users[i] = ownerOf(c.User, "")
	}
	pipe.Eval(ctx, releaseByUser, keys, users...)
}
