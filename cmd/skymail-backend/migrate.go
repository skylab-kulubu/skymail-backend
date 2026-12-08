package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/skylab-kulubu/skymail-backend/internal/logging"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
)

// migrateCommandName is the migration job (README "Göç işi"): `skymail-backend
// migrate` applies the embedded migrations with DATABASE_MIGRATIONS_URL
// (else DATABASE_URL) and exits, from the same image, before the release's
// deploy. It opens no port and starts no worker; it reads no other setting.
// The lock and its wait are the server's (internal/migrations). Its last
// line on stdout is the report: {"event":"migrations","ok":true,"from":…,
// "to":…,"latest":…,"applied":[…],"ahead":false,…}; on failure "ok":false
// and "error". Exit 0 when applied (or nothing to apply), 1 when the run
// failed, 2 on a usage or configuration error.
const migrateCommandName = "migrate"

// migrationsEvent marks the report line.
const migrationsEvent = "migrations"

func runMigrate(args []string, getenv func(string) string, out io.Writer) int {
	// A stop signal ends a wait for another process's migrations, never a
	// migration under way.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return migrateCommand(ctx, args, getenv, out)
}

func migrateCommand(ctx context.Context, args []string, getenv func(string) string, out io.Writer) int {
	logger, _ := logging.New(out, serviceName)
	fail := func(code int, err error) int {
		logger.Error().Str("event", migrationsEvent).Bool("ok", false).Str("error", err.Error()).
			Msg("database migrations failed")
		return code
	}
	if len(args) > 0 {
		return fail(2, errors.New("usage: skymail-backend migrate (no arguments; DATABASE_MIGRATIONS_URL or DATABASE_URL from the environment)"))
	}
	databaseURL := migrations.DatabaseURLFromEnv(getenv)
	if databaseURL == "" {
		return fail(2, errors.New("DATABASE_MIGRATIONS_URL or DATABASE_URL is required"))
	}
	report, err := migrations.Apply(ctx, databaseURL)
	if err != nil {
		return fail(1, err)
	}
	logger.Info().Str("event", migrationsEvent).Bool("ok", true).Uint("from", report.From).Uint("to", report.To).
		Uint("latest", report.Latest).Uints("applied", report.Applied).Bool("ahead", report.Ahead).
		Msg("database migrations applied")
	return 0
}
