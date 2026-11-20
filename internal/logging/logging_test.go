package logging

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestRedactsCredentials(t *testing.T) {
	var out bytes.Buffer
	log := New(&out, slog.LevelInfo)

	log.Info("oops", "password", "hunter2", "password_hash", "hunter3",
		slog.Group("user", "token", "hunter4", "email", "a@example.test"))

	if strings.Contains(out.String(), "hunter") {
		t.Errorf("secret reached the log: %s", out.String())
	}
	if !strings.Contains(out.String(), "a@example.test") {
		t.Errorf("ordinary field was lost: %s", out.String())
	}
}

func TestAddsRequestID(t *testing.T) {
	var out bytes.Buffer
	log := New(&out, slog.LevelInfo).With("component", "x")

	log.InfoContext(WithRequestID(t.Context(), "req-12345678"), "hello")

	if !strings.Contains(out.String(), `"requestId":"req-12345678"`) {
		t.Errorf("no request id: %s", out.String())
	}
}
