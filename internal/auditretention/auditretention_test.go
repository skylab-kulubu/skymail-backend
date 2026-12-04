package auditretention_test

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/auditretention"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// person is a subject a line names: it must not reach a log or a metric.
const person = "22222222-2222-4222-8222-222222222222"

func TestConfigFromEnv(t *testing.T) {
	cfg, err := auditretention.ConfigFromEnv(func(string) string { return "" })
	if err != nil || cfg.Mode != auditretention.ModeDryRun || cfg.MaxDeletes != auditretention.DefaultMaxDeletes {
		t.Fatalf("default: %+v %v", cfg, err)
	}
	env := map[string]string{"SKYMAIL_AUDIT_RETENTION": "apply", "SKYMAIL_AUDIT_RETENTION_MAX_DELETES": "50000"}
	if cfg, err := auditretention.ConfigFromEnv(func(k string) string { return env[k] }); err != nil || cfg.Mode != auditretention.ModeApply || cfg.MaxDeletes != 50000 {
		t.Fatalf("set: %+v %v", cfg, err)
	}
	for k, v := range map[string]string{"SKYMAIL_AUDIT_RETENTION": "on", "SKYMAIL_AUDIT_RETENTION_MAX_DELETES": "-1"} {
		bad := map[string]string{k: v}
		if _, err := auditretention.ConfigFromEnv(func(key string) string { return bad[key] }); err == nil {
			t.Fatalf("%s=%s taken", k, v)
		}
	}
}

func TestScheduleAndCutoff(t *testing.T) {
	// 03:00 in Istanbul is 00:00 UTC.
	if due := auditretention.DueSince(time.Date(2029, 12, 9, 23, 59, 0, 0, time.UTC)); !due.IsZero() {
		t.Fatalf("before 03:00: %v", due)
	}
	if due := auditretention.DueSince(time.Date(2029, 12, 10, 0, 0, 0, 0, time.UTC)); !due.Equal(time.Date(2029, 12, 10, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("at 03:00: %v", due)
	}
	now := time.Date(2029, 12, 10, 1, 0, 0, 0, time.UTC)
	if got := auditretention.Cutoff(now); !got.Equal(time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)) {
		t.Fatalf("cutoff: %v", got)
	}
	// A line of 29 February is kept a day longer, never shorter.
	if got := auditretention.Cutoff(time.Date(2031, 3, 1, 0, 0, 0, 0, time.UTC)); !got.Equal(time.Date(2028, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("cutoff after a leap day: %v", got)
	}
}

func start(t *testing.T) *pgxpool.Pool {
	t.Helper()
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	return db.Pool
}

// line writes an audit line naming person at at.
func line(t *testing.T, db *pgxpool.Pool, at time.Time, action string) {
	t.Helper()
	if _, err := db.Exec(context.Background(), `INSERT INTO audit_log (at, actor_sub, action, target, details)
		VALUES ($1, $2, $3, $4, jsonb_build_object('owner', $2::text))`, at, person, action, "person:"+person); err != nil {
		t.Fatal(err)
	}
}

func actions(t *testing.T, db *pgxpool.Pool) []string {
	t.Helper()
	rows, err := db.Query(context.Background(), `SELECT action FROM audit_log WHERE action <> $1 ORDER BY at`, auditretention.ActionRun)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

func receipts(t *testing.T, db *pgxpool.Pool) []map[string]any {
	t.Helper()
	rows, err := db.Query(context.Background(), `SELECT actor_sub IS NULL, target, details FROM audit_log WHERE action = $1 ORDER BY id`, auditretention.ActionRun)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var system bool
		var target string
		var details map[string]any
		if err := rows.Scan(&system, &target, &details); err != nil {
			t.Fatal(err)
		}
		if !system || target != auditretention.TargetLog {
			t.Fatalf("receipt by someone or of something else: %v %q", system, target)
		}
		out = append(out, details)
	}
	return out
}

// TestBoundary is the ticket's acceptance: a line 3 years − 1 s old stays,
// one 3 years + 1 s old goes; a dry run deletes nothing; each run leaves a
// receipt naming nobody and runs once a day.
func TestBoundary(t *testing.T) {
	db := start(t)
	ctx := context.Background()
	now := time.Date(2029, 12, 10, 1, 0, 0, 0, time.UTC) // 04:00 in Istanbul
	cutoff := auditretention.Cutoff(now)
	line(t, db, cutoff.Add(-time.Second), "older")  // 3 years + 1 s
	line(t, db, cutoff, "exactly")                  // 3 years: not past them
	line(t, db, cutoff.Add(time.Second), "younger") // 3 years − 1 s
	line(t, db, now.Add(-time.Hour), "recent")
	clock := func() time.Time { return now }

	dry := auditretention.NewJob(db, clock, zerolog.Nop(), auditretention.Config{Mode: auditretention.ModeDryRun, MaxDeletes: 10}, nil)
	ran, report, err := dry.Tick(ctx)
	if err != nil || !ran || report.Expired != 1 || report.Deleted != 0 || report.Held {
		t.Fatalf("dry run: %v %+v %v", ran, report, err)
	}
	if got := strings.Join(actions(t, db), ","); got != "older,exactly,younger,recent" {
		t.Fatalf("a dry run deleted: %s", got)
	}

	metrics := auditretention.NewMetrics(db, auditretention.ModeApply)
	apply := auditretention.NewJob(db, clock, zerolog.Nop(), auditretention.Config{Mode: auditretention.ModeApply, MaxDeletes: 10}, metrics)
	ran, report, err = apply.Tick(ctx)
	if err != nil || !ran || report.Expired != 1 || report.Deleted != 1 || report.Held || !report.Cutoff.Equal(cutoff) {
		t.Fatalf("apply: %v %+v %v", ran, report, err)
	}
	if got := strings.Join(actions(t, db), ","); got != "exactly,younger,recent" {
		t.Fatalf("after apply: %s", got)
	}
	got := receipts(t, db)
	if len(got) != 2 || got[0]["mode"] != "dry-run" || got[0]["deleted"] != float64(0) || got[0]["expired"] != float64(1) ||
		got[1]["mode"] != "apply" || got[1]["deleted"] != float64(1) || got[1]["cutoff"] != cutoff.Format(time.RFC3339) {
		t.Fatalf("receipts: %v", got)
	}

	// Once a day: the same day runs no more, in either mode.
	for _, j := range []*auditretention.Job{dry, apply} {
		if ran, _, err := j.Tick(ctx); err != nil || ran {
			t.Fatalf("ran twice a day: %v %v", ran, err)
		}
	}
	// Before 03:00 it is not due.
	early := auditretention.NewJob(db, func() time.Time { return time.Date(2029, 12, 10, 23, 0, 0, 0, time.UTC) },
		zerolog.Nop(), auditretention.Config{Mode: auditretention.ModeApply, MaxDeletes: 10}, nil)
	if ran, _, err := early.Tick(ctx); err != nil || ran {
		t.Fatalf("before the hour: %v %v", ran, err)
	}

	var out bytes.Buffer
	metrics.Write(ctx, &out)
	for _, want := range []string{
		`skymail_audit_retention_mode{mode="apply"} 1`,
		`skymail_audit_retention_runs_total{result="ok"} 1`,
		`skymail_audit_retention_deleted_total 1`,
		`skymail_audit_retention_expired 1`,
		`skymail_audit_retention_last_run_timestamp_seconds 1891558800`,
		`skymail_audit_log_oldest_timestamp_seconds 1796864400`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), person) {
		t.Fatal("a metric names a person")
	}
}

// TestBatchesAndBrake: past the limit nothing is deleted and the day counts
// as run; within it every line goes, a batch at a time.
func TestBatchesAndBrake(t *testing.T) {
	db := start(t)
	ctx := context.Background()
	now := time.Date(2029, 12, 10, 1, 0, 0, 0, time.UTC)
	n := 2*auditretention.BatchSize + 500
	if _, err := db.Exec(ctx, `INSERT INTO audit_log (at, actor_sub, action, target)
		SELECT $1::timestamptz - make_interval(secs => i), NULL, 'old', 'x' FROM generate_series(1, $2) AS i`,
		auditretention.Cutoff(now), n); err != nil {
		t.Fatal(err)
	}
	line(t, db, now, "new")

	var logs bytes.Buffer
	held := auditretention.NewJob(db, func() time.Time { return now }, zerolog.New(&logs),
		auditretention.Config{Mode: auditretention.ModeApply, MaxDeletes: n - 1}, nil)
	ran, report, err := held.Tick(ctx)
	if err != nil || !ran || !report.Held || report.Expired != int64(n) || report.Deleted != 0 {
		t.Fatalf("held: %v %+v %v", ran, report, err)
	}
	if ran, _, _ := held.Tick(ctx); ran {
		t.Fatal("a held run is not the day's run")
	}
	var left int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'old'`).Scan(&left); err != nil || left != n {
		t.Fatalf("held deleted: %d %v", left, err)
	}

	next := now.Add(24 * time.Hour)
	apply := auditretention.NewJob(db, func() time.Time { return next }, zerolog.Nop(),
		auditretention.Config{Mode: auditretention.ModeApply, MaxDeletes: n}, nil)
	ran, report, err = apply.Tick(ctx)
	if err != nil || !ran || report.Held || report.Deleted != int64(n) {
		t.Fatalf("apply: %v %+v %v", ran, report, err)
	}
	if got := strings.Join(actions(t, db), ","); got != "new" {
		t.Fatalf("left: %s", got)
	}
}

// TestSkipsHeldLine: a line another transaction holds (an account erasure
// rewriting it) is not waited for; the next run takes it.
func TestSkipsHeldLine(t *testing.T) {
	db := start(t)
	ctx := context.Background()
	now := time.Date(2029, 12, 10, 1, 0, 0, 0, time.UTC)
	line(t, db, auditretention.Cutoff(now).Add(-time.Hour), "held")
	line(t, db, auditretention.Cutoff(now).Add(-time.Minute), "free")

	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE audit_log SET actor_sub = $1 WHERE action = 'held'`, "00000000-0000-4000-8000-000000000000"); err != nil {
		t.Fatal(err)
	}

	cfg := auditretention.Config{Mode: auditretention.ModeApply, MaxDeletes: 10}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	report, err := auditretention.NewJob(db, func() time.Time { return now }, zerolog.Nop(), cfg, nil).Sweep(wait, now)
	if err != nil || report.Expired != 2 || report.Deleted != 1 {
		t.Fatalf("with a held line: %+v %v", report, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	report, err = auditretention.NewJob(db, func() time.Time { return now }, zerolog.Nop(), cfg, nil).Sweep(ctx, now)
	if err != nil || report.Deleted != 1 || len(actions(t, db)) != 0 {
		t.Fatalf("next run: %+v %v %v", report, err, actions(t, db))
	}
}

// TestOneTask: while another task holds the lock nothing runs.
func TestOneTask(t *testing.T) {
	db := start(t)
	ctx := context.Background()
	conn, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, auditretention.LockName); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2029, 12, 10, 1, 0, 0, 0, time.UTC)
	job := auditretention.NewJob(db, func() time.Time { return now }, zerolog.Nop(),
		auditretention.Config{Mode: auditretention.ModeApply, MaxDeletes: 10}, nil)
	if ran, _, err := job.Tick(ctx); err != nil || ran {
		t.Fatalf("ran beside another task: %v %v", ran, err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, auditretention.LockName); err != nil {
		t.Fatal(err)
	}
	if ran, _, err := job.Tick(ctx); err != nil || !ran {
		t.Fatalf("after the lock: %v %v", ran, err)
	}
}

// lockedBuffer is a log both the job and the test touch.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestRunLogsCounts: the run's line carries counts, never a line's content;
// off runs nothing.
func TestRunLogsCounts(t *testing.T) {
	db := start(t)
	now := time.Date(2029, 12, 10, 1, 0, 0, 0, time.UTC)
	line(t, db, auditretention.Cutoff(now).Add(-time.Second), "address.assigned")

	off := auditretention.NewJob(db, func() time.Time { return now }, zerolog.Nop(), auditretention.Config{Mode: auditretention.ModeOff}, nil)
	if ran, _, err := off.Tick(context.Background()); err != nil || ran {
		t.Fatalf("off ran: %v %v", ran, err)
	}

	var logs lockedBuffer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		auditretention.NewJob(db, func() time.Time { return now }, zerolog.New(&logs),
			auditretention.Config{Mode: auditretention.ModeApply, MaxDeletes: 10}, nil).Run(ctx, time.Hour)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), `"event":"audit_retention"`) {
		if time.Now().After(deadline) {
			t.Fatalf("no run: %s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	got := logs.String()
	if !strings.Contains(got, `"deleted":1`) || !strings.Contains(got, `"expired":1`) || strings.Contains(got, person) || strings.Contains(got, "address.assigned") {
		t.Fatalf("log: %s", got)
	}
}
