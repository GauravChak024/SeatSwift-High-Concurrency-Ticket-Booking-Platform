// Package logging builds the JSON logger and carries request IDs through
// contexts.
package logging

import (
	"context"
	"io"
	"log/slog"
	"strings"
)

// Redaction is a safety net. Credentials shouldn't reach a log call at all.
var secretKeys = map[string]bool{
	"password": true, "passwordhash": true, "newpassword": true,
	"otp": true, "token": true, "authorization": true, "secret": true,
	"databaseurl": true,
}

func redact(_ []string, attr slog.Attr) slog.Attr {
	if secretKeys[strings.ToLower(strings.ReplaceAll(attr.Key, "_", ""))] {
		return slog.String(attr.Key, "[redacted]")
	}
	return attr
}

func New(w io.Writer, level slog.Level) *slog.Logger {
	base := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: redact})
	return slog.New(contextHandler{base}).With("service", "seatswift")
}

type requestIDKey struct{}

func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// contextHandler adds the request ID to every line logged with a context, so a
// query failure can be traced back to the request that caused it.
type contextHandler struct{ slog.Handler }

func (h contextHandler) Handle(ctx context.Context, record slog.Record) error {
	if id := RequestID(ctx); id != "" {
		record.AddAttrs(slog.String("requestId", id))
	}
	return h.Handler.Handle(ctx, record)
}

func (h contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return contextHandler{h.Handler.WithAttrs(attrs)}
}

func (h contextHandler) WithGroup(name string) slog.Handler {
	return contextHandler{h.Handler.WithGroup(name)}
}
