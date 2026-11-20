package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func lookup(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(lookup(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.Env != Development || c.HTTPAddr != ":3000" || c.LogLevel != slog.LevelInfo {
		t.Errorf("unexpected defaults: %+v", c)
	}
}

func TestLoadReportsEveryProblemAtOnce(t *testing.T) {
	_, err := Load(lookup(map[string]string{
		"APP_ENV":            "staging-ish",
		"DB_MAX_CONNS":       "lots",
		"DB_ACQUIRE_TIMEOUT": "5",
	}))
	if err == nil {
		t.Fatal("want an error")
	}
	for _, key := range []string{"APP_ENV", "DB_MAX_CONNS", "DB_ACQUIRE_TIMEOUT"} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error does not mention %s: %v", key, err)
		}
	}
}

func TestLoadNeverEchoesValues(t *testing.T) {
	_, err := Load(lookup(map[string]string{"DB_MAX_CONNS": "hunter2"}))
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("value leaked into the error: %v", err)
	}
}

func TestDotEnvSitsUnderTheEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	content := "# comment\nHTTP_ADDR=:4000\nREQUEST_TIMEOUT=\"3s\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Load(WithDotEnv(path, lookup(map[string]string{"HTTP_ADDR": ":5000"})))
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPAddr != ":5000" {
		t.Errorf("HTTPAddr = %s, the real environment should win", c.HTTPAddr)
	}
	if c.RequestTimeout != 3*time.Second {
		t.Errorf("RequestTimeout = %s, want the file's 3s", c.RequestTimeout)
	}
}
