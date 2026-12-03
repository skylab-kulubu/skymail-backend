package migrations_test

import (
	"context"
	"strings"
	"testing"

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
