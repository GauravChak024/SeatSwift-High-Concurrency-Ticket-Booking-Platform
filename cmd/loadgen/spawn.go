package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// cluster is a set of API processes on a throwaway database.
type cluster struct {
	urls  []string
	admin []string
	db    string
	stop  func()
}

// spawn creates a database, migrates it and starts n instances of the binary.
// Settings in this process's environment are passed on, so a run can be changed
// with, say, SEAT_HOLD_FAST_PATH=false.
func spawn(ctx context.Context, o options, n int, binary, adminDB, redisAddr string) (_ *cluster, err error) {
	name := "bench_" + strings.ToLower(rand.Text())[:10]
	if err := execSQL(ctx, adminDB, "CREATE DATABASE "+name); err != nil {
		return nil, fmt.Errorf("create database: %w", err)
	}
	u, err := url.Parse(adminDB)
	if err != nil {
		return nil, err
	}
	u.Path = "/" + name

	var processes []*exec.Cmd
	c := &cluster{db: u.String()}
	c.stop = sync.OnceFunc(func() {
		for _, p := range processes {
			_ = p.Process.Kill()
			_ = p.Wait()
		}
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := execSQL(cleanCtx, adminDB, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			fmt.Fprintln(os.Stderr, "loadgen: database left behind:", err)
		}
	})
	defer func() {
		if err != nil {
			c.stop()
		}
	}()

	if binary, err = filepath.Abs(binary); err != nil {
		return nil, err
	}
	base := []string{
		"APP_ENV=test", "LOG_LEVEL=error", "RATE_LIMIT_ENABLED=false", "BOOKING_WINDOW_DAYS=14",
		"DB_MAX_CONNS=25", "DB_ACQUIRE_TIMEOUT=10s", "REQUEST_TIMEOUT=15s", "SEAT_HOLD_STALE_AFTER=30s",
		"DATABASE_URL=" + c.db, "REDIS_ADDR=" + redisAddr, "REDIS_PREFIX=" + name + ":",
		"JWT_SECRET=" + o.jwtSecret, "STRIPE_WEBHOOK_SECRET=" + o.webhookSecret,
	}
	command := func(args string, extra ...string) *exec.Cmd {
		cmd := exec.Command(binary, args)
		// Later entries win, so the caller's environment can override these.
		cmd.Env = append(append(base, os.Environ()...), extra...)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		cmd.Dir = os.TempDir() // Away from any .env file.
		return cmd
	}

	migrate := command("migrate", "LOG_LEVEL=error")
	if err = migrate.Run(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	for i := range n {
		public, private := freeAddr(), freeAddr()
		p := command("api", "HTTP_ADDR="+public, "ADMIN_ADDR="+private, fmt.Sprintf("RUN_WORKERS=%t", i == 0))
		if err = p.Start(); err != nil {
			return nil, err
		}
		processes = append(processes, p)
		c.urls = append(c.urls, "http://"+public)
		c.admin = append(c.admin, "http://"+private)
	}
	for _, instance := range c.urls {
		if err = waitReady(ctx, instance); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func execSQL(ctx context.Context, databaseURL, sql string) error {
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, sql)
	return err
}

func freeAddr() string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer listener.Close()
	return listener.Addr().String()
}

func waitReady(ctx context.Context, base string) error {
	for range 200 {
		response, err := http.Get(base + "/readyz")
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return fmt.Errorf("%s did not become ready", base)
}

// saveProfile downloads one profile from an instance's admin port.
func saveProfile(base, path, file string) {
	response, err := http.Get(base + path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadgen: profile:", err)
		return
	}
	defer response.Body.Close()
	out, err := os.Create(file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadgen: profile:", err)
		return
	}
	defer out.Close()
	_, _ = io.Copy(out, response.Body)
}
