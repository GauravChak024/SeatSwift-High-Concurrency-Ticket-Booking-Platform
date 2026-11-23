package httpapi_test

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"seatswift/internal/config"
	"seatswift/internal/mail"
	"seatswift/internal/testkit"
)

type Map = testkit.Map

var sixDigits = regexp.MustCompile(`\b\d{6}\b`)

// lastCode reads the one-time code out of the newest email to an address.
func lastCode(t *testing.T, a *testkit.App, to string) string {
	t.Helper()
	var code string
	testkit.Eventually(t, 3*time.Second, "a code for "+to, func() bool {
		for _, m := range a.Mail.Sent() {
			if m.To == to {
				// The stylesheet holds six-digit colours, so look past it.
				_, text, _ := strings.Cut(m.HTML, "</style>")
				code = sixDigits.FindString(text)
			}
		}
		return code != ""
	})
	return code
}

func signUp(t *testing.T, a *testkit.App, email, password string) (token string) {
	t.Helper()
	a.Post("/api/auth/signup/request-otp", "", Map{"email": email}).Want(200)
	response := a.Post("/api/auth/signup/verify", "", Map{
		"email": email, "otp": lastCode(t, a, email), "name": "New User", "password": password,
	}).Want(201)
	return response.JSON()["token"].(string)
}

func TestSignup(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)

	token := signUp(t, a, "new@example.test", "a-strong-password")
	me := a.Get("/api/auth/me", token).Want(200)
	if user := me.JSON()["user"].(Map); user["email"] != "new@example.test" || user["role"] != "user" {
		t.Errorf("unexpected user: %s", me.Raw)
	}
	if strings.Contains(string(me.Raw), "password") {
		t.Error("the response mentions a password")
	}

	a.Post("/api/auth/signup/request-otp", "", Map{"email": " NEW@Example.test "}).Want(409, "EMAIL_TAKEN")
	a.Post("/api/auth/signup/request-otp", "", Map{"email": "nonsense"}).Want(400, "VALIDATION_ERROR")
	a.Post("/api/auth/signup/verify", "", Map{
		"email": "b@example.test", "otp": "123456", "name": "B", "password": "short",
	}).Want(400, "VALIDATION_ERROR")
}

func TestOneTimeCodes(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	verify := func(email, code string) testkit.Response {
		return a.Post("/api/auth/signup/verify", "", Map{
			"email": email, "otp": code, "name": "N", "password": "a-strong-password",
		})
	}
	wrongFor := func(code string) string {
		if code == "111111" {
			return "222222"
		}
		return "111111"
	}

	t.Run("only a hash is stored", func(t *testing.T) {
		a.Post("/api/auth/signup/request-otp", "", Map{"email": "hash@example.test"}).Want(200)
		code := lastCode(t, a, "hash@example.test")
		stored, err := a.Redis.Get(context.Background(), a.Cfg.Redis.Prefix+"otp:{signup:hash@example.test}:code").Result()
		if err != nil || strings.Contains(stored, code) {
			t.Errorf("stored %q for code %s (%v)", stored, code, err)
		}
	})

	t.Run("a code works once, for one purpose", func(t *testing.T) {
		email := "once@example.test"
		a.Post("/api/auth/signup/request-otp", "", Map{"email": email}).Want(200)
		code := lastCode(t, a, email)
		a.Post("/api/auth/password/reset/confirm", "", Map{
			"email": email, "otp": code, "newPassword": "another-password",
		}).Want(400, "OTP_INVALID")
		verify(email, code).Want(201)
		verify(email, code).Want(400, "OTP_INVALID")
	})

	t.Run("resending has a cooldown", func(t *testing.T) {
		a.Post("/api/auth/signup/request-otp", "", Map{"email": "cool@example.test"}).Want(200)
		a.Post("/api/auth/signup/request-otp", "", Map{"email": "cool@example.test"}).Want(429, "OTP_COOLDOWN")
	})

	t.Run("parallel guesses are counted one by one", func(t *testing.T) {
		email := "guess@example.test"
		a.Post("/api/auth/signup/request-otp", "", Map{"email": email}).Want(200)
		code := lastCode(t, a, email)

		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() { verify(email, wrongFor(code)) })
		}
		wg.Wait()
		// Locked now, so even the right code has to fail.
		verify(email, code).Want(400, "OTP_INVALID")
	})
}

func TestLogin(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	signUp(t, a, "login@example.test", "a-strong-password")

	a.Post("/api/auth/login", "", Map{"email": "Login@Example.test", "password": "a-strong-password"}).Want(200)
	wrong := a.Post("/api/auth/login", "", Map{"email": "login@example.test", "password": "nope"}).Want(401, "INVALID_CREDENTIALS")
	unknown := a.Post("/api/auth/login", "", Map{"email": "nobody@example.test", "password": "nope"}).Want(401)
	if string(wrong.Raw) != string(unknown.Raw) {
		t.Errorf("responses differ, revealing which accounts exist:\n%s\n%s", wrong.Raw, unknown.Raw)
	}
}

func TestTokens(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	user := a.User()
	a.Get("/api/auth/me", user.Token).Want(200)

	sign := func(method jwt.SigningMethod, key any, expires time.Time) string {
		token, err := jwt.NewWithClaims(method, jwt.MapClaims{"id": user.ID, "tv": 0, "exp": expires.Unix()}).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	secret, later := []byte(a.Cfg.Auth.JWTSecret), time.Now().Add(time.Hour)

	for name, token := range map[string]string{
		"garbage":              "not.a.token",
		"expired":              sign(jwt.SigningMethodHS256, secret, time.Now().Add(-time.Minute)),
		"wrong secret":         sign(jwt.SigningMethodHS256, []byte("someone else's secret"), later),
		"alg none":             sign(jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, later),
		"an unexpected method": sign(jwt.SigningMethodHS512, secret, later),
	} {
		if r := a.Get("/api/auth/me", token); r.Status != 401 {
			t.Errorf("%s: status %d, want 401", name, r.Status)
		}
	}
	a.Get("/api/auth/me", "").Want(401, "MISSING_TOKEN")
}

func TestLogoutEndsTheSessionOnEveryInstance(t *testing.T) {
	t.Parallel()
	cfg := testkit.Config(t)
	cfg.Auth.SessionCacheTTL = time.Hour // So only the message can explain it.
	first, second := testkit.Start(t, cfg), testkit.Start(t, cfg)
	user := first.User()

	// Wait for both subscriptions, or the message has nobody to reach.
	testkit.Eventually(t, 3*time.Second, "subscribers", func() bool {
		n, _ := first.Redis.Publish(context.Background(), cfg.Redis.Prefix+"sessions:revoked:0", "").Result()
		return n == 2
	})

	first.Get("/api/auth/me", user.Token).Want(200)
	second.Get("/api/auth/me", user.Token).Want(200)
	first.Post("/api/auth/logout", user.Token, nil).Want(200)

	first.Get("/api/auth/me", user.Token).Want(401, "INVALID_TOKEN")
	testkit.Eventually(t, 3*time.Second, "the other instance to notice", func() bool {
		return second.Get("/api/auth/me", user.Token).Status == 401
	})
}

func TestADemotionAppliesWithinTheCacheTTL(t *testing.T) {
	t.Parallel()
	a := testkit.New(t, func(c *config.Config) { c.Auth.SessionCacheTTL = 50 * time.Millisecond })
	user := a.User("admin")
	a.Get("/api/auth/me", user.Token).Want(200)

	a.Exec("DELETE FROM users WHERE id = $1", user.ID)
	testkit.Eventually(t, time.Second, "the deleted account to stop working", func() bool {
		return a.Get("/api/auth/me", user.Token).Status == 401
	})
}

func TestPasswordReset(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	email := "reset@example.test"
	old := signUp(t, a, email, "the-first-password")
	sentBefore := len(a.Mail.Sent())

	known := a.Post("/api/auth/password/reset/request", "", Map{"email": email}).Want(200)
	unknown := a.Post("/api/auth/password/reset/request", "", Map{"email": "ghost@example.test"}).Want(200)
	if string(known.Raw) != string(unknown.Raw) {
		t.Error("responses differ, revealing which accounts exist")
	}
	testkit.Eventually(t, 3*time.Second, "the reset email", func() bool { return len(a.Mail.Sent()) == sentBefore+1 })

	a.Post("/api/auth/password/reset/confirm", "", Map{
		"email": email, "otp": lastCode(t, a, email), "newPassword": "the-second-password",
	}).Want(200)

	a.Get("/api/auth/me", old).Want(401)
	a.Post("/api/auth/login", "", Map{"email": email, "password": "the-first-password"}).Want(401)
	a.Post("/api/auth/login", "", Map{"email": email, "password": "the-second-password"}).Want(200)
}

func TestEmailChange(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	user, other := a.User(), a.User()

	a.Post("/api/auth/email/change/request", user.Token, Map{"newEmail": other.Email}).Want(409, "EMAIL_TAKEN")
	a.Post("/api/auth/email/change/request", user.Token, Map{"newEmail": "moved@example.test"}).Want(200)
	a.Post("/api/auth/email/change/confirm", user.Token, Map{
		"newEmail": "moved@example.test", "otp": lastCode(t, a, "moved@example.test"),
	}).Want(200)
	a.Get("/api/auth/me", user.Token).Want(401)
	if n := a.Count("SELECT count(*) FROM users WHERE id = $1 AND email = 'moved@example.test'", user.ID); n != 1 {
		t.Error("the address did not change")
	}
}

func TestEmailFailureIsReported(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	a.Mail.Fail = func(mail.Message) error { return context.DeadlineExceeded }
	a.Post("/api/auth/signup/request-otp", "", Map{"email": "x@example.test"}).Want(502, "EMAIL_FAILED")
}

func TestRateLimits(t *testing.T) {
	t.Parallel()
	a := testkit.New(t, func(c *config.Config) {
		c.TrustedProxies = 1
		c.RateLimit = config.RateLimit{Enabled: true, API: 1000, APIWindow: time.Minute, Auth: 5, AuthWindow: time.Minute}
	})
	signUp(t, a, "limited@example.test", "a-strong-password")
	login := func(password, forwarded string) testkit.Response {
		return a.Post("/api/auth/login", "", Map{"email": "limited@example.test", "password": password}, "X-Forwarded-For", forwarded)
	}

	for range 20 {
		login("a-strong-password", "10.0.0.1").Want(200) // Success is free.
	}

	var mu sync.Mutex
	statuses := map[int]int{}
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			r := login("wrong", "10.0.0.1")
			mu.Lock()
			statuses[r.Status]++
			mu.Unlock()
		})
	}
	wg.Wait()
	if statuses[401] != 5 || statuses[429] != 25 {
		t.Errorf("statuses = %v, want exactly 5 guesses through", statuses)
	}

	// The client controls everything but the last hop.
	login("wrong", "1.2.3.4, 10.0.0.1").Want(429, "RATE_LIMITED")
	login("wrong", "10.0.0.1, 10.0.0.2").Want(401)
}

// Every code sent is an email, so asking for one is charged even when it works.
func TestSendingCodesIsLimited(t *testing.T) {
	t.Parallel()
	a := testkit.New(t, func(c *config.Config) {
		c.TrustedProxies = 1
		c.RateLimit = config.RateLimit{Enabled: true, API: 1000, APIWindow: time.Minute, Auth: 3, AuthWindow: time.Minute}
	})
	send := func(path, email string) testkit.Response {
		return a.Post(path, "", Map{"email": email}, "X-Forwarded-For", "10.0.0.9")
	}
	for i := range 3 {
		send("/api/auth/signup/request-otp", fmt.Sprintf("someone%d@example.test", i)).Want(200)
	}
	send("/api/auth/signup/request-otp", "someone3@example.test").Want(429, "RATE_LIMITED")
	send("/api/auth/password/reset/request", "someone0@example.test").Want(429, "RATE_LIMITED")
	if sent := len(a.Mail.Sent()); sent != 3 {
		t.Errorf("%d emails sent, want 3", sent)
	}
}

func TestRedisOutage(t *testing.T) {
	t.Parallel()
	a := testkit.New(t, func(c *config.Config) {
		c.Redis.Addr = "127.0.0.1:1"
		c.RateLimit.Enabled = true
	})
	user := a.User()

	a.Get("/api/auth/me", user.Token).Want(200) // The limiter fails open.
	a.Post("/api/auth/signup/request-otp", "", Map{"email": "x@example.test"}).Want(503, "SERVICE_UNAVAILABLE")
	a.Post("/api/auth/logout", user.Token, nil).Want(200)
	a.Get("/api/auth/me", user.Token).Want(401)
}

func TestMalformedBodies(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	a.Post("/api/auth/login", "", "{not json").Want(400)
	a.Post("/api/auth/login", "", "").Want(400, "VALIDATION_ERROR")
	a.Post("/api/auth/login", "", `{"email":"`+strings.Repeat("a", 200<<10)+`"}`).Want(413)
}

func TestCORS(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	allowed := a.Do("OPTIONS", "/api/auth/me", "", nil, "Origin", "http://localhost:8080", "Access-Control-Request-Method", "GET").Want(204)
	if allowed.Header.Get("Access-Control-Allow-Origin") != "http://localhost:8080" {
		t.Error("the configured origin was refused")
	}
	if a.Get("/healthz", "", "Origin", "https://evil.example").Header.Get("Access-Control-Allow-Origin") != "" {
		t.Error("an unknown origin was allowed")
	}
}

func TestMetricsAccess(t *testing.T) {
	t.Parallel()
	protected := testkit.New(t, func(c *config.Config) { c.MetricsToken = "scrape-me" })
	protected.Get("/metrics", "").Want(403)
	protected.Get("/metrics", "scrape-me").Want(200)

	production := testkit.New(t, func(c *config.Config) { c.Env = config.Production })
	production.Get("/metrics", "").Want(403)
}
