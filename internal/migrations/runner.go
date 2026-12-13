// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/migrations/runner.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package migrations

import (
	"context"
	"errors"

	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skykit-go/pgmigrate"
	dbmigrations "github.com/skylab-kulubu/skymail-backend/db/migrations"
)

// LockName names the session advisory lock (hashtextextended(LockName, 0))
// a process holds from before it reads the migration version until it is
// through, so a task starting while another migrates waits instead of
// reading a dirty version.
const LockName = "skymail-backend migrations"

// LockWait bounds the wait for another process's migrations.
const LockWait = pgmigrate.DefaultLockWait

// Run applies the embedded migrations to databaseURL and returns the version
// it is at (skykit-go's pgmigrate: the lock, then golang-migrate). It holds
// LockName throughout; once it holds the lock it is not cut off by ctx, so a
// migration is never left half done by a stop signal. A database with tables
// but no schema_migrations is refused: it is not one SkyMail made.
//
// A database newer than this build (the previous image after a rollback, on
// the schema the release left; migrations are expand-contract) is left as it
// is: Run logs a warning with both versions and returns the database's. A
// dirty version stops startup, as does one below this build's newest that it
// does not have.
func Run(ctx context.Context, databaseURL string) (uint, error) {
	result, err := pgmigrate.Run(ctx, pgmigrate.Options{
		DatabaseURL: databaseURL,
		Migrations:  dbmigrations.Files,
		LockName:    LockName,
		LockWait:    LockWait,
	})
	if errors.Is(err, pgmigrate.ErrUnversionedSchema) {
		return 0, errors.New("database holds tables but no migration version; it is not SkyMail's")
	}
	if err != nil {
		return 0, err
	}
	if result.Ahead {
		log.Warn().Uint("version", result.Version).Uint("embedded_version", result.Latest).
			Msg("database schema is newer than this build's migrations: starting without migrating")
	}
	return result.Version, nil
}
