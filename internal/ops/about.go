package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"golang.org/x/sync/errgroup"

	"seatswift/internal/buildinfo"
	"seatswift/internal/postgres"
	"seatswift/internal/worker"
)

// InstanceID tells instances apart without giving away a host name, because
// About can be read without logging in. It is also in the startup log.
var InstanceID = instanceID(worker.Instance)

func instanceID(instance string) string {
	sum := sha256.Sum256([]byte(instance))
	return hex.EncodeToString(sum[:4])
}

// About describes one running instance: what code it is, and whether it can
// reach what it needs. Everything in it is safe to show to anyone.
type About struct {
	Success     bool           `json:"success"`
	Build       buildinfo.Info `json:"build"`
	Environment string         `json:"environment"`
	Instance    string         `json:"instance"`
	StartedAt   time.Time      `json:"startedAt"`
	Database    string         `json:"database"`
	Redis       string         `json:"redis"`
	// Schema is the newest migration applied, or nil if Postgres didn't answer.
	Schema *string   `json:"schema"`
	Now    time.Time `json:"now"`
}

// About never fails. It is for finding out what's wrong, so it has to work when
// something is.
func (s *Service) About(ctx context.Context) About {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	a := About{
		Success: true, Build: buildinfo.Get(), Environment: s.cfg.Env, Instance: InstanceID,
		StartedAt: s.started.UTC(), Database: "down", Redis: "down", Now: time.Now().UTC(),
	}
	var checks errgroup.Group
	checks.Go(func() error {
		var newest *string
		err := s.db.Run(ctx, func(ctx context.Context, q postgres.Querier) error {
			return q.QueryRow(ctx, "SELECT max(name) FROM schema_migrations").Scan(&newest)
		})
		if err == nil {
			a.Database, a.Schema = "up", newest
		}
		return nil
	})
	checks.Go(func() error {
		if s.redis.Ping(ctx) == nil {
			a.Redis = "up"
		}
		return nil
	})
	_ = checks.Wait()
	return a
}
