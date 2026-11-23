package app_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"seatswift/internal/app"
	"seatswift/internal/config"
	"seatswift/internal/testkit"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func newApp(t *testing.T, databaseURL string) *app.App {
	t.Helper()
	cfg, err := config.Load(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg.DB = testkit.DBConfig(databaseURL)
	cfg.Redis = testkit.RedisConfig(t)
	cfg.HTTPAddr, cfg.AdminAddr = "127.0.0.1:0", "127.0.0.1:0"
	a, err := app.New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func get(a *app.App, path string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	return w
}

func TestProbes(t *testing.T) {
	up := newApp(t, testkit.Database(t))
	defer up.Close()
	if w := get(up, "/readyz"); w.Code != 200 || !strings.Contains(w.Body.String(), `"ready"`) {
		t.Errorf("readyz with a database: %d %s", w.Code, w.Body)
	}

	// Without Redis it still sells, so it must stay in rotation.
	cfg := testkit.Config(t)
	cfg.Redis.Addr = "127.0.0.1:1"
	degraded, err := app.New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer degraded.Close()
	if w := get(degraded, "/readyz"); w.Code != 200 || !strings.Contains(w.Body.String(), `"degraded"`) {
		t.Errorf("readyz without redis: %d %s", w.Code, w.Body)
	}

	// Nothing listens on port 1.
	down := newApp(t, "postgres://nobody:nothing@127.0.0.1:1/none")
	defer down.Close()
	if w := get(down, "/healthz"); w.Code != 200 {
		t.Errorf("healthz must not depend on the database: %d", w.Code)
	}
	if w := get(down, "/readyz"); w.Code != 503 || !strings.Contains(w.Body.String(), `"down"`) {
		t.Errorf("readyz without a database: %d %s", w.Code, w.Body)
	}
}

func TestRequestHandling(t *testing.T) {
	a := newApp(t, testkit.Database(t))
	defer a.Close()

	w := get(a, "/nope", "X-Request-Id", "upstream-id-1")
	var response struct{ Code string }
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != 404 || response.Code != "NOT_FOUND" {
		t.Errorf("unknown route: %d %s", w.Code, w.Body)
	}
	if got := w.Header().Get("X-Request-Id"); got != "upstream-id-1" {
		t.Errorf("request id = %q, want the one we sent", got)
	}

	w = get(a, "/healthz", "X-Request-Id", "bad id\nforged=line")
	if got := w.Header().Get("X-Request-Id"); strings.Contains(got, "forged") || len(got) < 8 {
		t.Errorf("accepted an unsafe request id: %q", got)
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("security headers missing")
	}

	metrics, _ := io.ReadAll(get(a, "/metrics").Body)
	if !strings.Contains(string(metrics), `route="GET /healthz"`) || strings.Contains(string(metrics), "/nope") {
		t.Error("metrics must be labelled by route pattern, never by raw URL")
	}
}

func TestServeStopsCleanly(t *testing.T) {
	a := newApp(t, testkit.Database(t))
	ctx, cancel := context.WithCancel(t.Context())

	stopped := make(chan error, 1)
	go func() { stopped <- a.Serve(ctx) }()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("shutdown returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown hung")
	}
}
