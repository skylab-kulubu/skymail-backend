package migrations_test

import (
	"context"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	dbmigrations "github.com/skylab-kulubu/skymail-backend/db/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// removedLater names the verify files a later migration ends: version → the
// migration that drops what the file looks for. Such a file says 1 until that
// migration and 0 at the end. A released file can neither change nor go, so
// the drop is written here, with its reason.
var removedLater = map[string]string{}

// needsReleased names the verify files that say 0 only once an earlier
// migration ran: version → that migration. A file that looks for a dropped
// column says 1 before the column is there, one that reads a table fails
// before the table is. Only a migration that is already in production may
// stand here, with its reason: in one release the two would stop it.
var needsReleased = map[string]string{}

// wrongVerifyFiles runs fsys's up migrations in order on an empty database
// and says which <version>.verify.sql do not tell whether their migration
// ran: 0 before it, 1 right after it, and still 1 after the last one, or
// until the migration removed names for it.
//
// A release asks all its files before its first migration runs, and the test
// does not know where a release starts. So a file says 0 before every earlier
// migration too, back to the oldest one that has a file (those without one
// are in production), or to the one needs names for it.
func wrongVerifyFiles(t *testing.T, fsys fs.FS, removed, needs map[string]string) (wrong []string) {
	t.Helper()
	ctx := context.Background()
	pool := testpostgres.StartDatabase(t).Pool
	ups, err := fs.Glob(fsys, "*.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	verify, err := fs.Glob(fsys, "*.verify.sql")
	if err != nil {
		t.Fatal(err)
	}
	says := func(file, when string, want int) {
		query, err := fs.ReadFile(fsys, file)
		if err != nil {
			t.Fatal(err)
		}
		var got int
		if err := pool.QueryRow(ctx, string(query)).Scan(&got); err != nil {
			wrong = append(wrong, fmt.Sprintf("%s %s: %v", file, when, err))
		} else if got != want {
			wrong = append(wrong, fmt.Sprintf("%s %s: %d, want %d", file, when, got, want))
		}
	}
	slices.Sort(ups)
	var versions, checked []string
	for _, up := range ups {
		version, _, _ := strings.Cut(up, "_")
		versions = append(versions, version)
	}
	for _, file := range verify {
		version := strings.TrimSuffix(file, ".verify.sql")
		if !slices.Contains(versions, version) {
			wrong = append(wrong, file+": no migration")
			continue
		}
		checked = append(checked, version)
		if first := needs[version]; first != "" && (first >= version || !slices.Contains(versions, first)) {
			wrong = append(wrong, fmt.Sprintf("%s: %s is no earlier migration", file, first))
		}
	}
	for i, up := range ups {
		next := versions[i]
		for _, version := range checked {
			if version == next || version > next && next >= checked[0] && next > needs[version] {
				says(version+".verify.sql", "before "+next, 0)
			}
			if removed[version] == next {
				says(version+".verify.sql", "before "+next, 1)
			}
		}
		sql, err := fs.ReadFile(fsys, up)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("%s: %v", up, err)
		}
		if slices.Contains(checked, next) {
			says(next+".verify.sql", "after", 1)
		}
	}
	for _, version := range checked {
		want := 1
		if removed[version] != "" {
			want = 0
		}
		says(version+".verify.sql", "at the end", want)
	}
	return wrong
}

func sqlFile(sql string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(sql)} }

func verifyTable(name string) *fstest.MapFile {
	return sqlFile("SELECT CASE WHEN to_regclass('public." + name + "') IS NOT NULL THEN 1 ELSE 0 END;")
}

// The release runs a migration's verify file before and after it. An example
// migration after the real ones keeps the check at work while none of them
// has a file.
func TestVerifyFilesTellTheirMigration(t *testing.T) {
	files := fstest.MapFS{
		"99990101000000_example.up.sql": sqlFile("CREATE TABLE verify_example (id INT);"),
		"99990101000000.verify.sql":     verifyTable("verify_example"),
	}
	names, err := fs.Glob(dbmigrations.Files, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		b, err := fs.ReadFile(dbmigrations.Files, name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = &fstest.MapFile{Data: b}
	}
	for _, w := range wrongVerifyFiles(t, files, removedLater, needsReleased) {
		t.Error(w)
	}
}

func TestWrongVerifyFilesAreFound(t *testing.T) {
	got := wrongVerifyFiles(t, fstest.MapFS{
		"1_good.up.sql":   sqlFile("CREATE TABLE good (id INT);"),
		"1.verify.sql":    verifyTable("good"),
		"2_always.up.sql": sqlFile("CREATE TABLE always (id INT);"),
		"2.verify.sql":    sqlFile("SELECT CASE WHEN true THEN 1 ELSE 0 END;"),
		"3_never.up.sql":  sqlFile("CREATE TABLE never (id INT);"),
		"3.verify.sql":    verifyTable("nevr"),
		"4_undone.up.sql": sqlFile("CREATE TABLE undone (id INT);"),
		"4.verify.sql":    verifyTable("undone"),
		"5_undo.up.sql":   sqlFile("DROP TABLE undone;"),
		"6.verify.sql":    verifyTable("good"),
		"7_old.up.sql":    sqlFile("CREATE TABLE old (id INT);"),
		"7.verify.sql":    verifyTable("old"),
		"8_drop.up.sql":   sqlFile("DROP TABLE old;"),
		"9_kept.up.sql":   sqlFile("CREATE TABLE kept (id INT);"),
		"9.verify.sql":    verifyTable("kept"),
	}, map[string]string{"7": "8", "9": "10"}, nil)
	want := []string{
		"6.verify.sql: no migration",
		"2.verify.sql before 1: 1, want 0",
		"2.verify.sql before 2: 1, want 0",
		"3.verify.sql after: 0, want 1",
		"3.verify.sql at the end: 0, want 1",
		"4.verify.sql at the end: 0, want 1",
		"9.verify.sql at the end: 1, want 0",
	}
	if !slices.Equal(got, want) {
		t.Errorf("found %q, want %q", got, want)
	}
}

// A release brings several migrations and asks all their files before the
// first of them runs: a file may not count on the migration before its own.
func TestVerifyFilesThatNeedAnEarlierMigrationAreFound(t *testing.T) {
	column := func(table, column string) string {
		return "EXISTS (SELECT 1 FROM pg_catalog.pg_attribute WHERE attrelid = " + table +
			" AND attname = '" + column + "' AND NOT attisdropped)"
	}
	verify := func(condition string) *fstest.MapFile {
		return sqlFile("SELECT CASE WHEN " + condition + " THEN 1 ELSE 0 END;")
	}
	files := fstest.MapFS{
		"1_notes.up.sql":    sqlFile("CREATE TABLE notes (id INT, old INT);"),
		"1.verify.sql":      verifyTable("notes"),
		"2_cast.up.sql":     sqlFile("ALTER TABLE notes ADD COLUMN a INT;"),
		"2.verify.sql":      verify(column("'public.notes'::regclass", "a")),
		"3_regclass.up.sql": sqlFile("ALTER TABLE notes ADD COLUMN b INT;"),
		"3.verify.sql":      verify(column("to_regclass('public.notes')", "b")),
		"4_drop.up.sql":     sqlFile("ALTER TABLE notes DROP COLUMN old;"),
		"4.verify.sql":      verify("NOT " + column("to_regclass('public.notes')", "old")),
	}
	missing := `2.verify.sql before 1: ERROR: relation "public.notes" does not exist (SQLSTATE 42P01)`
	got := wrongVerifyFiles(t, files, nil, nil)
	if want := []string{missing, "4.verify.sql before 1: 1, want 0"}; !slices.Equal(got, want) {
		t.Errorf("found %q, want %q", got, want)
	}
	// Once notes is in production, the drop may count on it.
	got = wrongVerifyFiles(t, files, nil, map[string]string{"3": "9", "4": "1"})
	if want := []string{"3.verify.sql: 9 is no earlier migration", missing}; !slices.Equal(got, want) {
		t.Errorf("found %q, want %q", got, want)
	}
}
