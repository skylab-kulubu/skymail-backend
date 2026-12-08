package migrations_test

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// rowCounts maps every table of the public schema to its number of rows.
func rowCounts(t *testing.T, pool *pgxpool.Pool) map[string]int64 {
	t.Helper()
	ctx := context.Background()
	rows, err := pool.Query(ctx,
		`SELECT table_name FROM information_schema.tables WHERE table_schema = 'public' AND table_type = 'BASE TABLE'`)
	if err != nil {
		t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int64, len(names))
	for _, name := range names {
		var n int64
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.`+pgx.Identifier{name}.Sanitize()).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", name, err)
		}
		counts[name] = n
	}
	return counts
}

// The nightly backup is pg_dump's custom archive, brought back with
// pg_restore, which runs with an empty search_path (CVE-2018-1058). Every table
// and every row comes back into an empty database, messages too: its stored
// search column is computed again on the way in, through the search
// functions.
func TestDumpRestoresIntoAnEmptyDatabase(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	ctx := context.Background()
	if _, err := migrations.Apply(ctx, db.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `
		WITH thread AS (INSERT INTO threads (last_message_at) VALUES (now()) RETURNING id)
		INSERT INTO messages (graph_id, direction, thread_id, received_at, subject, from_address, from_name,
			to_recipients, cc_recipients, body_text, class)
		SELECT 'graph-1', 'received', id, now(), 'Şubat toplantısı', 'kagan.kivanc@yildizskylab.com', 'Kağan',
			'[{"name": "Bilgi", "address": "info@yildizskylab.com"}]',
			'[{"name": "Yönetim", "address": "yk@yildizskylab.com"}]', 'Gündem ekte.', 'team'
		FROM thread`); err != nil {
		t.Fatal(err)
	}
	want := rowCounts(t, db.Pool)
	if want["messages"] != 1 || want["threads"] != 1 {
		t.Fatalf("source rows: %v", want)
	}
	var wantSearch string
	if err := db.Pool.QueryRow(ctx, `SELECT search::text FROM messages`).Scan(&wantSearch); err != nil {
		t.Fatal(err)
	}

	script := `set -e
createdb -U postgres restored
pg_dump -U postgres -Fc -d skymailtest > /tmp/skymail.dump
pg_restore -U postgres --exit-on-error --no-owner -d restored /tmp/skymail.dump`
	if out, err := exec.CommandContext(ctx, "docker", "exec", db.Container, "sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("dump and restore: %v\n%s", err, out)
	}

	restoredURL := strings.Replace(db.URL, "/skymailtest?", "/restored?", 1)
	if restoredURL == db.URL {
		t.Fatalf("no database name to replace in %s", db.URL)
	}
	restored, err := pgxpool.New(ctx, restoredURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	got := rowCounts(t, restored)
	if len(got) != len(want) {
		t.Fatalf("tables: restored %d, source %d\nrestored %v\nsource %v", len(got), len(want), got, want)
	}
	for name, n := range want {
		if got[name] != n {
			t.Errorf("%s: restored %d rows, source %d", name, got[name], n)
		}
	}
	var gotSearch string
	if err := restored.QueryRow(ctx, `SELECT search::text FROM messages`).Scan(&gotSearch); err != nil {
		t.Fatal(err)
	}
	if gotSearch != wantSearch || !strings.Contains(gotSearch, "kivanc") || !strings.Contains(gotSearch, "yonetim") {
		t.Fatalf("search: restored %q, source %q", gotSearch, wantSearch)
	}
}
