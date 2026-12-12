package booking_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"seatswift/internal/config"
	"seatswift/internal/testkit"
)

const soon = 2 * time.Hour

// bothLayers runs a test with the Redis layer and with Postgres alone. The
// guarantees have to be the same either way.
func bothLayers(t *testing.T, test func(t *testing.T, a *testkit.App)) {
	t.Parallel()
	for name, fastPath := range map[string]bool{"redis and postgres": true, "postgres alone": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, testkit.New(t, func(c *config.Config) { c.Booking.FastPath = fastPath }))
		})
	}
}

// tally collects response codes from concurrent requests.
type tally struct {
	mu     sync.Mutex
	counts map[string]int
}

func (t *tally) add(r testkit.Response) {
	key := fmt.Sprint(r.Status)
	if r.Status != 200 {
		key += " " + r.Code()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.counts == nil {
		t.counts = map[string]int{}
	}
	t.counts[key]++
}

func TestReserve(t *testing.T) {
	bothLayers(t, func(t *testing.T, a *testkit.App) {
		show, user := a.Show(soon), a.User()
		a1, o20 := show.Seats[0], show.Seats[299]

		r := a.Reserve(user, show, []int{o20, a1, a1}).Want(200).JSON()
		if r["amount"] != float64(63000) || r["seatCount"] != float64(2) || r["expiresIn"] != float64(600) {
			t.Errorf("unexpected receipt: %v", r)
		}
		if a.SeatStatus(a1) != "held" || a.SeatStatus(o20) != "held" {
			t.Error("the seats were not held")
		}

		other := a.User()
		a.Reserve(other, show, []int{show.Seats[1], a1}).Want(409, "SEATS_UNAVAILABLE")
		if a.SeatStatus(show.Seats[1]) != "free" {
			t.Error("a partly unavailable request must not hold anything")
		}
		a.Reserve(other, show, []int{show.Seats[1]}).Want(200)
		a.Audit()
	})
}

func TestReserveValidation(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	show, user := a.Show(soon), a.User()
	tooMany := show.Seats[:11]

	a.Reserve(user, show, nil).Want(400, "VALIDATION_ERROR")
	a.Reserve(user, show, tooMany).Want(400, "VALIDATION_ERROR")
	a.Reserve(user, testkit.Show{ID: 999999}, []int{1}).Want(404, "SHOW_NOT_FOUND")
	a.Reserve(user, show, []int{a.Show(soon).Seats[0]}).Want(400, "SEATS_NOT_FOUND")
	a.Reserve(user, show, show.Seats[:1], "Idempotency-Key", "no spaces").Want(400, "VALIDATION_ERROR")
	a.Reserve(testkit.User{}, show, show.Seats[:1]).Want(401)

	ended, distant := a.Show(-5*time.Hour), a.Show(72*time.Hour)
	a.Reserve(user, ended, ended.Seats[:1]).Want(400, "SHOW_ENDED")
	a.Reserve(user, distant, distant.Seats[:1]).Want(400, "BOOKING_WINDOW_CLOSED")

	// The browser sends IDs as strings.
	a.Post("/api/bookings/reserve", user.Token, testkit.Map{
		"showId": fmt.Sprint(show.ID), "seatIds": []string{fmt.Sprint(show.Seats[0])},
	}).Want(200)
	a.Audit()
}

func TestOneSeatHasOneWinner(t *testing.T) {
	bothLayers(t, func(t *testing.T, a *testkit.App) {
		show, users := a.Show(soon), a.Users(60)
		var results tally
		var wg sync.WaitGroup
		for _, u := range users {
			wg.Go(func() { results.add(a.Reserve(u, show, show.Seats[:1])) })
		}
		wg.Wait()

		if results.counts["200"] != 1 || results.counts["409 SEATS_UNAVAILABLE"] != 59 {
			t.Errorf("results = %v, want exactly one winner", results.counts)
		}
		a.Audit()
	})
}

func TestOverlappingRequestsNeverDeadlock(t *testing.T) {
	bothLayers(t, func(t *testing.T, a *testkit.App) {
		show, users := a.Show(soon), a.Users(80)
		var results tally
		var wg sync.WaitGroup
		for _, u := range users {
			// Any five of twelve seats, in random order.
			picks := rand.Perm(12)[:5]
			seats := make([]int, len(picks))
			for i, p := range picks {
				seats[i] = show.Seats[p]
			}
			wg.Go(func() { results.add(a.Reserve(u, show, seats)) })
		}
		wg.Wait()

		won := results.counts["200"]
		if won < 1 || won > 2 || won+results.counts["409 SEATS_UNAVAILABLE"] != 80 {
			t.Errorf("results = %v", results.counts)
		}
		a.Audit()
	})
}

func TestOnePendingReservationPerUser(t *testing.T) {
	bothLayers(t, func(t *testing.T, a *testkit.App) {
		show, user := a.Show(soon), a.User()
		var results tally
		var wg sync.WaitGroup
		for i := range 10 {
			wg.Go(func() { results.add(a.Reserve(user, show, show.Seats[i:i+1])) })
		}
		wg.Wait()
		if results.counts["200"] != 1 || results.counts["409 PENDING_RESERVATION_EXISTS"] != 9 {
			t.Errorf("results = %v", results.counts)
		}

		refused := a.Reserve(user, show, show.Seats[50:51]).Want(409, "PENDING_RESERVATION_EXISTS")
		if p := refused.JSON()["pendingReservation"].(testkit.Map); p["movie_title"] != "Fixture" {
			t.Errorf("the conflict should describe the pending reservation: %v", p)
		}
		// The refused seat must be available to others straight away.
		a.Reserve(a.User(), show, show.Seats[50:51]).Want(200)
		a.Audit()
	})
}

func TestSeatLimitPerShow(t *testing.T) {
	t.Parallel()
	a := testkit.New(t, func(c *config.Config) { c.Booking.MaxSeatsPerShow = 3 })
	show, user := a.Show(soon), a.User()

	a.Book(user, show, show.Seats[:2])
	a.Reserve(user, show, show.Seats[10:12]).Want(400, "SEAT_LIMIT_EXCEEDED")
	a.Reserve(user, show, show.Seats[10:11]).Want(200)
}

func TestIdempotency(t *testing.T) {
	bothLayers(t, func(t *testing.T, a *testkit.App) {
		show, user, other := a.Show(soon), a.User(), a.User()
		const key = "Idempotency-Key"

		first := a.Reserve(user, show, show.Seats[:2], key, "k1").Want(200)
		again := a.Reserve(user, show, show.Seats[:2], key, "k1").Want(200)
		if string(first.Raw) != string(again.Raw) {
			t.Errorf("a retry got a different answer:\n%s\n%s", first.Raw, again.Raw)
		}
		a.Reserve(user, show, show.Seats[2:4], key, "k1").Want(422, "IDEMPOTENCY_KEY_REUSED")
		// Keys belong to a user. Someone else's "k1" is a different key.
		a.Reserve(other, show, show.Seats[:2], key, "k1").Want(409, "SEATS_UNAVAILABLE")
		a.Audit()

		// The old answer stays the same after a cancel, without taking the seats.
		a.Do("DELETE", fmt.Sprintf("/api/bookings/%d", first.ReservationID()), user.Token, nil).Want(200)
		a.Reserve(user, show, show.Seats[:2], key, "k1").Want(200)
		a.Reserve(other, show, show.Seats[:2]).Want(200)
		a.Audit()
	})
}

func TestParallelDuplicatesMakeOneReservation(t *testing.T) {
	bothLayers(t, func(t *testing.T, a *testkit.App) {
		show, user := a.Show(soon), a.User()
		ids := make([]int, 12)
		var wg sync.WaitGroup
		for i := range ids {
			wg.Go(func() {
				ids[i] = a.Reserve(user, show, show.Seats[:3], "Idempotency-Key", "same").ReservationID()
			})
		}
		wg.Wait()
		for _, id := range ids {
			if id != ids[0] {
				t.Fatalf("duplicates got different reservations: %v", ids)
			}
		}
		if n := a.Count("SELECT count(*) FROM reservations"); n != 1 {
			t.Errorf("%d reservations", n)
		}
	})
}

func TestCancel(t *testing.T) {
	bothLayers(t, func(t *testing.T, a *testkit.App) {
		show, user, other := a.Show(soon), a.User(), a.User()
		id := a.Reserve(user, show, show.Seats[:2]).ReservationID()
		path := fmt.Sprintf("/api/bookings/%d", id)

		a.Do("DELETE", path, other.Token, nil).Want(404, "RESERVATION_NOT_FOUND")
		a.Do("DELETE", path, user.Token, nil).Want(200)
		a.Do("DELETE", path, user.Token, nil).Want(409, "RESERVATION_NOT_CANCELLABLE")
		a.Do("DELETE", "/api/bookings/999999", user.Token, nil).Want(404)
		a.Reserve(other, show, show.Seats[:2]).Want(200)

		// The seats moved on, but the history still says what was cancelled.
		r := a.Get(path, user.Token).Want(200).JSON()["reservation"].(testkit.Map)
		if r["status"] != "cancelled" || len(r["seat_labels"].([]any)) != 2 {
			t.Errorf("cancelled reservation: %v", r)
		}
		a.Get(path, other.Token).Want(404, "RESERVATION_NOT_FOUND")
		history := a.Get("/api/bookings/user/all", user.Token).Want(200).JSON()["bookings"].([]any)
		if len(history) != 1 || history[0].(testkit.Map)["seats"].([]any)[0] != "A1" {
			t.Errorf("history: %v", history)
		}
		a.Audit()
	})
}

func TestExpiry(t *testing.T) {
	bothLayers(t, func(t *testing.T, a *testkit.App) {
		show, users := a.Show(soon), a.Users(4)
		ctx := context.Background()

		// Swept.
		swept := a.Reserve(users[0], show, show.Seats[:2]).ReservationID()
		a.ExpireHold(swept)
		result, err := a.Bookings().ExpireLapsed(ctx, 100)
		if err != nil || result.Expired != 1 || result.SeatsReleased != 2 {
			t.Fatalf("sweep: %+v, %v", result, err)
		}
		if a.ReservationStatus(swept) != "expired" {
			t.Error("the reservation must expire too, not just its seats")
		}
		a.Reserve(users[1], show, show.Seats[:2]).Want(200)

		// Reclaimed by its own user, whose old checkout must not block them.
		lapsed := a.Reserve(users[2], show, show.Seats[10:12]).ReservationID()
		a.ExpireHold(lapsed)
		a.Reserve(users[2], show, show.Seats[20:22]).Want(200)
		if a.ReservationStatus(lapsed) != "expired" || a.SeatStatus(show.Seats[10]) != "free" {
			t.Error("the old checkout was not released")
		}
		a.Audit()
	})
}

func TestALapsedSeatIsReclaimedWithoutTheSweeper(t *testing.T) {
	t.Parallel()
	a := testkit.New(t, func(c *config.Config) { c.Booking.FastPath = false })
	show, first := a.Show(soon), a.User()
	lapsed := a.Reserve(first, show, show.Seats[:3]).ReservationID()
	a.ExpireHold(lapsed)

	// A lapsed hold already shows as free, so the map agrees with what sells.
	if r := a.Get(fmt.Sprintf("/api/movies/%d/shows", show.Movie), "").Want(200).JSON()["shows"].([]any)[0]; r.(testkit.Map)["available_seats"] != float64(300) {
		t.Errorf("available_seats = %v", r.(testkit.Map)["available_seats"])
	}

	var results tally
	var wg sync.WaitGroup
	for _, u := range a.Users(20) {
		wg.Go(func() { results.add(a.Reserve(u, show, show.Seats[:1])) })
	}
	for range 3 {
		wg.Go(func() { _, _ = a.Bookings().ExpireLapsed(context.Background(), 10) })
	}
	wg.Wait()
	if results.counts["200"] != 1 || results.counts["409 SEATS_UNAVAILABLE"] != 19 {
		t.Errorf("results = %v", results.counts)
	}
	a.Audit()
}

func TestReclaimingPartsOfOneLapsedBookingNeverDeadlocks(t *testing.T) {
	t.Parallel()
	a := testkit.New(t, func(c *config.Config) { c.Booking.FastPath = false })
	show := a.Show(soon)
	for range 15 {
		lapsed := a.Reserve(a.User(), show, show.Seats[:8]).ReservationID()
		a.ExpireHold(lapsed)

		var results tally
		var wg sync.WaitGroup
		for i, u := range a.Users(8) {
			wg.Go(func() { results.add(a.Reserve(u, show, []int{show.Seats[i], show.Seats[(i+3)%8]})) })
		}
		wg.Wait()
		if results.counts["200"] < 1 || results.counts["200"]+results.counts["409 SEATS_UNAVAILABLE"] != 8 {
			t.Fatalf("results = %v", results.counts)
		}
		a.Audit()
		a.Exec("UPDATE reservations SET hold_expires_at = now() - interval '1 minute' WHERE status = 'pending'")
		a.Exec("UPDATE seat_instances SET hold_until = now() - interval '1 minute' WHERE status = 'held'")
		if _, err := a.Bookings().ExpireLapsed(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
}

// The first layer's whole purpose: losers are answered without Postgres.
func TestLosersAreRejectedInRedis(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	show, winner, losers := a.Show(soon), a.User(), a.Users(20)
	a.Reserve(winner, show, show.Seats[:1]).Want(200)

	// With these locked, any query about the booking would hang.
	for _, table := range []string{"seat_instances", "reservations", "shows", "idempotency_keys"} {
		a.LockTable(table)
	}
	started := time.Now()
	for _, u := range losers {
		a.Reserve(u, show, show.Seats[:1], "Idempotency-Key", "k").Want(409, "SEATS_UNAVAILABLE")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("20 rejections took %s, so they waited for Postgres", elapsed)
	}
}

// holdKey is how the engine names a seat's key.
func holdKey(a *testkit.App, show testkit.Show, seat int) string {
	return fmt.Sprintf("%shold:{%d}:%d", a.Cfg.Redis.Prefix, show.ID, seat)
}

func TestHoldsLeftBehindInRedis(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// age is how long ago the hold would have been taken.
	plant := func(a *testkit.App, show testkit.Show, seat int, owner string, age time.Duration) {
		a.Redis.Set(ctx, holdKey(a, show, seat), owner, a.Cfg.Booking.HoldTTL-age)
	}

	t.Run("an old hold on a free seat is cleared", func(t *testing.T) {
		t.Parallel()
		a := testkit.New(t)
		show := a.Show(soon)
		plant(a, show, show.Seats[0], "999|crashed", time.Minute)
		plant(a, show, show.Seats[1], "999|booked", 0) // A sold marker that is wrong.
		a.Reserve(a.User(), show, show.Seats[:2]).Want(200)
		a.Audit()
	})

	t.Run("a young hold is left alone", func(t *testing.T) {
		t.Parallel()
		a := testkit.New(t)
		show := a.Show(soon)
		plant(a, show, show.Seats[0], "999|busy", time.Second)
		a.Reserve(a.User(), show, show.Seats[:1]).Want(409, "SEATS_UNAVAILABLE")
	})

	t.Run("a genuine hold is kept however old it is", func(t *testing.T) {
		t.Parallel()
		a := testkit.New(t)
		show, holder := a.Show(soon), a.User()
		a.Reserve(holder, show, show.Seats[:1]).Want(200)
		a.Redis.Expire(ctx, holdKey(a, show, show.Seats[0]), 5*time.Minute)
		a.Reserve(a.User(), show, show.Seats[:1]).Want(409, "SEATS_UNAVAILABLE")
	})

	t.Run("every seat has to be free", func(t *testing.T) {
		t.Parallel()
		a := testkit.New(t)
		show := a.Show(soon)
		a.Reserve(a.User(), show, show.Seats[:1]).Want(200)
		plant(a, show, show.Seats[1], "999|crashed", time.Minute)
		a.Redis.Expire(ctx, holdKey(a, show, show.Seats[0]), 5*time.Minute)
		a.Reserve(a.User(), show, show.Seats[:2]).Want(409, "SEATS_UNAVAILABLE")
	})

	t.Run("the user's own stale hold doesn't lock them out", func(t *testing.T) {
		t.Parallel()
		a := testkit.New(t)
		show, user := a.Show(soon), a.User()
		plant(a, show, show.Seats[0], fmt.Sprintf("%d|crashed", user.ID), time.Minute)
		a.Reserve(user, show, show.Seats[:1]).Want(200)
	})

	t.Run("a recovered seat still has one winner", func(t *testing.T) {
		t.Parallel()
		a := testkit.New(t)
		show := a.Show(soon)
		plant(a, show, show.Seats[0], "999|crashed", time.Minute)
		var results tally
		var wg sync.WaitGroup
		for _, u := range a.Users(40) {
			wg.Go(func() { results.add(a.Reserve(u, show, show.Seats[:1])) })
		}
		wg.Wait()
		if results.counts["200"] != 1 {
			t.Errorf("results = %v", results.counts)
		}
		a.Audit()
	})
}

func TestReleasingALapsedHoldSparesTheNextOwner(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	ctx := context.Background()
	show, first := a.Show(soon), a.User()
	id := a.Reserve(first, show, show.Seats[:1]).ReservationID()
	a.ExpireHold(id)

	// The first hold has expired in Redis, and someone else has just taken it.
	key := holdKey(a, show, show.Seats[0])
	a.Redis.Set(ctx, key, "424242|next", a.Cfg.Booking.HoldTTL)
	if _, err := a.Bookings().ExpireLapsed(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if owner := a.Redis.Get(ctx, key).Val(); owner != "424242|next" {
		t.Errorf("the sweeper deleted someone else's hold, key is now %q", owner)
	}
}

func TestSellingWithoutRedis(t *testing.T) {
	t.Parallel()
	a := testkit.New(t, func(c *config.Config) { c.Redis.Addr = "127.0.0.1:1" })
	show := a.Show(soon)
	var results tally
	var wg sync.WaitGroup
	for _, u := range a.Users(30) {
		wg.Go(func() { results.add(a.Reserve(u, show, show.Seats[:1])) })
	}
	wg.Wait()
	if results.counts["200"] != 1 || results.counts["409 SEATS_UNAVAILABLE"] != 29 {
		t.Errorf("results = %v", results.counts)
	}
	a.Audit()
}

func TestTheSeatMapFollowsEveryChange(t *testing.T) {
	t.Parallel()
	a := testkit.New(t)
	show, user := a.Show(soon), a.User()
	path := fmt.Sprintf("/api/shows/%d/seats", show.ID)
	statusOfA1 := func() any {
		return a.Get(path, "").Want(200).JSON()["seats"].(testkit.Map)["1"].([]any)[0].(testkit.Map)["status"]
	}

	if s := statusOfA1(); s != "free" {
		t.Fatalf("status = %v", s)
	}
	id := a.Reserve(user, show, show.Seats[:1]).ReservationID()
	if s := statusOfA1(); s != "held" {
		t.Errorf("after reserving: %v", s)
	}
	a.Do("DELETE", fmt.Sprintf("/api/bookings/%d", id), user.Token, nil).Want(200)
	if s := statusOfA1(); s != "free" {
		t.Errorf("after cancelling: %v", s)
	}
}

func TestASeatSeenTakenIsRefusedWithoutAskingRedis(t *testing.T) {
	t.Parallel()
	cfg := testkit.Config(t)
	cfg.Booking.LocalTTL = time.Hour // So only a release can end it.
	here, there := testkit.Start(t, cfg), testkit.Start(t, cfg)
	testkit.Eventually(t, 5*time.Second, "both instances to listen", func() bool {
		n, _ := here.Redis.Publish(context.Background(), cfg.Redis.Prefix+"seats:0", "{}").Result()
		return n == 2
	})
	show, winner, others := here.Show(soon), here.User(), here.Users(3)
	id := there.Reserve(winner, show, show.Seats[:2], "Idempotency-Key", "k").ReservationID()

	for range 3 {
		here.Reserve(others[0], show, show.Seats[:1]).Want(409, "SEATS_UNAVAILABLE")
	}
	if metrics := string(here.Get("/metrics", "").Raw); !strings.Contains(metrics, `seat_holds_total{result="conflict_local"} 2`) {
		t.Error("the second and third refusals should not have left the process")
	}
	// The winner retrying is not a stranger, whatever this instance remembers.
	if again := here.Reserve(winner, show, show.Seats[:2], "Idempotency-Key", "k").ReservationID(); again != id {
		t.Errorf("the winner's retry got reservation %d, want %d", again, id)
	}

	// Released on the other instance, and on sale here a moment later.
	there.Do("DELETE", fmt.Sprintf("/api/bookings/%d", id), winner.Token, nil).Want(200)
	testkit.Eventually(t, 3*time.Second, "the seat to be sold here", func() bool {
		return here.Reserve(others[1], show, show.Seats[:1]).Status == 200
	})
	here.Audit()
}
