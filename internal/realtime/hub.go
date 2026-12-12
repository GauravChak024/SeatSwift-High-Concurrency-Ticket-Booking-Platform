// Package realtime pushes seat changes to browsers.
//
// A browser is connected to whichever instance the load balancer picked, while a
// change can happen on any of them. So changes go through Redis Pub/Sub, every
// instance hears all of them, and each forwards to its own clients.
//
// Delivery is best effort. A client that missed something is told to fetch the
// map again, and Postgres refuses a stale choice either way.
package realtime

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/redis/go-redis/v9"

	"seatswift/internal/config"
	"seatswift/internal/metrics"
	"seatswift/internal/redisx"
)

const channel = "seats:"

// SeatChange is one seat's new status.
type SeatChange struct {
	ID     int    `json:"id"`
	Status string `json:"status"`
}

type message struct {
	ShowID int          `json:"showId"`
	Seats  []SeatChange `json:"seats"`
}

// Client is one open stream. Its goroutine reads Frames and writes them to the
// browser. The hub never waits for it.
type Client struct {
	frames chan []byte
	gone   chan struct{}
	leave  sync.Once
	show   int
}

// Frames carries events ready to write. Slices are shared between clients and
// must not be modified.
func (c *Client) Frames() <-chan []byte { return c.frames }

// Gone closes when the hub wants the stream to end: it fell too far behind, or
// the server is shutting down.
func (c *Client) Gone() <-chan struct{} { return c.gone }

func (c *Client) dismiss() { c.leave.Do(func() { close(c.gone) }) }

// Hub fans changes out to this instance's clients.
type Hub struct {
	redis   *redisx.Client
	metrics *metrics.Metrics
	cfg     config.Realtime
	log     *slog.Logger

	mu     sync.RWMutex
	shows  map[int]map[*Client]struct{}
	closed bool
	count  atomic.Int64
	onFree []func(show, seat int)
}

// OnFree registers a function to call when a seat becomes free anywhere. It must
// be called before Listen.
func (h *Hub) OnFree(f func(show, seat int)) { h.onFree = append(h.onFree, f) }

func (h *Hub) tellOfFreeSeats(payload []byte) {
	if !bytes.Contains(payload, []byte(`"free"`)) {
		return // Most messages, so don't decode those.
	}
	var m message
	if json.Unmarshal(payload, &m) != nil {
		return
	}
	for _, seat := range m.Seats {
		if seat.Status == "free" {
			for _, f := range h.onFree {
				f(m.ShowID, seat.ID)
			}
		}
	}
}

func NewHub(client *redisx.Client, m *metrics.Metrics, cfg config.Realtime, log *slog.Logger) *Hub {
	return &Hub{redis: client, metrics: m, cfg: cfg, log: log, shows: map[int]map[*Client]struct{}{}}
}

// Join adds a client for a show. It returns false if the hub is full or closing,
// and the browser then falls back to polling. Every Join needs a Leave.
func (h *Hub) Join(show int) (*Client, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.count.Load() >= int64(h.cfg.MaxClients) {
		return nil, false
	}
	c := &Client{frames: make(chan []byte, h.cfg.Buffer), gone: make(chan struct{}), show: show}
	if h.shows[show] == nil {
		h.shows[show] = map[*Client]struct{}{}
	}
	h.shows[show][c] = struct{}{}
	h.metrics.StreamClients.Set(float64(h.count.Add(1)))
	return c, true
}

func (h *Hub) Leave(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.shows[c.show][c]; !ok {
		return
	}
	delete(h.shows[c.show], c)
	if len(h.shows[c.show]) == 0 {
		delete(h.shows, c.show)
	}
	h.metrics.StreamClients.Set(float64(h.count.Add(-1)))
}

// offer queues a frame without ever blocking. A client whose buffer is full is
// dismissed: skipping the frame would leave it showing a sold seat as free with
// no way to notice, while a reconnect makes it fetch the map again.
func (h *Hub) offer(c *Client, frame []byte) {
	select {
	case c.frames <- frame:
	case <-c.gone:
	default:
		c.dismiss()
		h.metrics.StreamDrops.Inc()
	}
}

func (h *Hub) deliver(show int, payload []byte) {
	h.tellOfFreeSeats(payload)

	// Built once, however many clients there are.
	frame := make([]byte, 0, len(payload)+32)
	frame = append(frame, "event: seats\ndata: "...)
	frame = append(frame, payload...)
	frame = append(frame, "\n\n"...)

	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.shows[show] {
		h.offer(c, frame)
	}
}

// ReadyFrame tells a browser to check its map against the server's.
func ReadyFrame(show int) []byte {
	return []byte("event: ready\ndata: {\"showId\":" + strconv.Itoa(show) + "}\n\n")
}

func (h *Hub) resyncAll() {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for show, clients := range h.shows {
		frame := ReadyFrame(show)
		for c := range clients {
			h.offer(c, frame)
		}
	}
}

// Listen forwards changes from every instance until ctx ends.
func (h *Hub) Listen(ctx context.Context) {
	first := true
	h.redis.Subscribe(ctx, channel,
		func() {
			// Pub/Sub keeps nothing for a subscriber that was away, so after a
			// reconnect nobody knows what was missed.
			if !first {
				h.log.Info("seat updates reconnected, clients told to resync")
				h.resyncAll()
			}
			first = false
		},
		func(id, payload string) {
			if show, err := strconv.Atoi(id); err == nil {
				h.deliver(show, []byte(payload))
			}
		})
}

// Close ends every stream and refuses new ones. An HTTP server can't finish
// shutting down while streams are open, because they never end by themselves.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for _, clients := range h.shows {
		for c := range clients {
			c.dismiss()
		}
	}
}

func (h *Hub) Clients() int { return int(h.count.Load()) }

func encode(show int, seats []SeatChange) []byte {
	raw, _ := json.Marshal(message{ShowID: show, Seats: seats}) // Ints and strings always encode.
	return raw
}

// PublishIn adds the changes to a pipeline, to reach every instance.
func (h *Hub) PublishIn(ctx context.Context, pipe redis.Pipeliner, show int, seats []SeatChange) {
	pipe.Publish(ctx, h.redis.Key(channel, strconv.Itoa(show)), encode(show, seats))
}

// DeliverLocally is for when Redis is down. Clients of this instance still get
// the change, and others catch up with their next resync.
func (h *Hub) DeliverLocally(show int, seats []SeatChange) { h.deliver(show, encode(show, seats)) }
