package httpapi_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"seatswift/internal/config"
	"seatswift/internal/testkit"
)

// listen opens a stream over a real connection and returns its events, one
// string each, like `seats {"showId":1,...}`. The channel closes with the stream.
func listen(t *testing.T, a *testkit.App, show int) <-chan string {
	t.Helper()
	server := httptest.NewUnstartedServer(a.Handler())
	// Much shorter than in production, to show that streams outlive them.
	server.Config.ReadTimeout = 200 * time.Millisecond
	server.Config.WriteTimeout = 200 * time.Millisecond
	server.Start()

	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/shows/%d/seats/stream", server.URL, show), nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		response.Body.Close()
		server.Close()
	})
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d, type %s", response.StatusCode, response.Header.Get("Content-Type"))
	}

	events := make(chan string, 100)
	go func() {
		defer close(events)
		scanner := bufio.NewScanner(response.Body)
		name := ""
		for scanner.Scan() {
			line := scanner.Text()
			if event, ok := strings.CutPrefix(line, "event: "); ok {
				name = event
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				events <- name + " " + data
			}
		}
	}()
	expect(t, events, "ready")
	return events
}

func expect(t *testing.T, events <-chan string, parts ...string) {
	t.Helper()
	select {
	case event, open := <-events:
		if !open {
			t.Fatalf("the stream ended while waiting for %v", parts)
		}
		for _, part := range parts {
			if !strings.Contains(event, part) {
				t.Fatalf("event %q does not contain %q", event, part)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no event with %v", parts)
	}
}

// waitForSubscribers blocks until n instances hear seat updates.
func waitForSubscribers(t *testing.T, a *testkit.App, n int64) {
	t.Helper()
	testkit.Eventually(t, 5*time.Second, "subscribers", func() bool {
		heard, _ := a.Redis.Publish(context.Background(), a.Cfg.Redis.Prefix+"seats:0", "{}").Result()
		return heard >= n
	})
}

func TestLiveUpdatesReachEveryInstance(t *testing.T) {
	t.Parallel()
	cfg := testkit.Config(t)
	first, second := testkit.Start(t, cfg), testkit.Start(t, cfg)
	waitForSubscribers(t, first, 2)
	show, other := first.Show(2*time.Hour), first.Show(3*time.Hour)
	here, there, elsewhere := listen(t, first, show.ID), listen(t, second, show.ID), listen(t, first, other.ID)

	time.Sleep(500 * time.Millisecond) // Past the server's own deadlines.
	user := first.User()
	seat := fmt.Sprintf(`"id":%d,`, show.Seats[0])
	id := first.Reserve(user, show, show.Seats[:1]).ReservationID()
	expect(t, here, "seats ", seat, `"held"`)
	expect(t, there, "seats ", seat, `"held"`)

	second.Do("DELETE", fmt.Sprintf("/api/bookings/%d", id), user.Token, nil).Want(200)
	expect(t, here, seat, `"free"`)

	lapsed := second.Reserve(user, show, show.Seats[:1]).ReservationID()
	expect(t, here, seat, `"held"`)
	second.ExpireHold(lapsed)
	if _, err := second.Bookings().ExpireLapsed(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	expect(t, here, seat, `"free"`)

	first.Book(user, show, show.Seats[:1])
	expect(t, here, seat, `"held"`)
	expect(t, here, seat, `"booked"`)
	if len(elsewhere) != 0 {
		t.Error("another show's viewer heard about this one")
	}
	first.Get("/api/shows/999999/seats/stream", "").Want(404, "SHOW_NOT_FOUND")
}

func TestLocalViewersStillHearChangesWithoutRedis(t *testing.T) {
	t.Parallel()
	a := testkit.New(t, func(c *config.Config) { c.Redis.Addr = "127.0.0.1:1" })
	show := a.Show(2 * time.Hour)
	events := listen(t, a, show.ID)
	a.Reserve(a.User(), show, show.Seats[:1]).Want(200)
	expect(t, events, "seats ", `"held"`)
}

func TestViewersResyncAfterRedisComesBack(t *testing.T) {
	t.Parallel()
	var proxy *testkit.Proxy
	a := testkit.New(t, func(c *config.Config) {
		proxy = testkit.NewProxy(t, c.Redis.Addr)
		c.Redis.Addr = proxy.Addr
	})
	waitFor := func(n int64) {
		direct := redisAt(testkit.RedisConfig(t).Addr)
		defer direct.Close()
		testkit.Eventually(t, 15*time.Second, "the subscription", func() bool {
			heard, _ := direct.Publish(context.Background(), a.Cfg.Redis.Prefix+"seats:0", "{}").Result()
			return heard == n
		})
	}
	waitFor(1)
	show := a.Show(2 * time.Hour)
	events := listen(t, a, show.ID)

	proxy.Cut()
	waitFor(0)
	proxy.Restore()
	expect(t, events, "ready")
}

func TestClosingTheHubEndsStreams(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	show := a.Show(2 * time.Hour)
	events := listen(t, a, show.ID)
	a.Hub().Close()
	select {
	case _, open := <-events:
		if open {
			t.Error("unexpected event")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the stream stayed open, so shutdown would hang")
	}
	a.Get(fmt.Sprintf("/api/shows/%d/seats/stream", show.ID), "").Want(503)
}

// A browser on a dead connection stops reading without closing it. The kernel's
// buffers fill, then ours, and then it has to go.
func TestAViewerThatStopsReadingIsDropped(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	waitForSubscribers(t, a, 1)
	show := a.Show(2 * time.Hour)
	server := httptest.NewServer(a.Handler())
	defer server.Close()

	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.(*net.TCPConn).SetReadBuffer(1024)
	fmt.Fprintf(conn, "GET /api/shows/%d/seats/stream HTTP/1.1\r\nHost: x\r\n\r\n", show.ID)
	testkit.Eventually(t, 3*time.Second, "the viewer to join", func() bool { return a.Hub().Clients() == 1 })

	payload := strings.Repeat("x", 64<<10)
	channel := fmt.Sprintf("%sseats:%d", a.Cfg.Redis.Prefix, show.ID)
	testkit.Eventually(t, 20*time.Second, "the viewer to be dropped", func() bool {
		a.Redis.Publish(context.Background(), channel, payload)
		return a.Hub().Clients() == 0
	})
}

func redisAt(addr string) *redis.Client { return redis.NewClient(&redis.Options{Addr: addr}) }
