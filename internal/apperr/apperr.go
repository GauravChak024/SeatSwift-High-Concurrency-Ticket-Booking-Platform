// Package apperr defines errors that are safe to show to API clients. Anything
// else is treated as a bug: logged in full, and answered with a plain 500, so
// SQL and driver messages never reach a response.
package apperr

import "net/http"

type Error struct {
	Status  int
	Code    string
	Message string
	// Extra fields are merged into the JSON body.
	Extra map[string]any
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Is matches on Code, so errors.Is works against a freshly built error.
func (e *Error) Is(target error) bool {
	other, ok := target.(*Error)
	return ok && other.Code == e.Code
}

func (e *Error) With(key string, value any) *Error {
	if e.Extra == nil {
		e.Extra = map[string]any{}
	}
	e.Extra[key] = value
	return e
}

func New(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

func BadRequest(code, message string) *Error {
	return New(http.StatusBadRequest, code, message)
}

func Validation(message string) *Error { return BadRequest("VALIDATION_ERROR", message) }

func Unauthorized(code, message string) *Error {
	return New(http.StatusUnauthorized, code, message)
}

func Forbidden(message string) *Error {
	return New(http.StatusForbidden, "FORBIDDEN", message)
}

func NotFound(code, message string) *Error {
	return New(http.StatusNotFound, code, message)
}

func Conflict(code, message string) *Error {
	return New(http.StatusConflict, code, message)
}

func Gone(code, message string) *Error { return New(http.StatusGone, code, message) }

func TooMany(code, message string) *Error {
	return New(http.StatusTooManyRequests, code, message)
}

func Unavailable(code, message string) *Error {
	return New(http.StatusServiceUnavailable, code, message)
}
