package migrations_test

import (
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	dbmigrations "github.com/skylab-kulubu/skymail-backend/db/migrations"
)

// lockTimeoutSince is the newest migration that was merged before this check:
// every later .up.sql and .down.sql sets lock_timeout (SET lock_timeout =
// '5s'; … RESET lock_timeout;) before it takes a lock, so an ALTER TABLE
// queued behind a long transaction fails fast instead of holding every read
// and write of the table behind it while it waits. Failing fast is not a
// retry: golang-migrate leaves the schema version dirty, the task does not
// start, and a person runs `migrate force <the previous version>` before
// the next deploy applies it again (a file sent as one multi-statement
// query runs in one implicit transaction: the failed one changed nothing). The files up to this version were applied as
// they are and stay so.
const lockTimeoutSince = 20261205110000

var setsLockTimeout = regexp.MustCompile(`(?i)\bSET\s+(LOCAL\s+)?lock_timeout\b`)

// withoutLockTimeout names the migrations of fsys (at its root) ending in
// suffix and newer than since whose SQL, comments left out, does not set
// lock_timeout.
func withoutLockTimeout(fsys fs.FS, suffix string, since int64) ([]string, error) {
	names, err := fs.Glob(fsys, "*"+suffix)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var out []string
	for _, name := range names {
		prefix, _, ok := strings.Cut(name, "_")
		version, err := strconv.ParseInt(prefix, 10, 64)
		if !ok || err != nil {
			out = append(out, name)
			continue
		}
		if version <= since {
			continue
		}
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		var sql strings.Builder
		for _, line := range strings.Split(string(b), "\n") {
			if i := strings.Index(line, "--"); i >= 0 {
				line = line[:i]
			}
			sql.WriteString(line)
			sql.WriteString("\n")
		}
		if !setsLockTimeout.MatchString(sql.String()) {
			out = append(out, name)
		}
	}
	return out, nil
}

func TestNewMigrationsSetLockTimeout(t *testing.T) {
	t.Parallel()
	for _, suffix := range []string{".up.sql", ".down.sql"} {
		missing, err := withoutLockTimeout(dbmigrations.Files, suffix, lockTimeoutSince)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range missing {
			t.Errorf("%s does not set lock_timeout: start it with SET lock_timeout = '5s'; and end it with RESET lock_timeout;", name)
		}
	}
}

func TestWithoutLockTimeout(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		"20261205110000_old.up.sql":       {Data: []byte("ALTER TABLE mailboxes ADD COLUMN a INT;")},
		"20261207120000_set.up.sql":       {Data: []byte("SET lock_timeout = '5s';\nALTER TABLE mailboxes ADD COLUMN b INT;\nRESET lock_timeout;")},
		"20261207130000_local.up.sql":     {Data: []byte("set local lock_timeout to '5s';\nALTER TABLE mailboxes ADD COLUMN c INT;")},
		"20261207140000_missing.up.sql":   {Data: []byte("ALTER TABLE mailboxes ADD COLUMN d INT;")},
		"20261207150000_commented.up.sql": {Data: []byte("-- SET lock_timeout = '5s';\nALTER TABLE mailboxes ADD COLUMN e INT;")},
		"20261207160000_other.down.sql":   {Data: []byte("ALTER TABLE mailboxes DROP COLUMN e;")},
	}
	got, err := withoutLockTimeout(fsys, ".up.sql", 20261205110000)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"20261207140000_missing.up.sql", "20261207150000_commented.up.sql"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
