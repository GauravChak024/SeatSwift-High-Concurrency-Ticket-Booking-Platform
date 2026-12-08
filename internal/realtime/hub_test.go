package realtime

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"seatswift/internal/config"
	"seatswift/internal/metrics"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func newHub(buffer, limit int) *Hub {
	return NewHub(nil, metrics.New(), config.Realtime{Buffer: buffer, MaxClients: limit}, slog.New(slog.DiscardHandler))
}

func join(t testing.TB, h *Hub, show int) *Client {
	t.Helper()
	c, ok := h.Join(show)
	if !ok {
		t.Fatal("refused")
	}
	return c
}

func isGone(c *Client) bool {
	select {
	case <-c.Gone():
		return true
	default:
		return false
	}
}

func TestASlowClientIsDroppedAndNobodyElseNotices(t *testing.T) {
	h := newHub(8, 100)
	slow, healthy := join(t, h, 1), join(t, h, 1)
	var got int
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			<-healthy.Frames()
			got++
		}
	})

	// The slow client never reads. Delivery must not wait for it.
	started := time.Now()
	for i := range 100 {
		h.DeliverLocally(1, []SeatChange{{ID: i, Status: "held"}})
		for len(healthy.frames) > 6 {
			time.Sleep(100 * time.Microsecond) // The healthy one keeps up.
		}
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("a slow client held delivery up for %s", took)
	}
	wg.Wait()
	if got != 100 || isGone(healthy) {
		t.Errorf("the healthy client got %d of 100 frames, gone = %v", got, isGone(healthy))
	}
	if !isGone(slow) {
		t.Error("the slow client is still connected, with a stale map")
	}
}

func TestClientsOnlyHearTheirOwnShow(t *testing.T) {
	h := newHub(4, 10)
	one, two := join(t, h, 1), join(t, h, 2)
	h.DeliverLocally(1, []SeatChange{{ID: 42, Status: "booked"}})

	want := "event: seats\ndata: {\"showId\":1,\"seats\":[{\"id\":42,\"status\":\"booked\"}]}\n\n"
	if got := string(<-one.Frames()); got != want {
		t.Errorf("frame = %q", got)
	}
	if len(two.frames) != 0 {
		t.Error("a change leaked to another show")
	}
	h.resyncAll()
	if got := string(<-two.Frames()); !strings.Contains(got, `event: ready`) || !strings.Contains(got, `"showId":2`) {
		t.Errorf("resync = %q", got)
	}
}

func TestLimitsAndClosing(t *testing.T) {
	h := newHub(1, 2)
	a, b := join(t, h, 1), join(t, h, 1)
	if _, ok := h.Join(1); ok {
		t.Error("joined past the limit")
	}
	h.Leave(a)
	h.Leave(a) // Twice is harmless.
	if h.Clients() != 1 {
		t.Errorf("%d clients", h.Clients())
	}
	join(t, h, 2)

	h.Close()
	h.Close()
	if !isGone(b) {
		t.Error("closing should end open streams")
	}
	if _, ok := h.Join(1); ok {
		t.Error("joined a closed hub")
	}
}

func TestClientsComeAndGoDuringDelivery(t *testing.T) {
	h := newHub(2, 1000)
	stop := make(chan struct{})
	var senders, clients sync.WaitGroup
	for show := range 3 {
		senders.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					h.DeliverLocally(show, []SeatChange{{ID: 1, Status: "held"}})
				}
			}
		})
	}
	for i := range 50 {
		clients.Go(func() {
			for range 100 {
				c, ok := h.Join(i % 3)
				if !ok {
					continue
				}
				select {
				case <-c.Frames():
				case <-c.Gone():
				}
				h.Leave(c)
			}
		})
	}
	clients.Wait()
	close(stop)
	senders.Wait()
	if h.Clients() != 0 || len(h.shows) != 0 {
		t.Errorf("%d clients and %d shows left behind", h.Clients(), len(h.shows))
	}
}

func BenchmarkDeliver(b *testing.B) {
	for _, n := range []int{100, 1000, 10_000} {
		b.Run(fmt.Sprint(n, "_clients"), func(b *testing.B) {
			h := newHub(64, n)
			done := make(chan struct{})
			var wg sync.WaitGroup
			for range n {
				c := join(b, h, 1)
				wg.Go(func() {
					for {
						select {
						case <-c.Frames():
						case <-done:
							return
						}
					}
				})
			}
			seats := []SeatChange{{ID: 1, Status: "held"}, {ID: 2, Status: "held"}}
			b.ReportAllocs()
			for b.Loop() {
				h.DeliverLocally(1, seats)
			}
			close(done)
			wg.Wait()
		})
	}
}
