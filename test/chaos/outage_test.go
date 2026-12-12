package chaos

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"seatswift/internal/config"
	"seatswift/internal/testkit"
)

// behindProxies starts an app whose Postgres and Redis can be broken. The
// deadlines are short, so a test can tell bounded from forever.
func behindProxies(t *testing.T, tweak ...func(*config.Config)) (a *testkit.App, db, redis *testkit.Proxy) {
	t.Helper()
	cfg := testkit.Config(t)
	direct := cfg.DB.URL
	db, cfg.DB.URL = testkit.ProxyDatabase(t, cfg.DB.URL)
	redis = testkit.NewProxy(t, cfg.Redis.Addr)
	cfg.Redis.Addr, cfg.Redis.Timeout = redis.Addr, 100*time.Millisecond
	cfg.DB.AcquireTimeout, cfg.DB.QueryTimeout = 400*time.Millisecond, 600*time.Millisecond
	for _, f := range tweak {
		f(&cfg)
	}
	a = testkit.Start(t, cfg)
	// Look at the database directly, past whatever is being broken.
	a.DB = testkit.OpenDB(t, testkit.DBConfig(direct))
	return a, db, redis
}

// within fails the test if f takes longer than the limit.
func within(t *testing.T, limit time.Duration, what string, f func() testkit.Response) testkit.Response {
	t.Helper()
	started := time.Now()
	r := f()
	if took := time.Since(started); took > limit {
		t.Errorf("%s took %s, limit %s", what, took.Round(time.Millisecond), limit)
	}
	return r
}

type tally struct {
	mu     sync.Mutex
	counts map[int]int
}

func (c *tally) add(status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counts == nil {
		c.counts = map[int]int{}
	}
	c.counts[status]++
}

func TestPostgresCutAndHung(t *testing.T) {
	t.Parallel()
	for name, broken := range map[string]func(*testkit.Proxy){"cut": (*testkit.Proxy).Cut, "hung": (*testkit.Proxy).Hang} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, db, _ := behindProxies(t)
			show, users := a.Show(soon), a.Users(3)
			a.Reserve(users[0], show, show.Seats[:1]).Want(200)
			// With the session cached, the next request gets as far as its
			// transaction before it finds the database gone.
			a.Get("/api/auth/me", users[1].Token).Want(200)

			broken(db)
			r := within(t, 3*time.Second, "reserving without Postgres", func() testkit.Response {
				return a.Reserve(users[1], show, show.Seats[1:2])
			}).Want(503, "DATABASE_UNAVAILABLE")
			if r.Header.Get("Retry-After") == "" {
				t.Error("a 503 should say when to come back")
			}
			a.Get("/healthz", "").Want(200)
			within(t, 3*time.Second, "readiness", func() testkit.Response { return a.Get("/readyz", "") }).Want(503)

			db.Restore()
			testkit.Eventually(t, 10*time.Second, "recovery without a restart", func() bool {
				return a.Reserve(users[2], show, show.Seats[5:6]).Status == 200
			})
			a.Audit()
		})
	}
}

func TestPostgresCutDuringABurst(t *testing.T) {
	t.Parallel()
	a, db, _ := behindProxies(t)
	show, users := a.Show(soon), a.Users(120)
	var results tally
	var wg sync.WaitGroup
	for i, u := range users {
		wg.Go(func() {
			time.Sleep(time.Duration(i) * time.Millisecond)
			results.add(a.Reserve(u, show, show.Seats[i:i+1]).Status)
		})
	}
	time.Sleep(50 * time.Millisecond)
	db.Cut()
	wg.Wait()
	if results.counts[200]+results.counts[503] != len(users) || results.counts[503] == 0 {
		t.Errorf("results = %v, want only 200 and 503", results.counts)
	}
	db.Restore()
	a.Audit()
}

func TestAFullPoolShedsLoad(t *testing.T) {
	t.Parallel()
	a, _, _ := behindProxies(t, func(c *config.Config) {
		c.DB.MaxConns, c.DB.MaxQueue = 3, 5
		c.DB.QueryTimeout = 5 * time.Second
	})
	show, users := a.Show(soon), a.Users(60)

	// Three requests stuck on a lock use up the pool.
	unlock := a.LockTable("shows")
	var stuck sync.WaitGroup
	for i := range 3 {
		stuck.Go(func() { a.Reserve(users[i], show, show.Seats[i:i+1]).Want(200) })
	}
	testkit.Eventually(t, 3*time.Second, "a full pool", func() bool {
		return a.Count("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'") == 3
	})

	var results tally
	var crowd sync.WaitGroup
	started := time.Now()
	for i := 3; i < 60; i++ {
		crowd.Go(func() { results.add(a.Reserve(users[i], show, show.Seats[i:i+1]).Status) })
	}
	crowd.Wait()
	if results.counts[503] != 57 {
		t.Errorf("results = %v, want every one turned away", results.counts)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("turning 57 requests away took %s", took)
	}

	unlock()
	stuck.Wait() // The ones that had a connection finish normally.
	a.Reserve(users[10], show, show.Seats[10:11]).Want(200)
	a.Audit()
}

func TestRedisCutAndHung(t *testing.T) {
	t.Parallel()
	for name, broken := range map[string]func(*testkit.Proxy){"cut": (*testkit.Proxy).Cut, "hung": (*testkit.Proxy).Hang} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, _, redis := behindProxies(t, func(c *config.Config) {
				c.RateLimit = config.RateLimit{Enabled: true, API: 100_000, APIWindow: time.Minute, Auth: 1000, AuthWindow: time.Minute}
			})
			show, users := a.Show(soon), a.Users(80)
			holder := a.Reserve(users[0], show, show.Seats[:1]).ReservationID()
			broken(redis)

			// Everyone after the first few skips Redis without waiting for it.
			for i := 1; i <= 6; i++ {
				a.Reserve(users[i], show, show.Seats[i:i+1]).Want(200)
			}
			within(t, 300*time.Millisecond, "a request with the breaker open", func() testkit.Response {
				return a.Reserve(users[7], show, show.Seats[7:8])
			}).Want(200)
			if r := a.Get("/readyz", "").Want(200); r.JSON()["status"] != "degraded" {
				t.Errorf("readyz: %s", r.Raw)
			}

			// Postgres alone still picks one winner.
			var results tally
			var wg sync.WaitGroup
			for _, u := range users[20:60] {
				wg.Go(func() { results.add(a.Reserve(u, show, show.Seats[100:101]).Status) })
			}
			wg.Wait()
			if results.counts[200] != 1 || results.counts[409] != 39 {
				t.Errorf("results = %v", results.counts)
			}

			// A seat given back while Redis can't be told must not stay lost.
			a.Do("DELETE", fmt.Sprintf("/api/bookings/%d", holder), users[0].Token, nil).Want(200)
			redis.Restore()
			testkit.Eventually(t, 15*time.Second, "Redis to be used again", func() bool {
				return a.Get("/readyz", "").JSON()["status"] == "ready"
			})
			key := fmt.Sprintf("%shold:{%d}:%d", a.Cfg.Redis.Prefix, show.ID, show.Seats[0])
			a.Redis.Expire(context.Background(), key, a.Cfg.Booking.HoldTTL-time.Minute) // Let a minute pass.
			a.Reserve(users[70], show, show.Seats[:1]).Want(200)
			a.Audit()
		})
	}
}

func TestTheQueueResumesAfterAnOutage(t *testing.T) {
	t.Parallel()
	a, db, _ := behindProxies(t, func(c *config.Config) { c.Worker.Poll = 50 * time.Millisecond })
	ctx, stop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Go(func() { a.Workers().Run(ctx) })
	defer wg.Wait()
	defer stop()

	show, user := a.Show(soon), a.User()
	r := a.Reserve(user, show, show.Seats[:1]).Want(200)
	db.Cut()
	time.Sleep(300 * time.Millisecond) // Several polls fail.
	db.Restore()
	testkit.Eventually(t, 10*time.Second, "the API to recover", func() bool {
		return a.Webhook(testkit.PaidEvent(r.ReservationID(), testkit.Charge{Amount: 21000, EventID: "evt_1", IntentID: "pi_1"})).Status == 200
	})
	testkit.Eventually(t, 15*time.Second, "the email", func() bool { return len(a.Mail.Sent()) == 1 })
}

func TestStartingWithNothingToConnectTo(t *testing.T) {
	t.Parallel()
	a, db, redis := behindProxies(t)
	db.Cut()
	redis.Cut()
	fresh := testkit.Start(t, a.Cfg)
	fresh.Get("/healthz", "").Want(200)
	fresh.Get("/readyz", "").Want(503)

	user, show := a.User(), a.Show(soon)
	db.Restore()
	redis.Restore()
	testkit.Eventually(t, 10*time.Second, "the new instance to sell", func() bool {
		return fresh.Reserve(user, show, show.Seats[:1]).Status == 200
	})
}
