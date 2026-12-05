// Package testkit gives each test its own real Postgres database, so tests run
// in parallel and never see each other's rows.
package testkit

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"seatswift/internal/config"
	"seatswift/internal/postgres"
	"seatswift/migrations"
)

const templateLockKey = 7246199

// fixtures is what every test can assume exists: one screen of 300 seats.
const fixtures = `
	INSERT INTO screens (name) VALUES ('Screen 1'), ('Screen 2');
	INSERT INTO seats (screen_id, row_number, col_number, seat_code, price_paise)
	SELECT s, r, c, chr(64 + r) || c,
	       CASE WHEN r <= 5 THEN 20000 WHEN r <= 10 THEN 30000 ELSE 40000 END
	FROM generate_series(1, 2) s, generate_series(1, 15) r, generate_series(1, 20) c
	ORDER BY s, r, c;`

func adminURL(t testing.TB) string {
	t.Helper()
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DATABASE_URL must be set in CI")
		}
		t.Skip("TEST_DATABASE_URL is not set, see docker-compose.yml")
	}
	return raw
}

func withDatabase(raw, name string) string {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	u.Path = "/" + name
	return u.String()
}

// EmptyDatabase creates a database with nothing in it.
func EmptyDatabase(t testing.TB) string {
	t.Helper()
	return createDatabase(t, "template1")
}

// Database creates a migrated database holding the shared fixtures. Copying a
// template takes milliseconds, where running the migrations would not.
func Database(t testing.TB) string {
	t.Helper()
	adminURL(t)
	name, err := templateOnce()
	if err != nil {
		t.Fatalf("build template database: %v", err)
	}
	return createDatabase(t, name)
}

func createDatabase(t testing.TB, template string) string {
	t.Helper()
	admin := adminURL(t)
	name := "t_" + strings.ToLower(rand.Text())[:16]

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	exec(t, ctx, admin, fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", name, template))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		exec(t, ctx, admin, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name))
	})
	return withDatabase(admin, name)
}

func exec(t testing.TB, ctx context.Context, databaseURL, sql string) {
	t.Helper()
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatalf("connect to test postgres: %v", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// templateOnce builds the template, named after the schema it holds. Packages
// are tested in separate processes, so an advisory lock picks who builds it.
var templateOnce = sync.OnceValues(func() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	hash := sha256.New()
	files, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		return "", err
	}
	for _, file := range files {
		sql, err := fs.ReadFile(migrations.FS, file)
		if err != nil {
			return "", err
		}
		hash.Write(sql)
	}
	hash.Write([]byte(fixtures))
	name := "tpl_" + hex.EncodeToString(hash.Sum(nil))[:16]

	admin, err := pgx.Connect(ctx, os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		return "", err
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(templateLockKey)); err != nil {
		return "", err
	}

	var exists bool
	if err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", name).Scan(&exists); err != nil {
		return "", err
	}
	if exists {
		return name, nil
	}

	// Built under another name, so a crash halfway can't leave a bad template.
	building := name + "_building"
	for _, sql := range []string{
		"DROP DATABASE IF EXISTS " + building + " WITH (FORCE)",
		"CREATE DATABASE " + building,
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			return "", err
		}
	}
	target := withDatabase(os.Getenv("TEST_DATABASE_URL"), building)
	if _, err := postgres.Migrate(ctx, target, migrations.FS); err != nil {
		return "", err
	}
	conn, err := pgx.Connect(ctx, target)
	if err != nil {
		return "", err
	}
	_, err = conn.Exec(ctx, fixtures)
	conn.Close(ctx)
	if err != nil {
		return "", err
	}
	_, err = admin.Exec(ctx, "ALTER DATABASE "+building+" RENAME TO "+name)
	return name, err
})

// DBConfig returns roomy limits, which a test can tighten.
func DBConfig(databaseURL string) config.DB {
	return config.DB{
		URL:            databaseURL,
		MaxConns:       10,
		AcquireTimeout: 5 * time.Second,
		QueryTimeout:   10 * time.Second,
		MaxQueue:       1000,
	}
}

func OpenDB(t testing.TB, cfg config.DB) *postgres.DB {
	t.Helper()
	db, err := postgres.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

// Eventually polls until check passes, so tests never sleep for a guessed time.
func Eventually(t testing.TB, within time.Duration, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", within, what)
}
