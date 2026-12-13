package migrations_test

import (
	"context"
	"io/fs"
	"slices"
	"testing"
	"testing/fstest"

	dbmigrations "github.com/skylab-kulubu/skymail-backend/db/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

func TestDatabaseURLFromEnvPrefersTheMigrationsAddress(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"DATABASE_URL": "app", "DATABASE_MIGRATIONS_URL": " owner "}, "owner"},
		{map[string]string{"DATABASE_URL": " app ", "DATABASE_MIGRATIONS_URL": "  "}, "app"},
		{map[string]string{}, ""},
	} {
		if got := migrations.DatabaseURLFromEnv(func(key string) string { return c.env[key] }); got != c.want {
			t.Errorf("%v: %q, want %q", c.env, got, c.want)
		}
	}
}

func TestVersionsBetween(t *testing.T) {
	files := fstest.MapFS{}
	for _, name := range []string{"1_a", "3_b", "7_c", "9_d"} {
		files[name+".up.sql"] = &fstest.MapFile{Data: []byte("SELECT 1;")}
		files[name+".down.sql"] = &fstest.MapFile{Data: []byte("SELECT 1;")}
	}
	for _, c := range []struct {
		from, to uint
		want     []uint
	}{
		{0, 9, []uint{1, 3, 7, 9}},
		{3, 7, []uint{7}},
		{9, 9, []uint{}},
		{12, 12, []uint{}},
	} {
		got, err := migrations.VersionsBetween(files, c.from, c.to)
		if err != nil || !slices.Equal(got, c.want) || got == nil {
			t.Errorf("(%d, %d] = %v %v, want %v", c.from, c.to, got, err, c.want)
		}
	}
	if got, err := migrations.VersionsBetween(fstest.MapFS{}, 0, 0); err != nil || len(got) != 0 {
		t.Errorf("no migrations: %v %v", got, err)
	}
}

// The server with DATABASE_MIGRATIONS_MODE=off (the migration job owns the
// schema) connects to nothing before it listens: an address that answers
// nobody is no error.
func TestOnStartupOffConnectsToNothing(t *testing.T) {
	version, ran, err := migrations.OnStartup(context.Background(), migrations.ModeOff, "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	if err != nil || ran || version != 0 {
		t.Fatalf("OnStartup(off) = %d %v %v", version, ran, err)
	}
}

// ... and on a real database it leaves no trace: no table, no version.
func TestOnStartupOffLeavesTheSchemaAlone(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, ran, err := migrations.OnStartup(context.Background(), migrations.ModeOff, db.URL); err != nil || ran {
		t.Fatalf("OnStartup(off): ran=%v %v", ran, err)
	}
	var tables int
	if err := db.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public'`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("tables after OnStartup(off): %d %v", tables, err)
	}
	if _, ran, err := migrations.OnStartup(context.Background(), migrations.ModeApply, db.URL); err != nil || !ran {
		t.Fatalf("OnStartup(apply): ran=%v %v", ran, err)
	}
}

// The migrate command's run: every migration on an empty database, nothing
// the second time.
func TestApplyReportsWhatItApplied(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	ups, err := fs.Glob(dbmigrations.Files, "*.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	first, err := migrations.Apply(context.Background(), db.URL+"&pool_max_conns=2")
	if err != nil {
		t.Fatal(err)
	}
	if first.From != 0 || first.To == 0 || first.To != first.Latest || first.Ahead || len(first.Applied) != len(ups) ||
		first.Applied[len(first.Applied)-1] != first.To {
		t.Fatalf("first run: %+v (%d migrations)", first, len(ups))
	}
	again, err := migrations.Apply(context.Background(), db.URL)
	if err != nil || again.From != first.To || again.To != first.To || len(again.Applied) != 0 || again.Applied == nil {
		t.Fatalf("second run: %+v %v", again, err)
	}
}
