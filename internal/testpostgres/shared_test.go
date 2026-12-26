// Bu dosya skylab-kulubu/skynotify-backend@3591fdf72756 internal/testpostgres/shared_test.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package testpostgres_test

import (
	"context"
	"testing"

	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// The databases of one server share nothing: what one test writes, or drops
// from the schema, no other sees, and an empty one has no schema.
func TestDatabasesAreSeparate(t *testing.T) {
	ctx := context.Background()
	first, second, empty := testpostgres.StartMigrated(t), testpostgres.StartMigrated(t), testpostgres.StartDatabase(t)
	if _, err := first.Pool.Exec(ctx, `INSERT INTO threads (last_message_at) VALUES (now()); DROP TABLE drafts CASCADE`); err != nil {
		t.Fatal(err)
	}
	var tables, threads int
	const count = `SELECT count(*) FROM pg_tables WHERE schemaname = 'public'`
	if err := second.Pool.QueryRow(ctx, count+` AND tablename IN ('drafts', 'threads')`).Scan(&tables); err != nil || tables != 2 {
		t.Fatalf("the second database has %d of the two tables: %v", tables, err)
	}
	if err := second.Pool.QueryRow(ctx, `SELECT count(*) FROM threads`).Scan(&threads); err != nil || threads != 0 {
		t.Fatalf("the second database has %d threads, want none: %v", threads, err)
	}
	if err := empty.Pool.QueryRow(ctx, count).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("the empty database has %d tables: %v", tables, err)
	}
}
