package migrations

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skykit-go/pgmigrate"
	dbmigrations "github.com/skylab-kulubu/skymail-backend/db/migrations"
)

// DatabaseURLFromEnv is the address the migrate command connects with:
// DATABASE_MIGRATIONS_URL (the role that owns the schema; only the
// migration job has it) when set, else DATABASE_URL.
func DatabaseURLFromEnv(getenv func(string) string) string {
	if url := strings.TrimSpace(getenv("DATABASE_MIGRATIONS_URL")); url != "" {
		return url
	}
	return strings.TrimSpace(getenv("DATABASE_URL"))
}

// OnStartup is the server's step before it listens: with ModeApply it runs
// the migrations (Run) and says so; with ModeOff it connects to nothing and
// changes nothing, the schema being the migration job's (`skymail-backend
// migrate`).
func OnStartup(ctx context.Context, mode Mode, databaseURL string) (version uint, ran bool, err error) {
	if mode != ModeApply {
		return 0, false, nil
	}
	version, err = Run(ctx, databaseURL)
	return version, true, err
}

// Report is where the migrate command left the database: the version
// before (From, 0 for none) and after (To), the newest migration the build
// embeds (Latest), the versions applied between them (Applied, empty when
// there were none) and whether the database is newer than the build
// (Ahead: nothing was applied).
type Report struct {
	From    uint
	To      uint
	Latest  uint
	Applied []uint
	Ahead   bool
}

// Apply is the migrate command's run: Run, with the version read before it.
// From is read before Run takes the lock, so a process that migrates in
// between makes Applied name versions it applied; To is always where the
// database is.
func Apply(ctx context.Context, databaseURL string) (Report, error) {
	from, err := currentVersion(ctx, databaseURL)
	if err != nil {
		return Report{}, err
	}
	to, err := Run(ctx, databaseURL)
	if err != nil {
		return Report{}, err
	}
	latest, err := pgmigrate.Latest(dbmigrations.Files)
	if err != nil {
		return Report{}, err
	}
	applied, err := versionsBetween(dbmigrations.Files, from, to)
	if err != nil {
		return Report{}, err
	}
	return Report{From: from, To: to, Latest: latest, Applied: applied, Ahead: to > latest}, nil
}

// currentVersion reads golang-migrate's version, 0 when the database has
// none. It changes nothing.
func currentVersion(ctx context.Context, databaseURL string) (uint, error) {
	// pgxpool's pool_* settings are no server parameters: ParseConfig takes
	// them out of the connection's.
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return 0, errors.New("the database address cannot be read")
	}
	conn, err := pgx.ConnectConfig(ctx, config.ConnConfig)
	if err != nil {
		return 0, fmt.Errorf("read the migration version: %w", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT to_regclass('schema_migrations') IS NOT NULL`).Scan(&exists); err != nil {
		return 0, fmt.Errorf("read the migration version: %w", err)
	}
	if !exists {
		return 0, nil
	}
	var version int64
	err = conn.QueryRow(ctx, `SELECT version FROM schema_migrations LIMIT 1`).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the migration version: %w", err)
	}
	return uint(version), nil
}

// versionsBetween lists the migrations of fsys after from, up to and with to.
func versionsBetween(fsys fs.FS, from, to uint) ([]uint, error) {
	files, err := iofs.New(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("open embedded migrations: %w", err)
	}
	defer func() { _ = files.Close() }()
	applied := []uint{}
	version, err := files.First()
	for ; err == nil; version, err = files.Next(version) {
		if version > from && version <= to {
			applied = append(applied, version)
		}
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	return applied, nil
}
