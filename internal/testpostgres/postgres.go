// Bu dosya skylab-kulubu/skynotify-backend@3591fdf72756 internal/testpostgres/postgres.go dosyasından kopyalanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

// Package testpostgres provides a disposable PostgreSQL fixture for integration tests.
package testpostgres

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Database is a disposable PostgreSQL database and its connection URL.
type Database struct {
	Pool *pgxpool.Pool
	URL  string
	// Container is the Docker container the server runs in, for the tools
	// that ship inside it (pg_dump, pg_restore) through docker exec. The
	// database is skymailtest and its superuser postgres. Only StartServer
	// sets it: the other databases share their server.
	Container string
}

// StartMigrated returns a database of t's own with every migration applied:
// a copy of a template database the package's first caller migrates
// (migrations.Run), so the migrations run once a package and not once a test.
// Tests of the migrations themselves use StartDatabase and run them.
func StartMigrated(t testing.TB) Database {
	t.Helper()
	server := sharedServer(t)
	if err := server.migrateTemplate(); err != nil {
		t.Fatalf("migrate the template database: %v", err)
	}
	return server.create(t, migratedTemplate)
}

// StartDatabase returns an empty database of t's own. The server is the
// package's, shared by its tests; what a test changes outside its database
// (roles, settings, other databases) needs StartServer.
func StartDatabase(t testing.TB) Database {
	t.Helper()
	return sharedServer(t).create(t, "template1")
}

// StartServer launches a PostgreSQL server of t's own, with an empty database
// named skymailtest, and registers all cleanup with t. It costs a container
// start: only for tests that work on the server or in its container.
func StartServer(t testing.TB) Database {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}

	name := fmt.Sprintf("skymail-postgres-test-%d", time.Now().UnixNano())
	out, err := exec.Command(
		"docker", "run", "-d", "--rm", "--name", name,
		"--memory", "512m", "--tmpfs", "/var/lib/postgresql/data:rw,size=256m",
		"-e", "POSTGRES_PASSWORD=postgres",
		"-e", "POSTGRES_DB=skymailtest",
		"-p", "127.0.0.1::5432",
		"postgres:17-alpine",
	).CombinedOutput()
	if err != nil {
		t.Skipf("docker run postgres: %v %s", err, out)
	}
	// -v matters: --rm only discards the anonymous volume when the container
	// exits on its own. Forcing it out from the outside leaves the volume behind
	// for postgres's VOLUME /var/lib/postgresql/data, so every test run used to
	// leak one and they accumulated until the disk filled.
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", name).Run() })

	hostport, err := publishedPort(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	databaseURL := urlOf(hostport, "skymailtest")
	pool, err := connect(context.Background(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return Database{Pool: pool, URL: databaseURL, Container: name}
}

func urlOf(hostport, database string) string {
	return fmt.Sprintf("postgres://postgres:postgres@%s/%s?sslmode=disable", hostport, database)
}

// publishedPort waits for the host port Docker publishes container's 5432 on.
// The wait covers pulling the image, which docker run does first.
func publishedPort(ctx context.Context, container string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	return waitForPublishedPort(ctx, 100*time.Millisecond, func() ([]byte, error) {
		return exec.Command("docker", "port", container, "5432/tcp").CombinedOutput()
	})
}

// connect opens a pool on databaseURL once the server answers.
func connect(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(context.Background(), databaseURL)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if err = pool.Ping(ctx); err == nil {
			return pool, nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			pool.Close()
			return nil, fmt.Errorf("postgres never became ready: %w", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitForPublishedPort polls lookup until Docker reports the published host
// port. Docker returns success with empty output while the mapping is still
// pending, so a single call can yield an empty host:port and a connection URL
// that silently falls back to a unix socket.
func waitForPublishedPort(ctx context.Context, retryInterval time.Duration, lookup func() ([]byte, error)) (string, error) {
	var lastErr error
	for {
		out, err := lookup()
		if err == nil {
			if hostport := parsePublishedPort(out); hostport != "" {
				return hostport, nil
			}
			lastErr = fmt.Errorf("docker port returned empty output")
		} else {
			detail := strings.TrimSpace(string(out))
			if detail == "" {
				lastErr = fmt.Errorf("docker port: %w", err)
			} else {
				lastErr = fmt.Errorf("docker port: %w: %s", err, detail)
			}
		}

		timer := time.NewTimer(retryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", fmt.Errorf("docker port was not published before timeout: %v: %w", lastErr, ctx.Err())
		case <-timer.C:
		}
	}
}

func parsePublishedPort(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		hostport := strings.TrimSpace(line)
		if hostport == "" {
			continue
		}
		if i := strings.LastIndex(hostport, "://"); i >= 0 {
			hostport = hostport[i+3:]
		}
		if hostport != "" {
			return hostport
		}
	}
	return ""
}
