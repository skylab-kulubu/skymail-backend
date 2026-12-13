package migrations_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	dbmigrations "github.com/skylab-kulubu/skymail-backend/db/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

func TestModeFromEnv(t *testing.T) {
	for raw, want := range map[string]migrations.Mode{"": migrations.ModeOff, "off": migrations.ModeOff, " apply ": migrations.ModeApply} {
		got, err := migrations.ModeFromEnv(func(string) string { return raw })
		if err != nil || got != want {
			t.Fatalf("%q: %q %v", raw, got, err)
		}
	}
	if _, err := migrations.ModeFromEnv(func(string) string { return "yes" }); err == nil {
		t.Fatal("an unknown mode was accepted")
	}
}

func TestRunAppliesEveryMigrationAndIsIdempotent(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	first, err := migrations.Run(context.Background(), db.URL+"&pool_max_conns=2")
	if err != nil {
		t.Fatal(err)
	}
	if first == 0 {
		t.Fatal("no migration applied")
	}
	again, err := migrations.Run(context.Background(), db.URL)
	if err != nil || again != first {
		t.Fatalf("second run: %d %v, want %d", again, err, first)
	}
}

func TestRunRefusesADatabaseThatIsNotSkyMails(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := db.Pool.Exec(context.Background(), `CREATE TABLE templates (id int)`); err != nil {
		t.Fatal(err)
	}
	_, err := migrations.Run(context.Background(), db.URL)
	if err == nil || !strings.Contains(err.Error(), "not SkyMail's") {
		t.Fatalf("err = %v", err)
	}
}

// newerImage is a release after this build: it applied a migration this
// build does not embed (expand-contract, so this build still works on it).
func newerImage(t *testing.T, db testpostgres.Database, dirty bool) (latest, newer uint) {
	t.Helper()
	ctx := context.Background()
	latest, err := migrations.Run(ctx, db.URL)
	if err != nil {
		t.Fatal(err)
	}
	newer = latest + 1
	if _, err := db.Pool.Exec(ctx, `CREATE TABLE newer_image (id int)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE schema_migrations SET version = $1, dirty = $2`, int64(newer), dirty); err != nil {
		t.Fatal(err)
	}
	return latest, newer
}

// The rollback: the image before a release with a migration starts with
// DATABASE_MIGRATIONS_MODE=apply on the schema the release left. It applies
// nothing, leaves the version and says so in a line a machine reads.
func TestRunStartsAnOlderImageOnANewerSchema(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	latest, newer := newerImage(t, db, false)
	var logs bytes.Buffer
	previous := log.Logger
	log.Logger = zerolog.New(&logs)
	t.Cleanup(func() { log.Logger = previous })

	version, err := migrations.Run(context.Background(), db.URL)
	if err != nil || version != newer {
		t.Fatalf("Run = %d %v, want %d", version, err, newer)
	}
	var line map[string]any
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("log %q: %v", logs.String(), err)
	}
	message, _ := line[zerolog.MessageFieldName].(string)
	if line[zerolog.LevelFieldName] != "warn" || line["version"] != float64(newer) || line["embedded_version"] != float64(latest) ||
		!strings.Contains(message, "newer than this build") {
		t.Fatalf("log line %q", logs.String())
	}
	var stored int64
	var dirty bool
	if err := db.Pool.QueryRow(context.Background(), `SELECT version, dirty FROM schema_migrations`).Scan(&stored, &dirty); err != nil ||
		uint(stored) != newer || dirty {
		t.Fatalf("schema_migrations %d dirty=%v %v", stored, dirty, err)
	}
}

// A newer migration that failed (its version left dirty) still stops the
// older image: it needs a person.
func TestRunRefusesAnOlderImageOnADirtyNewerSchema(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	newerImage(t, db, true)
	if _, err := migrations.Run(context.Background(), db.URL); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Fatalf("err = %v, want the dirty refusal", err)
	}
}

// The reader's migration gives the addresses ticket 12 made their current
// stretch: an active one open, a released one closed at its release.
func TestReaderMigrationBackfillsAddressPeriods(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	source, err := iofs.New(dbmigrations.Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrate.NewWithSourceInstance("iofs", source, db.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = runner.Close() }()
	if err := runner.Migrate(20261203170000); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO addresses (address, owner_sub, state, assigned_by, assigned_at, exchange_confirmed_at, released_at, quarantine_until) VALUES
			('aktif@yildizskylab.com', 'a', 'active', 'yk', '2026-01-01Z', '2026-01-02Z', NULL, NULL),
			('birakilan@yildizskylab.com', 'b', 'released', 'yk', '2026-01-01Z', '2026-01-03Z', '2026-06-01Z', '2027-06-01Z'),
			('bekleyen@yildizskylab.com', 'c', 'pending', 'yk', '2026-01-01Z', NULL, NULL, NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.Run(ctx, db.URL); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Pool.Query(ctx, `SELECT address || ' ' || owner_sub || ' ' || to_char(active_from AT TIME ZONE 'UTC', 'MM-DD') || ' ' ||
		coalesce(to_char(active_until AT TIME ZONE 'UTC', 'MM-DD'), 'open') FROM address_periods ORDER BY address`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"aktif@yildizskylab.com a 01-02 open", "birakilan@yildizskylab.com b 01-03 06-01"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("periods %q", got)
	}
	// And down again, every table of the reader gone.
	if err := runner.Migrate(20261203170000); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE tablename IN
		('address_periods', 'sends', 'threads', 'messages', 'access', 'reader_state')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d tables left %v", n, err)
	}
}

// The membership migration (ticket 35): an address given before it was a
// YK member's, so every pending or active one is in_yk; the others know
// nothing of an owner.
func TestMembershipMigrationMarksLiveAddressesYK(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	source, err := iofs.New(dbmigrations.Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrate.NewWithSourceInstance("iofs", source, db.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = runner.Close() }()
	if err := runner.Migrate(20261204070000); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO addresses (address, owner_sub, state, assigned_by, assigned_at, exchange_confirmed_at, released_at, quarantine_until) VALUES
			('aktif@yildizskylab.com', 'a', 'active', 'yk', '2026-01-01Z', '2026-01-02Z', NULL, NULL),
			('birakilan@yildizskylab.com', 'b', 'released', 'yk', '2026-01-01Z', '2026-01-03Z', '2026-06-01Z', '2027-06-01Z'),
			('bekleyen@yildizskylab.com', 'c', 'pending', 'yk', '2026-01-01Z', NULL, NULL, NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.Run(ctx, db.URL); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Pool.Query(ctx, `SELECT address || ' ' || coalesce(in_yk::text, 'null') FROM addresses ORDER BY address`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"aktif@yildizskylab.com true", "bekleyen@yildizskylab.com true", "birakilan@yildizskylab.com null"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("in_yk %q", got)
	}
	// And down again.
	if err := runner.Migrate(20261204070000); err != nil {
		t.Fatal(err)
	}
}

// The club e-mail sync's migration (ticket 32): the addresses active before
// it are wanted on their owners' accounts, nothing synced yet; the other
// states and the erased placeholder are not.
func TestClubEmailMigrationWantsTheActiveAddresses(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	source, err := iofs.New(dbmigrations.Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrate.NewWithSourceInstance("iofs", source, db.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = runner.Close() }()
	if err := runner.Migrate(20261204090000); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO addresses (address, owner_sub, state, assigned_by, assigned_at, exchange_confirmed_at, released_at, quarantine_until) VALUES
			('aktif@yildizskylab.com', 'a', 'active', 'yk', '2026-01-01Z', '2026-01-02Z', NULL, NULL),
			('birakilan@yildizskylab.com', 'b', 'released', 'yk', '2026-01-01Z', '2026-01-03Z', '2026-06-01Z', '2027-06-01Z'),
			('bekleyen@yildizskylab.com', 'c', 'pending', 'yk', '2026-01-01Z', NULL, NULL, NULL),
			('silinmis@yildizskylab.com', '00000000-0000-4000-8000-000000000000', 'released', 'yk', '2026-01-01Z', '2026-01-03Z', '2026-06-01Z', '2027-06-01Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.Run(ctx, db.URL); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Pool.Query(ctx, `SELECT owner_sub || ' ' || want_address || ' ' || want_version || ' ' ||
		coalesce(synced_address, 'null') || ' ' || synced_version FROM club_email_sync ORDER BY owner_sub`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if want := "a aktif@yildizskylab.com 1 null 0"; strings.Join(got, "|") != want {
		t.Fatalf("outbox %q, want %q", got, want)
	}
	if err := runner.Migrate(20261204090000); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE tablename = 'club_email_sync'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d tables left %v", n, err)
	}
}

// The draft quote's migration (ticket 24): a draft made before it has its
// quote in its body (none); the quote is only a reply's or a forward's; down
// drops it and keeps the drafts.
func TestDraftQuoteMigration(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	source, err := iofs.New(dbmigrations.Files, ".")
	if err != nil {
		t.Fatal(err)
	}
	runner, err := migrate.NewWithSourceInstance("iofs", source, db.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = runner.Close() }()
	if err := runner.Migrate(20261204110000); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := db.Pool.Exec(ctx, `INSERT INTO drafts (graph_id, owner_sub, from_address, kind, created_at, updated_at)
		VALUES ('eski', 'a', 'a@yildizskylab.com', 'reply', now(), now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.Run(ctx, db.URL); err != nil {
		t.Fatal(err)
	}
	var quote string
	if err := db.Pool.QueryRow(ctx, `SELECT quote FROM drafts WHERE graph_id = 'eski'`).Scan(&quote); err != nil || quote != "none" {
		t.Fatalf("a draft made before: %q %v", quote, err)
	}
	insert := func(kind, quote string) error {
		_, err := db.Pool.Exec(ctx, `INSERT INTO drafts (graph_id, owner_sub, from_address, kind, quote, created_at, updated_at)
			VALUES ($1, 'a', 'a@yildizskylab.com', $2, $3, now(), now())`, kind+"-"+quote, kind, quote)
		return err
	}
	if err := insert("reply", "reply"); err != nil {
		t.Fatal(err)
	}
	if err := insert("forward", "forward"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][2]string{{"new", "reply"}, {"reply", "bogus"}} {
		if err := insert(bad[0], bad[1]); err == nil {
			t.Fatalf("%v taken", bad)
		}
	}
	if err := runner.Migrate(20261204110000); err != nil {
		t.Fatal(err)
	}
	var n, columns int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*), (SELECT count(*) FROM information_schema.columns WHERE table_name = 'drafts' AND column_name = 'quote')
		FROM drafts`).Scan(&n, &columns); err != nil || n != 3 || columns != 0 {
		t.Fatalf("after down: %d drafts, %d columns %v", n, columns, err)
	}
}
