package httpapi

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"

	"seatswift/internal/apperr"
	"seatswift/internal/realtime"
)

const (
	streamPattern = "GET /api/shows/{id}/seats/stream"
	// A browser that can't take a write in this long is treated as gone.
	streamWriteTimeout = 10 * time.Second
	maxCoalesced       = 32 << 10
)

// seatStream holds a Server-Sent Events connection open. Each one costs a
// goroutine and a small buffer.
func (s *Server) seatStream(w http.ResponseWriter, r *http.Request) error {
	show, err := pathID(r, "id")
	if err != nil {
		return err
	}
	if err := s.catalog.RequireShow(r.Context(), show); err != nil {
		return err
	}
	client, joined := s.hub.Join(show)
	if !joined {
		return apperr.Unavailable("STREAM_UNAVAILABLE", "Too many live connections, falling back to polling")
	}
	defer s.hub.Leave(client)

	conn := http.NewResponseController(w)
	send := func(p []byte) error {
		// Replaces the server's write deadline, which covers a whole response and
		// would cut the stream off when it passed.
		_ = conn.SetWriteDeadline(time.Now().Add(streamWriteTimeout))
		if _, err := w.Write(p); err != nil {
			return err
		}
		return conn.Flush()
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no") // nginx would hold events back otherwise.
	w.WriteHeader(http.StatusOK)

	// Everyone reconnects when an instance stops. A random delay spreads them
	// out, so the instances left don't get the whole crowd in one second.
	hello := fmt.Appendf(nil, "retry: %d\n\n", 1000+rand.IntN(4000))
	if send(append(hello, realtime.ReadyFrame(show)...)) != nil {
		return nil
	}

	heartbeat := time.NewTicker(s.cfg.Realtime.Heartbeat)
	defer heartbeat.Stop()
	var buffer bytes.Buffer
	for {
		select {
		case <-r.Context().Done():
			return nil
		case <-client.Gone():
			return nil
		case <-heartbeat.C:
			// A comment line. It keeps proxies from closing a quiet connection.
			if send([]byte(": keep-alive\n\n")) != nil {
				return nil
			}
		case frame := <-client.Frames():
			// Whatever else is waiting goes in the same write. In a busy sale
			// that is one system call instead of dozens.
			buffer.Reset()
			buffer.Write(frame)
			for more := true; more && buffer.Len() < maxCoalesced; {
				select {
				case next := <-client.Frames():
					buffer.Write(next)
				default:
					more = false
				}
			}
			if send(buffer.Bytes()) != nil {
				return nil
			}
		}
	}
}
