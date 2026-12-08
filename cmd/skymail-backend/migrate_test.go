package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// lastLine is the migrate command's report: the last line of its output, a
// JSON object.
func lastLine(t *testing.T, out string) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	var line map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &line); err != nil {
		t.Fatalf("last line is no JSON object: %v\n%s", err, out)
	}
	if line["event"] != "migrations" {
		t.Fatalf("last line is not the report:\n%s", out)
	}
	return line
}

func envOf(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestMigrateCommandRefusesArguments(t *testing.T) {
	var out bytes.Buffer
	if code := migrateCommand(context.Background(), []string{"down"}, envOf(map[string]string{"DATABASE_URL": "postgres://x"}), &out); code != 2 {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
	if line := lastLine(t, out.String()); line["ok"] != false || !strings.Contains(line["error"].(string), "usage") {
		t.Fatalf("report %v", line)
	}
}

func TestMigrateCommandNeedsADatabaseAddress(t *testing.T) {
	var out bytes.Buffer
	if code := migrateCommand(context.Background(), nil, envOf(nil), &out); code != 2 {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
	if line := lastLine(t, out.String()); line["ok"] != false || !strings.Contains(line["error"].(string), "DATABASE_MIGRATIONS_URL") {
		t.Fatalf("report %v", line)
	}
}

func TestMigrateCommandFailsWhenTheDatabaseDoesNotAnswer(t *testing.T) {
	var out bytes.Buffer
	env := envOf(map[string]string{"DATABASE_URL": "postgres://nobody:secret@127.0.0.1:1/none?connect_timeout=1"})
	if code := migrateCommand(context.Background(), nil, env, &out); code != 1 {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
	if line := lastLine(t, out.String()); line["ok"] != false || strings.Contains(out.String(), "secret") {
		t.Fatalf("report %v\n%s", line, out.String())
	}
}

// The job applies every migration with DATABASE_MIGRATIONS_URL (here the
// application's DATABASE_URL answers nobody), reports them, and the second
// run applies nothing.
func TestMigrateCommandAppliesThenFindsNothingToDo(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	env := envOf(map[string]string{
		"DATABASE_URL":            "postgres://nobody@127.0.0.1:1/none?connect_timeout=1",
		"DATABASE_MIGRATIONS_URL": db.URL,
	})
	var out bytes.Buffer
	if code := migrateCommand(context.Background(), nil, env, &out); code != 0 {
		t.Fatalf("first run: exit %d\n%s", code, out.String())
	}
	first := lastLine(t, out.String())
	applied, _ := first["applied"].([]any)
	if first["ok"] != true || first["from"] != float64(0) || first["to"] == float64(0) || first["to"] != first["latest"] ||
		first["ahead"] != false || len(applied) == 0 || applied[len(applied)-1] != first["to"] {
		t.Fatalf("first report %v", first)
	}

	out.Reset()
	if code := migrateCommand(context.Background(), nil, env, &out); code != 0 {
		t.Fatalf("second run: exit %d\n%s", code, out.String())
	}
	again := lastLine(t, out.String())
	if again["ok"] != true || again["from"] != first["to"] || again["to"] != first["to"] || len(again["applied"].([]any)) != 0 {
		t.Fatalf("second report %v", again)
	}
}

// A dirty version stops the job as it stops the server: a person recovers it.
func TestMigrateCommandStopsOnADirtyVersion(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	env := envOf(map[string]string{"DATABASE_URL": db.URL})
	var out bytes.Buffer
	if code := migrateCommand(context.Background(), nil, env, &out); code != 0 {
		t.Fatalf("exit %d\n%s", code, out.String())
	}
	if _, err := db.Pool.Exec(context.Background(), `UPDATE schema_migrations SET dirty = true`); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := migrateCommand(context.Background(), nil, env, &out); code != 1 {
		t.Fatalf("dirty: exit %d\n%s", code, out.String())
	}
	if line := lastLine(t, out.String()); line["ok"] != false || !strings.Contains(line["error"].(string), "dirty") {
		t.Fatalf("report %v", line)
	}
}

// While another process holds the migrations' lock the job waits, then
// finds the schema as that process left it.
func TestMigrateCommandWaitsForTheLock(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	ctx := context.Background()
	holder, err := db.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, migrations.LockName); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- migrateCommand(ctx, nil, envOf(map[string]string{"DATABASE_URL": db.URL}), &out) }()
	select {
	case code := <-done:
		t.Fatalf("ran while the lock was held: exit %d\n%s", code, out.String())
	case <-time.After(1500 * time.Millisecond):
	}
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, migrations.LockName); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 || lastLine(t, out.String())["ok"] != true {
			t.Fatalf("exit %d\n%s", code, out.String())
		}
	case <-time.After(time.Minute):
		t.Fatal("still waiting after the lock was released")
	}
}
