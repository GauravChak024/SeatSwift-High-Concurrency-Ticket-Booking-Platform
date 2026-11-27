package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"

	"seatswift/internal/apperr"
	"seatswift/internal/logging"
	"seatswift/internal/postgres"
)

const maxBodyBytes = 100 << 10

// body is the shape of every ad-hoc JSON response.
type body map[string]any

// handlerFunc returns its error instead of writing it, so there is exactly one
// place that turns errors into responses.
type handlerFunc func(w http.ResponseWriter, r *http.Request) error

func (s *Server) handle(h handlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			s.writeError(w, r, err)
		}
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode response: %w", err)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(raw) // The client has gone if this fails.
	return nil
}

func ok(w http.ResponseWriter, value any) error { return writeJSON(w, http.StatusOK, value) }

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	// The client hung up. Nobody is listening, and it isn't our failure.
	if r.Context().Err() != nil && errors.Is(err, r.Context().Err()) {
		w.WriteHeader(statusClientClosed)
		return
	}

	failure, expected := errors.AsType[*apperr.Error](err)
	switch {
	case expected:
	case postgres.IsTransient(err):
		// Saying "busy" rather than "broken" lets clients, load balancers and
		// Stripe's webhook delivery back off and try again.
		s.log.ErrorContext(r.Context(), "database unavailable", "err", err)
		failure = apperr.Unavailable("DATABASE_UNAVAILABLE", "The service is busy or briefly unavailable. Please try again.")
	default:
		s.log.ErrorContext(r.Context(), "unhandled error", "err", err, "path", r.URL.Path)
		failure = apperr.New(http.StatusInternalServerError, "INTERNAL_ERROR", "Something went wrong. Please try again.")
	}

	response := body{"success": false, "code": failure.Code, "error": failure.Message}
	maps.Copy(response, failure.Extra)
	if failure.Status >= 500 {
		response["requestId"] = logging.RequestID(r.Context())
	}
	if failure.Status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "2")
	}
	_ = writeJSON(w, failure.Status, response)
}

// isExpected reports whether err is already fit to show a client, or is an
// outage that writeError knows how to describe.
func isExpected(err error) bool {
	_, ok := errors.AsType[*apperr.Error](err)
	return ok || postgres.IsTransient(err)
}

// decode reads a JSON body into T. Unknown fields are ignored, so a client that
// sends more than this version reads isn't turned away.
func decode[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	var value T
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&value)
	if err == nil {
		return value, nil
	}

	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		return value, apperr.New(http.StatusRequestEntityTooLarge, "BAD_REQUEST", "Request body is too large")
	}
	if typeErr, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return value, apperr.Validation(fmt.Sprintf("%s: invalid value", typeErr.Field))
	}
	if problem, ok := errors.AsType[*apperr.Error](err); ok {
		return value, problem
	}
	if errors.Is(err, io.EOF) {
		return value, apperr.Validation("A JSON body is required")
	}
	return value, apperr.BadRequest("BAD_REQUEST", "Invalid JSON: "+strings.TrimPrefix(err.Error(), "json: "))
}
