// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/migrations/runner.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package migrations

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5"
	dbmigrations "github.com/skylab-kulubu/skymail-backend/db/migrations"
)

// LockName names the session advisory lock (hashtextextended(LockName, 0))
// a process holds from before it reads the migration version until it is
// through, so a task starting while another migrates waits instead of
// reading a dirty version.
const LockName = "skymail-backend migrations"

const (
	// LockWait bounds the wait for another process's migrations.
	LockWait = 5 * time.Minute
	lockPoll = 500 * time.Millisecond
)

// Run applies the embedded migrations to databaseURL and returns the version
// it is at. It holds LockName throughout; once it holds the lock it is not cut
// off by ctx, so a migration is never left half done by a stop signal. A
// database with tables but no schema_migrations is refused: it is not one
// SkyMail made.
func Run(ctx context.Context, databaseURL string) (uint, error) {
	databaseURL = withoutPoolSettings(databaseURL)
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		return 0, fmt.Errorf("inspect database before migrations: %w", err)
	}
	// Closing the connection releases the lock.
	defer func() { _ = conn.Close(context.Background()) }()
	if err := lock(ctx, conn); err != nil {
		return 0, err
	}
	ctx = context.WithoutCancel(ctx)

	source, err := iofs.New(dbmigrations.Files, ".")
	if err != nil {
		return 0, fmt.Errorf("open embedded migrations: %w", err)
	}
	runner, err := migrate.NewWithSourceInstance("iofs", source, databaseURL)
	if err != nil {
		return 0, fmt.Errorf("initialize database migrations: %w", err)
	}
	defer func() { _, _ = runner.Close() }()

	version, dirty, versionErr := runner.Version()
	if versionErr != nil && !errors.Is(versionErr, migrate.ErrNilVersion) {
		return 0, fmt.Errorf("read database migration version: %w", versionErr)
	}
	if dirty {
		return 0, fmt.Errorf("database migration version %d is dirty; manual recovery is required", version)
	}
	if errors.Is(versionErr, migrate.ErrNilVersion) {
		var tables int
		if err := conn.QueryRow(ctx, `
			SELECT count(*)
			FROM information_schema.tables
			WHERE table_schema = 'public'
			  AND table_type = 'BASE TABLE'
			  AND table_name <> 'schema_migrations'
		`).Scan(&tables); err != nil {
			return 0, fmt.Errorf("inspect existing database schema: %w", err)
		}
		if tables > 0 {
			return 0, errors.New("database holds tables but no migration version; it is not SkyMail's")
		}
	}

	if err := runner.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return 0, fmt.Errorf("apply database migrations: %w", err)
	}
	version, dirty, err = runner.Version()
	if err != nil {
		return 0, fmt.Errorf("read applied database migration version: %w", err)
	}
	if dirty {
		return 0, fmt.Errorf("database migration version %d is dirty after apply", version)
	}
	return version, nil
}

// lock takes LockName on conn, waiting for the process that holds it until
// ctx ends or LockWait has passed.
func lock(ctx context.Context, conn *pgx.Conn) error {
	wait, cancel := context.WithTimeout(ctx, LockWait)
	defer cancel()
	for {
		var locked bool
		if err := conn.QueryRow(wait, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, LockName).Scan(&locked); err != nil {
			return fmt.Errorf("take the migration lock: %w", err)
		}
		if locked {
			return nil
		}
		select {
		case <-wait.Done():
			return fmt.Errorf("wait for the migration lock (another process is migrating): %w", wait.Err())
		case <-time.After(lockPoll):
		}
	}
}

// withoutPoolSettings drops pgxpool's pool_* settings from a URL-form
// DATABASE_URL: golang-migrate's driver would send them to PostgreSQL as
// unknown parameters and fail.
func withoutPoolSettings(databaseURL string) string {
	parsed, err := url.Parse(databaseURL)
	if err != nil || parsed.Scheme == "" || parsed.RawQuery == "" {
		return databaseURL
	}
	query := parsed.Query()
	changed := false
	for key := range query {
		if strings.HasPrefix(key, "pool_") {
			query.Del(key)
			changed = true
		}
	}
	if !changed {
		return databaseURL
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}
