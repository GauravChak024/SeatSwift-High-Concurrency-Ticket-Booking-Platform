// Command seatswift is the whole backend in one binary.
//
//	seatswift api          serve HTTP, and run the workers unless RUN_WORKERS=false
//	seatswift worker       run only the background workers
//	seatswift migrate      apply database migrations
//	seatswift seed         add a demo line-up and demo users
//	seatswift version      print which code this is
//	seatswift healthcheck  probe a running API, for container health checks
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"seatswift/internal/app"
	"seatswift/internal/buildinfo"
	"seatswift/internal/config"
	"seatswift/internal/logging"
	"seatswift/internal/postgres"
	"seatswift/migrations"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "seatswift:", err)
		stop() // os.Exit skips deferred calls.
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	command := "api"
	if len(args) > 0 {
		command = args[0]
	}

	if command == "version" { // Before the configuration, which may be what's broken.
		return json.NewEncoder(out).Encode(buildinfo.Get())
	}

	cfg, err := config.Load(config.WithDotEnv(".env", getenv))
	if err != nil {
		return err
	}
	log := logging.New(out, cfg.LogLevel)

	switch command {
	case "api":
		a, err := app.New(cfg, log)
		if err != nil {
			return err
		}
		return a.Serve(ctx)

	case "worker":
		a, err := app.New(cfg, log)
		if err != nil {
			return err
		}
		return a.Work(ctx)

	case "migrate":
		applied, err := postgres.Migrate(ctx, cfg.DB.URL, migrations.FS)
		if err != nil {
			return err
		}
		log.Info("database is up to date", "applied", applied)
		return nil

	case "seed":
		a, err := app.New(cfg, log)
		if err != nil {
			return err
		}
		defer a.Close()
		return a.Seed(ctx)

	case "healthcheck":
		return healthcheck(ctx, cfg.HTTPAddr)

	default:
		return fmt.Errorf("unknown command %q", command)
	}
}

// healthcheck exists because the runtime image has no shell or curl.
func healthcheck(ctx context.Context, addr string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+port+"/healthz", nil)
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("unhealthy: %s", response.Status)
	}
	return nil
}
