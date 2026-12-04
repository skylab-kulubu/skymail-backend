package coreevents_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// SkyMail's migration makes the consumed_events the module's store writes
// (events.Schema): a record commits with the handler's work or not at all, a
// second consume of the same event runs nothing, the hourly cleanup deletes
// old records, and the table refuses an empty or overlong key part.
func TestConsumedEventsOnSkyMailsMigration(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	ctx := context.Background()
	if _, err := migrations.Run(ctx, db.URL); err != nil {
		t.Fatal(err)
	}
	store := events.NewPostgres(db.Pool)

	failed := errors.New("the handler failed")
	if _, err := store.Consume(ctx, "skymail.core", "/core", "e1", func(pgx.Tx) error { return failed }); !errors.Is(err, failed) {
		t.Fatalf("failing handler: %v", err)
	}
	dup, err := store.Consume(ctx, "skymail.core", "/core", "e1", func(pgx.Tx) error { return nil })
	if err != nil || dup {
		t.Fatalf("after a rollback: duplicate %v, %v", dup, err)
	}
	dup, err = store.Consume(ctx, "skymail.core", "/core", "e1", func(pgx.Tx) error {
		t.Fatal("ran the handler for a duplicate")
		return nil
	})
	if err != nil || !dup {
		t.Fatalf("repeat: duplicate %v, %v", dup, err)
	}

	if n, err := store.DeleteBefore(ctx, time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("a recent record went: %d %v", n, err)
	}
	if n, err := store.DeleteBefore(ctx, time.Now().Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("cleanup: %d %v", n, err)
	}

	for _, row := range [][3]string{{"", "/s", "1"}, {"c", "", "1"}, {"c", "/s", ""}, {"c", "/s", strings.Repeat("x", 256)}} {
		if _, err := db.Pool.Exec(ctx, `INSERT INTO consumed_events (consumer, source, event_id) VALUES ($1, $2, $3)`, row[0], row[1], row[2]); err == nil {
			t.Fatalf("accepted %q", row)
		}
	}
}
