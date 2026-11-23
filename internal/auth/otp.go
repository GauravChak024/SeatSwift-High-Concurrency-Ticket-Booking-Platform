package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"seatswift/internal/apperr"
	"seatswift/internal/config"
	"seatswift/internal/redisx"
)

// Purpose binds a code to one use, so a signup code can't reset a password.
type Purpose string

const (
	PurposeSignup        Purpose = "signup"
	PurposePasswordReset Purpose = "password reset"
	PurposeEmailChange   Purpose = "email change"
)

// OTPs keeps one-time codes in Redis with a TTL. Only an HMAC is stored, so
// reading Redis doesn't reveal a live code.
type OTPs struct {
	redis  *redisx.Client
	cfg    config.OTP
	secret []byte
}

// NewOTPs derives its own key from secret, so the token-signing key is never
// used for a second purpose.
func NewOTPs(client *redisx.Client, cfg config.OTP, secret string) *OTPs {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("seatswift one-time codes"))
	return &OTPs{redis: client, cfg: cfg, secret: mac.Sum(nil)}
}

// One script, because separate read and increment steps would let parallel
// guesses all count as the first attempt.
var verifyOTP = redis.NewScript(`
if redis.call('EXISTS', KEYS[3]) == 1 then
	return {'locked', redis.call('TTL', KEYS[3])}
end
local stored = redis.call('GET', KEYS[1])
if not stored then
	return {'missing', 0}
end
if stored == ARGV[1] then
	redis.call('DEL', KEYS[1], KEYS[2])
	return {'ok', 0}
end
local attempts = redis.call('INCR', KEYS[2])
redis.call('EXPIRE', KEYS[2], ARGV[4])
if attempts >= tonumber(ARGV[2]) then
	redis.call('SET', KEYS[3], '1', 'EX', ARGV[3])
	redis.call('DEL', KEYS[1], KEYS[2])
	return {'locked', tonumber(ARGV[3])}
end
return {'wrong', tonumber(ARGV[2]) - attempts}
`)

func (o *OTPs) key(p Purpose, email, part string) string {
	return o.redis.Key("otp:{", string(p), ":", email, "}:", part)
}

func (o *OTPs) digest(p Purpose, email, code string) string {
	mac := hmac.New(sha256.New, o.secret)
	fmt.Fprintf(mac, "%s:%s:%s", p, email, code)
	return hex.EncodeToString(mac.Sum(nil))
}

// Codes exist only in Redis, so without it this feature has to say no. It is
// the one place where Redis being down is visible to a user.
func unavailable(err error) error {
	if errors.Is(err, redisx.ErrUnavailable) {
		return apperr.Unavailable("SERVICE_UNAVAILABLE", "Verification codes are temporarily unavailable. Please try again shortly.")
	}
	return err
}

func minutes(d time.Duration) int { return int(math.Ceil(d.Minutes())) }

func (o *OTPs) Create(ctx context.Context, p Purpose, email string) (string, error) {
	var locked, cooling time.Duration
	var claimed bool
	err := o.redis.Do(ctx, func(ctx context.Context, rdb *redis.Client) (err error) {
		if locked, err = rdb.TTL(ctx, o.key(p, email, "lockout")).Result(); err != nil || locked > 0 {
			return err
		}
		cooldown := o.key(p, email, "cooldown")
		claimed, err = rdb.SetNX(ctx, cooldown, "1", o.cfg.ResendCooldown).Result()
		if err == nil && !claimed {
			cooling, err = rdb.TTL(ctx, cooldown).Result()
		}
		return err
	})
	switch {
	case err != nil:
		return "", unavailable(err)
	case locked > 0:
		return "", apperr.TooMany("OTP_LOCKED", fmt.Sprintf("Too many failed attempts. Please try again after %d minute(s).", minutes(locked)))
	case !claimed:
		return "", apperr.TooMany("OTP_COOLDOWN", fmt.Sprintf("Please wait %d seconds before requesting another OTP.", int(cooling.Seconds())))
	}

	n, err := rand.Int(rand.Reader, big.NewInt(900_000))
	if err != nil {
		return "", err
	}
	code := strconv.FormatInt(n.Int64()+100_000, 10)

	err = o.redis.Do(ctx, func(ctx context.Context, rdb *redis.Client) error {
		_, err := rdb.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			pipe.Set(ctx, o.key(p, email, "code"), o.digest(p, email, code), o.cfg.TTL)
			pipe.Del(ctx, o.key(p, email, "attempts"))
			return nil
		})
		return err
	})
	return code, unavailable(err)
}

func (o *OTPs) Verify(ctx context.Context, p Purpose, email, code string) error {
	var reply []any
	err := o.redis.Do(ctx, func(ctx context.Context, rdb *redis.Client) (err error) {
		reply, err = verifyOTP.Run(ctx, rdb,
			[]string{o.key(p, email, "code"), o.key(p, email, "attempts"), o.key(p, email, "lockout")},
			o.digest(p, email, code), o.cfg.MaxAttempts, int(o.cfg.Lockout.Seconds()), int(o.cfg.TTL.Seconds()),
		).Slice()
		return err
	})
	if err != nil {
		return unavailable(err)
	}

	value, _ := reply[1].(int64)
	switch reply[0] {
	case "ok":
		return nil
	case "locked":
		wait := minutes(time.Duration(value) * time.Second)
		return apperr.BadRequest("OTP_INVALID", fmt.Sprintf("Too many failed attempts. Please try again after %d minute(s).", wait)).With("attemptsLeft", 0)
	case "wrong":
		return apperr.BadRequest("OTP_INVALID", fmt.Sprintf("Invalid OTP. %d attempt(s) remaining.", value)).With("attemptsLeft", value)
	default:
		return apperr.BadRequest("OTP_INVALID", "OTP has expired or does not exist. Please request a new one.")
	}
}
