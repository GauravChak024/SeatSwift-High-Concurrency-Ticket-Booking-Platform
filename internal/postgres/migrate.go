package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

const migrationLockKey = 7246130

type migration struct {
	name     string
	sql      string
	checksum string
}

func loadMigrations(files fs.FS) ([]migration, error) {
	names, err := fs.Glob(files, "*.sql")
	if err != nil {
		return nil, err
	}
	slices.Sort(names)

	migrations := make([]migration, 0, len(names))
	for _, name := range names {
		raw, err := fs.ReadFile(files, name)
		if err != nil {
			return nil, err
		}
		// Normalised, so a Windows checkout gives the same checksum.
		sql := strings.ReplaceAll(string(raw), "\r\n", "\n")
		sum := sha256.Sum256([]byte(sql))
		migrations = append(migrations, migration{name, sql, hex.EncodeToString(sum[:])})
	}
	return migrations, nil
}

// Migrate applies each file once, in order, in its own transaction. The advisory
// lock lets several instances boot together, and the checksum catches a
// migration that was edited after it ran.
func Migrate(ctx context.Context, databaseURL string, files fs.FS) (applied []string, err error) {
	migrations, err := loadMigrations(files)
	if err != nil {
		return nil, err
	}

	// A connection of its own: the pool's statement timeout is too short for DDL.
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", int64(migrationLockKey)); err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			name       TEXT PRIMARY KEY,
			checksum   CHAR(64) NOT NULL,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
		return nil, err
	}

	done := map[string]string{}
	rows, err := conn.Query(ctx, "SELECT name, checksum FROM schema_migrations")
	if err != nil {
		return nil, err
	}
	var name, checksum string
	if _, err := pgx.ForEachRow(rows, []any{&name, &checksum}, func() error {
		done[name] = checksum
		return nil
	}); err != nil {
		return nil, err
	}

	for _, m := range migrations {
		if previous, ok := done[m.name]; ok {
			if previous != m.checksum {
				return applied, fmt.Errorf("migration %s was edited after it was applied", m.name)
			}
			continue
		}

		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, m.sql); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (name, checksum) VALUES ($1, $2)", m.name, m.checksum)
			return err
		})
		if err != nil {
			return applied, fmt.Errorf("migration %s failed: %w", m.name, err)
		}
		applied = append(applied, m.name)
	}
	return applied, nil
}
