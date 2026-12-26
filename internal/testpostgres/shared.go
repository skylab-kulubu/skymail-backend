// Bu dosya skylab-kulubu/skynotify-backend@3591fdf72756 internal/testpostgres/shared.go dosyasından kopyalanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package testpostgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
)

// migratedTemplate is the database StartMigrated copies.
const migratedTemplate = "migrated"

// server is the one PostgreSQL server the tests of a package share. go test
// runs each package in a process of its own, so a package has one server.
type server struct {
	hostport string
	// admin is on the postgres database: CREATE and DROP DATABASE.
	admin *pgxpool.Pool
	// stdin is the container's life line (see startShared); kept here so
	// that it is not collected, and so closed, while the tests run.
	stdin     io.Closer
	databases atomic.Int64
	// migrateTemplate creates migratedTemplate, on the first call only.
	migrateTemplate func() error
}

// errNoDocker is a machine without Docker, or with Docker not running: the
// tests skip. A server that does not start where Docker runs fails them.
var errNoDocker = errors.New("docker not available")

var startSharedOnce = sync.OnceValues(startShared)

// sharedServer is the package's server, started by the first caller. Tests
// are skipped when Docker is unavailable.
func sharedServer(t testing.TB) *server {
	t.Helper()
	s, err := startSharedOnce()
	if errors.Is(err, errNoDocker) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// startShared launches the server. No test owns it, so no t.Cleanup can stop
// it: the container's main process is a cat on this process's pipe instead,
// and ends when this process does. --rm then removes the container and its
// volume.
func startShared() (*server, error) {
	// The server's version, so it fails when no daemon answers too.
	if err := exec.Command("docker", "version", "--format", "{{.Server.Version}}").Run(); err != nil {
		return nil, errNoDocker
	}
	name := fmt.Sprintf("skymail-postgres-test-%d", time.Now().UnixNano())
	// The databases come and go on a tmpfs: max_wal_size keeps the log of
	// their copies small.
	cmd := exec.Command(
		"docker", "run", "-i", "--rm", "--name", name,
		"--memory", "1g", "--tmpfs", "/var/lib/postgresql/data:rw,size=768m",
		"-e", "POSTGRES_PASSWORD=postgres",
		"-p", "127.0.0.1::5432",
		"postgres:17-alpine",
		"sh", "-c", "docker-entrypoint.sh postgres -c max_wal_size=128MB 2>&1 & exec cat",
	)
	var output logTail
	cmd.Stdout, cmd.Stderr = &output, &output
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("docker run postgres: %w", err)
	}
	// running ends when docker run does: before the server answers, that is
	// a container that could not start.
	running, stopped := context.WithCancelCause(context.Background())
	go func() {
		err := cmd.Wait()
		stopped(fmt.Errorf("docker run postgres ended: %v", err))
	}()
	fail := func(err error) (*server, error) {
		if running.Err() != nil {
			err = context.Cause(running)
		}
		_ = stdin.Close()
		return nil, fmt.Errorf("%w\n%s", err, output.String())
	}

	hostport, err := publishedPort(running, name)
	if err != nil {
		return fail(err)
	}
	admin, err := connect(running, urlOf(hostport, "postgres"))
	if err != nil {
		return fail(err)
	}
	s := &server{hostport: hostport, admin: admin, stdin: stdin}
	s.migrateTemplate = sync.OnceValue(func() error {
		ctx := context.Background()
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+migratedTemplate); err != nil {
			return err
		}
		if _, err := migrations.Run(ctx, urlOf(hostport, migratedTemplate)); err != nil {
			return err
		}
		// Nobody connects to it again: a test cannot change what the next
		// one copies, and CREATE DATABASE needs a template without sessions.
		_, err := admin.Exec(ctx, "ALTER DATABASE "+migratedTemplate+" ALLOW_CONNECTIONS false")
		return err
	})
	return s, nil
}

// create makes t a database that is a copy of template and drops it after t.
func (s *server) create(t testing.TB, template string) Database {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("test_%d", s.databases.Add(1))
	if _, err := s.admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE "+template); err != nil {
		t.Fatalf("create the test's database: %v", err)
	}
	t.Cleanup(func() {
		// FORCE ends the sessions the test left open.
		if _, err := s.admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Logf("drop the test's database: %v", err)
		}
	})
	databaseURL := urlOf(s.hostport, name)
	pool, err := connect(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return Database{Pool: pool, URL: databaseURL}
}

// logTail keeps the end of what docker run and the server in it wrote, to say
// why a server did not start.
type logTail struct {
	mu  sync.Mutex
	end []byte
}

func (l *logTail) Write(p []byte) (int, error) {
	const keep = 4 << 10
	l.mu.Lock()
	defer l.mu.Unlock()
	l.end = append(l.end, p...)
	l.end = l.end[max(0, len(l.end)-keep):]
	return len(p), nil
}

func (l *logTail) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.TrimSpace(string(l.end))
}
