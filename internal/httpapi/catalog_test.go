package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"seatswift/internal/config"
	"seatswift/internal/testkit"
)

func seatsPath(show testkit.Show) string { return fmt.Sprintf("/api/shows/%d/seats", show.ID) }

func TestSeatMap(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	show := a.Show(2 * time.Hour)

	first := a.Get(seatsPath(show), "").Want(200)
	var doc struct {
		Show  struct{ Movie struct{ Title string } }
		Seats map[string][]struct {
			SeatInstanceID int
			SeatCode       string
			Price          int
			Status         string
		}
	}
	if err := json.Unmarshal(first.Raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Seats) != 15 || len(doc.Seats["1"]) != 20 || doc.Show.Movie.Title != "Fixture" {
		t.Fatalf("unexpected map: %d rows, title %q", len(doc.Seats), doc.Show.Movie.Title)
	}
	if a1, o20 := doc.Seats["1"][0], doc.Seats["15"][19]; a1.SeatCode != "A1" || a1.Price != 20000 || o20.Price != 40000 {
		t.Errorf("wrong seats or prices: %+v %+v", a1, o20)
	}
	if first.Header.Get("X-Cache-Hit") != "false" || first.Header.Get("Cache-Control") != "private, no-cache" {
		t.Errorf("headers: %v", first.Header)
	}

	second := a.Get(seatsPath(show), "").Want(200)
	if second.Header.Get("X-Cache-Hit") != "true" || string(second.Raw) != string(first.Raw) {
		t.Error("the second read should be an identical cache hit")
	}
	unchanged := a.Get(seatsPath(show), "", "If-None-Match", first.Header.Get("ETag")).Want(304)
	a.Get(seatsPath(show), "", "If-None-Match", `"other", W/`+first.Header.Get("ETag")).Want(304) // As sent through nginx.
	a.Get(seatsPath(show), "", "If-None-Match", `"other"`).Want(200)
	if len(unchanged.Raw) != 0 {
		t.Error("a 304 must have no body")
	}

	a.Get("/api/shows/999999/seats", "").Want(404, "SHOW_NOT_FOUND")
	a.Get("/api/shows/abc/seats", "").Want(400, "VALIDATION_ERROR")
	a.Get("/api/shows/99999999999/seats", "").Want(400, "VALIDATION_ERROR")
}

// invalidate does what a booking does after it commits.
func invalidate(t *testing.T, a *testkit.App, show int) {
	t.Helper()
	_, err := a.Redis.Pipelined(context.Background(), func(pipe redis.Pipeliner) error {
		a.SeatMaps().InvalidateIn(context.Background(), pipe, show)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSeatMapInvalidation(t *testing.T) {
	t.Parallel()
	cfg := testkit.Config(t)
	first, second := testkit.Start(t, cfg), testkit.Start(t, cfg)
	show := first.Show(2 * time.Hour)

	before := first.Get(seatsPath(show), "").Want(200)
	second.Get(seatsPath(show), "").Want(200)

	first.Exec("UPDATE seats SET price_paise = 12345 WHERE seat_code = 'A1'")
	if r := second.Get(seatsPath(show), "", "If-None-Match", before.Header.Get("ETag")); r.Status != 304 {
		t.Fatal("nothing was invalidated yet, so this should still be the cached map")
	}
	invalidate(t, first, show.ID)

	// Both instances held the old map in memory. Neither may serve it now.
	for name, a := range map[string]*testkit.App{"first": first, "second": second} {
		if r := a.Get(seatsPath(show), "").Want(200); !strings.Contains(string(r.Raw), "12345") {
			t.Errorf("the %s instance served a stale map", name)
		}
	}

	// Losing Redis's data must not bring an old version back either.
	first.Exec("UPDATE seats SET price_paise = 54321 WHERE seat_code = 'A1'")
	first.ForgetRedis()
	if r := first.Get(seatsPath(show), "").Want(200); !strings.Contains(string(r.Raw), "54321") {
		t.Error("served a map from before Redis was wiped")
	}
}

func TestASlowReaderCannotCacheStaleData(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	show := a.Show(2 * time.Hour)

	// Block the reader's query, after it has already read the version.
	ctx := context.Background()
	blocker := a.LockTable("seat_instances")
	reader := make(chan testkit.Response, 1)
	go func() { reader <- a.Get(seatsPath(show), "") }()
	testkit.Eventually(t, 3*time.Second, "the reader to block", func() bool {
		return a.Count("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'") == 1
	})

	// A change commits and invalidates while the reader is stuck.
	invalidate(t, a, show.ID)
	version := a.Redis.Get(ctx, fmt.Sprintf("%sseatmap:{%d}:version", a.Cfg.Redis.Prefix, show.ID)).Val()
	blocker()
	(<-reader).Want(200)

	// What it cached must be under the old version, out of everyone's reach.
	if n := a.Redis.Exists(ctx, fmt.Sprintf("%sseatmap:{%d}:%s", a.Cfg.Redis.Prefix, show.ID, version)).Val(); n != 0 {
		t.Error("the slow reader wrote old data under the current version")
	}
	if r := a.Get(seatsPath(show), "").Want(200); r.Header.Get("X-Cache-Hit") != "false" {
		t.Error("the next read was answered from the slow reader's data")
	}
}

func TestConcurrentMissesShareOneQuery(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	show := a.Show(2 * time.Hour)

	unblock := a.LockTable("seat_instances")
	var wg sync.WaitGroup
	var served atomic.Int32
	for range 100 {
		wg.Go(func() {
			if a.Get(seatsPath(show), "").Status == 200 {
				served.Add(1)
			}
		})
	}
	waiting := func() int {
		return a.Count("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'")
	}
	testkit.Eventually(t, 3*time.Second, "a query", func() bool { return waiting() > 0 })
	time.Sleep(100 * time.Millisecond) // Give any extra queries time to show up.
	if n := waiting(); n != 1 {
		t.Errorf("%d queries for 100 concurrent misses, want 1", n)
	}
	unblock()
	wg.Wait()
	if served.Load() != 100 {
		t.Errorf("%d of 100 were answered", served.Load())
	}
}

func TestSeatMapWithoutRedis(t *testing.T) {
	t.Parallel()
	a := testkit.New(t, func(c *config.Config) { c.Redis.Addr = "127.0.0.1:1" })
	show := a.Show(2 * time.Hour)
	for range 10 {
		a.Get(seatsPath(show), "").Want(200)
	}
}

func TestSchedule(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	ctx := context.Background()
	if err := a.Seed(ctx); err != nil {
		t.Fatal(err)
	}

	if n := a.Count("SELECT count(*) FROM shows"); n != 14*20 {
		t.Errorf("%d shows, want 20 a day for 14 days", n)
	}
	if n := a.Count(`SELECT count(DISTINCT (start_at AT TIME ZONE 'Asia/Kolkata')::time) FROM shows
		WHERE (start_at AT TIME ZONE 'Asia/Kolkata')::time IN ('08:00', '12:00', '16:00', '20:00')`); n != 4 {
		t.Errorf("%d of the four IST slots are used", n)
	}
	if n := a.Count("SELECT count(*) FROM shows s WHERE (SELECT count(*) FROM seat_instances WHERE show_id = s.id) <> 300"); n != 0 {
		t.Errorf("%d shows are missing seats", n)
	}

	if err := a.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	if n := a.Count("SELECT count(*) FROM shows"); n != 280 {
		t.Errorf("seeding twice left %d shows", n)
	}

	movies := a.Get("/api/movies", "").Want(200).JSON()["movies"].([]any)
	if len(movies) != 10 {
		t.Fatalf("%d movies", len(movies))
	}
	id := movies[5].(Map)["id"]
	day := time.Now().In(time.FixedZone("IST", 19800)).AddDate(0, 0, 3).Format(time.DateOnly)
	shows := a.Get(fmt.Sprintf("/api/movies/%v/shows?date=%s", id, day), "").Want(200).JSON()["shows"].([]any)
	if len(shows) != 2 || shows[0].(Map)["available_seats"] != float64(300) {
		t.Errorf("shows on %s: %v", day, shows)
	}
	a.Get(fmt.Sprintf("/api/movies/%v/shows?date=tomorrow", id), "").Want(400)
	a.Get("/api/movies/999999", "").Want(404, "MOVIE_NOT_FOUND")
}

// fakeTMDB serves a popular list of n movies, with ratings rising by ID.
func fakeTMDB(t *testing.T, n int, healthy *atomic.Bool) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/movie/popular" {
			results := make([]Map, n)
			for i := range results {
				results[i] = Map{"id": i + 1}
			}
			_ = json.NewEncoder(w).Encode(Map{"results": results})
			return
		}
		var id int
		_, _ = fmt.Sscanf(r.URL.Path, "/movie/%d", &id)
		runtime := 100
		if id == n {
			runtime = 200 // The best rated one is too long to schedule.
		}
		_ = json.NewEncoder(w).Encode(Map{
			"id": id, "title": fmt.Sprintf("Movie %d", id), "runtime": runtime,
			"vote_average": float64(id) / 10, "release_date": "", "genres": []Map{{"name": "Drama"}},
		})
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestSync(t *testing.T) {
	t.Parallel()
	var healthy atomic.Bool
	healthy.Store(true)
	url := fakeTMDB(t, 15, &healthy)
	a := testkit.New(t, func(c *config.Config) { c.Catalog.TMDBKey, c.Catalog.TMDBBaseURL = "secret-key", url })
	if err := a.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	admin, user := a.User("admin"), a.User()
	titles := func() (list []string) {
		for _, m := range a.Get("/api/movies", "").Want(200).JSON()["movies"].([]any) {
			list = append(list, m.(Map)["title"].(string))
		}
		return list
	}

	// A customer already has a ticket for a show that is about to be retired.
	a.Exec(`INSERT INTO reservations (show_id, user_id, status, ticket_subtotal, total_amount, booking_code, hold_expires_at)
	        SELECT id, $1, 'confirmed', 1, 1, 'abc234', now() FROM shows WHERE start_at > now() ORDER BY id DESC LIMIT 1`, user.ID)

	a.Post("/api/movies/sync", "", nil).Want(401)
	a.Post("/api/movies/sync", user.Token, nil).Want(403)

	healthy.Store(false)
	failed := a.Post("/api/movies/sync", admin.Token, nil).Want(502, "SYNC_FAILED")
	if strings.Contains(string(failed.Raw), "secret-key") {
		t.Error("the API key leaked")
	}
	if got := titles(); got[0] != "The Last Monsoon" {
		t.Errorf("a failed sync changed the line-up: %v", got)
	}

	healthy.Store(true)
	a.Post("/api/movies/sync", admin.Token, nil).Want(200)
	if got := titles(); len(got) != 10 || got[0] != "Movie 14" || got[9] != "Movie 5" {
		t.Errorf("line-up = %v, want the ten best rated that fit a slot", got)
	}
	if n := a.Count("SELECT count(*) FROM shows s JOIN reservations r ON r.show_id = s.id"); n != 1 {
		t.Error("the sync destroyed a customer's booking")
	}
	if n := a.Count("SELECT count(*) FROM shows s JOIN movies m ON m.id = s.movie_id WHERE NOT m.is_active AND s.start_at > now()"); n != 1 {
		t.Errorf("%d upcoming shows of retired movies, want only the booked one", n)
	}

	// And again, now that positions are taken by the previous run.
	a.Post("/api/movies/sync", admin.Token, nil).Want(200)
	if a.Get("/api/movies", "").Want(200).JSON()["lastSyncTime"] == nil {
		t.Error("the sync time was not recorded")
	}
}

// The deadline that protects every other request used to cut a sync short on a slow
// machine, after the line-up had changed but before it had all its shows.
func TestSyncOutlivesTheRequestDeadline(t *testing.T) {
	t.Parallel()
	const deadline = time.Second
	var healthy atomic.Bool
	healthy.Store(true)
	fast := fakeTMDB(t, 15, &healthy)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/movie/popular" {
			time.Sleep(deadline + deadline/2)
		}
		http.Redirect(w, r, fast+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}))
	t.Cleanup(slow.Close)
	a := testkit.New(t, func(c *config.Config) {
		c.Catalog.TMDBKey, c.Catalog.TMDBBaseURL, c.RequestTimeout = "k", slow.URL, deadline
	})
	a.Post("/api/movies/sync", a.User("admin").Token, nil).Want(200)
}

func TestSyncNeedsEnoughMoviesAndAKey(t *testing.T) {
	t.Parallel()
	var healthy atomic.Bool
	healthy.Store(true)
	url := fakeTMDB(t, 6, &healthy)
	few := testkit.New(t, func(c *config.Config) { c.Catalog.TMDBKey, c.Catalog.TMDBBaseURL = "k", url })
	few.Post("/api/movies/sync", few.User("admin").Token, nil).Want(502, "SYNC_FAILED")

	none := testkit.New(t)
	none.Post("/api/movies/sync", none.User("admin").Token, nil).Want(503, "TMDB_NOT_CONFIGURED")
}
