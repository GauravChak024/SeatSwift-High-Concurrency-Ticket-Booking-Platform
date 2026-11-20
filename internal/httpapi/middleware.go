package httpapi

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"regexp"
	"runtime/debug"
	"strconv"
	"time"

	"seatswift/internal/logging"
)

// nginx's convention for "client closed request". Only ever seen in metrics.
const statusClientClosed = 499

var requestIDPattern = regexp.MustCompile(`^[\w-]{8,64}$`)

// recorder remembers the status for logs and metrics. Unwrap lets
// http.ResponseController reach Flush and the write deadline underneath.
type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(p)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// observe is the outermost layer: request ID, panic recovery, access log and
// latency. It must wrap the mux directly, because the mux records the matched
// pattern on the request it was given and a copy made in between would hide it.
func (s *Server) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()

		// Accept an upstream ID only if it looks like one: it ends up in logs.
		id := r.Header.Get("X-Request-Id")
		if !requestIDPattern.MatchString(id) {
			id = rand.Text()
		}
		w.Header().Set("X-Request-Id", id)

		r = r.WithContext(logging.WithRequestID(r.Context(), id))
		rec := &recorder{ResponseWriter: w}

		defer func() {
			if panicked := recover(); panicked != nil {
				if err, ok := panicked.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(panicked)
				}
				s.log.ErrorContext(r.Context(), "panic in handler", "panic", panicked, "stack", string(debug.Stack()))
				if rec.status == 0 {
					s.writeError(rec, r, errPanic)
				}
			}

			// The pattern, never the raw URL, keeps label cardinality bounded.
			route := r.Pattern
			if route == "" || route == "/" {
				route = "unmatched"
			}
			elapsed := time.Since(started)
			s.metrics.HTTPDuration.WithLabelValues(r.Method, route, strconv.Itoa(rec.status)).Observe(elapsed.Seconds())
			s.logRequest(r, route, rec.status, elapsed)
		}()

		next.ServeHTTP(rec, r)
	})
}

var errPanic = errors.New("handler panicked")

func (s *Server) logRequest(r *http.Request, route string, status int, elapsed time.Duration) {
	switch r.URL.Path {
	case "/healthz", "/readyz", "/metrics":
		return
	}
	log := s.log.InfoContext
	if status >= 500 {
		log = s.log.ErrorContext
	}
	log(r.Context(), "request", "method", r.Method, "path", r.URL.Path, "route", route,
		"status", status, "ms", float64(elapsed.Microseconds())/1000)
}

// deadline bounds the whole request, whatever it ends up waiting for.
func (s *Server) deadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}
