// Package auditretention deletes the audit log's lines once they are 3
// years old (ticket 27; SPEC §10, ADR-0062's 2026-12-02 addendum: "SkyMail:
// denetim kaydı … 3 yıl, sonra silinir"). It is SkyMail's periodic
// destruction run for audit_log, as ADR-0062 has every service run one:
// once a day, one task at a time (an advisory lock), in small batches, off,
// dry-run (the default: it counts, deletes nothing) or apply, a brake on a
// large change, and a receipt that names nobody (rule, time, counts).
//
// Account erasure (ticket 20, erasure.EraseOwnerTx) does not delete audit
// lines: it rewrites the person in them to Silinmiş kullanıcı, and they
// keep their 3 years. This job goes by a line's age (at) alone, whatever it
// names; it never waits for a line an erasure holds (SKIP LOCKED: the next
// run takes it).
package auditretention

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

// RetentionYears is how long an audit line is kept (SPEC §10, ADR-0062).
const RetentionYears = 3

// Cutoff is the oldest a line may be at now: a line written before it is
// past its 3 years. A 29 February goes to 1 March (the line is kept a day
// longer, never shorter).
func Cutoff(now time.Time) time.Time {
	return now.AddDate(-RetentionYears, 0, 0)
}

// The run's schedule: once a day, the first tick after RunHour (Istanbul)
// that finds it has not run since (job_runs, as the other daily jobs); one
// task at a time (LockName). A run that fails is tried again at the next
// tick; what it deleted stays deleted (each batch is its own transaction).
const (
	// JobName is the run's row in job_runs (a dry run's is its own).
	JobName = "audit-retention"
	// LockName names the session advisory lock a run holds.
	LockName = "skymail-backend audit retention"
	// RunHour is when the day's run is due, in Istanbul (UTC+3 all year).
	RunHour = 3
	// TickInterval is how often a task looks whether the day's run is due.
	TickInterval = 15 * time.Minute
	// BatchSize is how many lines one transaction deletes.
	BatchSize = 1000
	// DefaultMaxDeletes is the brake: a run that finds more lines past
	// their 3 years deletes none (SKYMAIL_AUDIT_RETENTION_MAX_DELETES).
	DefaultMaxDeletes = 10000
)

var istanbul = time.FixedZone("TRT", 3*60*60)

// DueSince is when the run of the day now is in became due: RunHour of
// today in Istanbul; the zero time before it.
func DueSince(now time.Time) time.Time {
	day := now.In(istanbul)
	due := time.Date(day.Year(), day.Month(), day.Day(), RunHour, 0, 0, 0, istanbul)
	if now.Before(due) {
		return time.Time{}
	}
	return due
}

// Mode is SKYMAIL_AUDIT_RETENTION: off (no run), dry-run (counts what it
// would delete, deletes nothing) or apply (ADR-0062's off | dry-run |
// apply).
type Mode string

const (
	ModeOff    Mode = "off"
	ModeDryRun Mode = "dry-run"
	ModeApply  Mode = "apply"
)

// Config is the job's settings.
type Config struct {
	Mode Mode
	// MaxDeletes is the brake: the most lines one run deletes; a run that
	// finds more deletes none.
	MaxDeletes int
}

// ConfigFromEnv reads SKYMAIL_AUDIT_RETENTION (default dry-run: ADR-0062
// has every new rule start in a dry run) and
// SKYMAIL_AUDIT_RETENTION_MAX_DELETES (a whole number, 0 or more; default
// DefaultMaxDeletes); anything else stops startup.
func ConfigFromEnv(value func(string) string) (Config, error) {
	cfg := Config{Mode: ModeDryRun, MaxDeletes: DefaultMaxDeletes}
	switch raw := Mode(strings.TrimSpace(value("SKYMAIL_AUDIT_RETENTION"))); raw {
	case "":
	case ModeOff, ModeDryRun, ModeApply:
		cfg.Mode = raw
	default:
		return cfg, fmt.Errorf("SKYMAIL_AUDIT_RETENTION is off, dry-run or apply, not %q", string(raw))
	}
	if raw := strings.TrimSpace(value("SKYMAIL_AUDIT_RETENTION_MAX_DELETES")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("SKYMAIL_AUDIT_RETENTION_MAX_DELETES is a whole number, 0 or more, not %q", raw)
		}
		cfg.MaxDeletes = n
	}
	return cfg, nil
}

// The receipt: an audit line of its own, written by SkyMail (actor null)
// at the run's time, at the end of every run that went through, dry or
// not. It names nobody; it is kept 3 years as every line.
const (
	ActionRun = "audit_log.retention"
	TargetLog = "audit_log"
)

// Report is what one run did, or in a dry run would do. It names nobody.
//
//   - Cutoff: lines written before it are past their 3 years.
//   - Expired: how many there were when the run began.
//   - Limit, Held: the brake; past Limit none is deleted.
//   - Deleted: how many the run deleted (0 in a dry run or held).
type Report struct {
	Mode    Mode      `json:"mode"`
	Cutoff  time.Time `json:"cutoff"`
	Expired int64     `json:"expired"`
	Limit   int       `json:"limit"`
	Held    bool      `json:"held"`
	Deleted int64     `json:"deleted"`
}

// Job deletes the audit lines past their 3 years, once a day.
type Job struct {
	db      *pgxpool.Pool
	now     func() time.Time
	logger  zerolog.Logger
	cfg     Config
	metrics *Metrics
}

// NewJob deletes from db's audit_log as cfg says; now is the clock;
// metrics (nil: none) count the runs.
func NewJob(db *pgxpool.Pool, now func() time.Time, logger zerolog.Logger, cfg Config, metrics *Metrics) *Job {
	return &Job{db: db, now: now, logger: logger, cfg: cfg, metrics: metrics}
}

// runName is the run's row in job_runs: a dry run's is its own, so
// turning apply on the same day still runs.
func (j *Job) runName() string {
	return runName(j.cfg.Mode)
}

func runName(mode Mode) string {
	if mode == ModeDryRun {
		return JobName + ":" + string(ModeDryRun)
	}
	return JobName
}

// Run ticks every interval until ctx ends: the day's run when it is due.
func (j *Job) Run(ctx context.Context, interval time.Duration) {
	if j.cfg.Mode == ModeOff {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		ran, report, err := j.Tick(ctx)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil:
			j.logger.Warn().Str("event", "audit_retention_failed").Str("error", reader.FailureClass(err)).
				Int64("deleted", report.Deleted).
				Msg("the audit log's retention run did not go through; it is tried again")
		case ran && report.Held:
			j.logger.Error().Str("event", "audit_retention_held").Str("mode", string(report.Mode)).
				Time("cutoff", report.Cutoff).Int64("expired", report.Expired).Int("limit", report.Limit).
				Msg("more audit lines are past their 3 years than the run's limit: none was deleted (SKYMAIL_AUDIT_RETENTION_MAX_DELETES lets a meant cleanup through)")
		case ran:
			j.logger.Info().Str("event", "audit_retention").Str("mode", string(report.Mode)).
				Time("cutoff", report.Cutoff).Int64("expired", report.Expired).Int64("deleted", report.Deleted).
				Int("limit", report.Limit).Msg("audit log retention")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick runs the day's run when it is due and has not run yet, holding the
// job's lock; ran is false when it was not due, already ran, the job is
// off or another task holds the lock. A run the brake held counts as the
// day's run (it says so every day until the limit or the lines change).
func (j *Job) Tick(ctx context.Context) (ran bool, report Report, err error) {
	if j.cfg.Mode == ModeOff {
		return false, report, nil
	}
	now := j.now()
	due := DueSince(now)
	if due.IsZero() {
		return false, report, nil
	}
	conn, err := j.db.Acquire(ctx)
	if err != nil {
		return false, report, fmt.Errorf("audit retention lock: %w", err)
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, LockName).Scan(&locked); err != nil {
		return false, report, fmt.Errorf("audit retention lock: %w", err)
	}
	if !locked {
		return false, report, nil
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, LockName)
	}()
	var last time.Time
	err = conn.QueryRow(ctx, `SELECT ran_at FROM job_runs WHERE name = $1`, j.runName()).Scan(&last)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, report, err
	}
	if err == nil && !last.Before(due) {
		return false, report, nil
	}
	report, err = j.Sweep(ctx, now)
	j.metrics.observe(report, err)
	if err != nil {
		return true, report, err
	}
	_, err = conn.Exec(ctx, `INSERT INTO job_runs (name, ran_at) VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET ran_at = EXCLUDED.ran_at`, j.runName(), now)
	return true, report, err
}

// Sweep counts the lines past their 3 years at now and, in apply and
// within the brake, deletes them, BatchSize at a time, each batch its own
// transaction; then writes the run's receipt. A dry run counts and writes
// the receipt only. A line another transaction holds (an account erasure
// rewriting it) is skipped, not waited for: the next run deletes it.
func (j *Job) Sweep(ctx context.Context, now time.Time) (Report, error) {
	r := Report{Mode: j.cfg.Mode, Cutoff: Cutoff(now), Limit: j.cfg.MaxDeletes}
	if err := j.db.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE at < $1`, r.Cutoff).Scan(&r.Expired); err != nil {
		return r, err
	}
	r.Held = r.Expired > int64(r.Limit)
	if j.cfg.Mode == ModeApply && !r.Held {
		for r.Deleted < r.Expired {
			if err := ctx.Err(); err != nil {
				return r, err
			}
			n := min(int64(BatchSize), r.Expired-r.Deleted)
			tag, err := j.db.Exec(ctx, `
				DELETE FROM audit_log WHERE id IN (
					SELECT id FROM audit_log WHERE at < $1 ORDER BY at, id LIMIT $2 FOR UPDATE SKIP LOCKED)`,
				r.Cutoff, n)
			if err != nil {
				return r, err
			}
			r.Deleted += tag.RowsAffected()
			if tag.RowsAffected() < n {
				break
			}
		}
	}
	err := pgx.BeginFunc(ctx, j.db, func(tx pgx.Tx) error {
		return audit.Write(ctx, tx, audit.Entry{
			Actor:  audit.System,
			Action: ActionRun,
			Target: TargetLog,
			At:     now,
			Details: map[string]any{
				"mode":    string(r.Mode),
				"years":   RetentionYears,
				"cutoff":  r.Cutoff.UTC().Format(time.RFC3339),
				"expired": r.Expired,
				"limit":   r.Limit,
				"held":    r.Held,
				"deleted": r.Deleted,
			},
		})
	})
	return r, err
}

// Metrics are the job's numbers for /v1/metrics: this task's runs and
// deletions, and, read from the database at each scrape (any task answers
// it), when the run last went through and how old the oldest line is.
// Counts and times only, never a line's content.
type Metrics struct {
	db   *pgxpool.Pool
	mode Mode

	mu      sync.Mutex
	runs    map[string]int64
	deleted int64
	expired int64
	limit   int
	ran     bool
}

// NewMetrics counts for a job in mode and reads db (nil: no database
// numbers).
func NewMetrics(db *pgxpool.Pool, mode Mode) *Metrics {
	return &Metrics{db: db, mode: mode, runs: map[string]int64{}}
}

func (m *Metrics) observe(r Report, err error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleted += r.Deleted
	result := "ok"
	switch {
	case err != nil:
		result = "failed"
	case r.Held:
		result = "held"
	case r.Mode == ModeDryRun:
		result = "dry_run"
	}
	m.runs[result]++
	if err == nil {
		m.expired, m.limit, m.ran = r.Expired, r.Limit, true
	}
}

// scrapeTimeout bounds the database reads at a scrape.
const scrapeTimeout = 2 * time.Second

// Write writes the metrics in Prometheus' text format. The alarm rules:
// skymail_audit_retention_runs_total{result="held"} rising, and no run in
// two days (time() - skymail_audit_retention_last_run_timestamp_seconds >
// 2 × 86400) while the job is not off; in apply, the oldest line older than
// 3 years and a day.
func (m *Metrics) Write(ctx context.Context, w io.Writer) {
	if m == nil {
		return
	}
	var b strings.Builder
	m.mu.Lock()
	fmt.Fprintf(&b, "# HELP skymail_audit_retention_mode 1 for the audit log retention run's mode.\n# TYPE skymail_audit_retention_mode gauge\nskymail_audit_retention_mode{mode=%q} 1\n", string(m.mode))
	b.WriteString("# HELP skymail_audit_retention_runs_total The audit log retention runs on this task, by result (ok, dry_run, held: more lines than the limit, none deleted; failed).\n# TYPE skymail_audit_retention_runs_total counter\n")
	for _, result := range []string{"ok", "dry_run", "held", "failed"} {
		fmt.Fprintf(&b, "skymail_audit_retention_runs_total{result=%q} %d\n", result, m.runs[result])
	}
	fmt.Fprintf(&b, "# HELP skymail_audit_retention_deleted_total Audit lines past their 3 years this task deleted.\n# TYPE skymail_audit_retention_deleted_total counter\nskymail_audit_retention_deleted_total %d\n", m.deleted)
	if m.ran {
		fmt.Fprintf(&b, "# HELP skymail_audit_retention_expired The audit lines past their 3 years at this task's last run (deleted in apply unless held).\n# TYPE skymail_audit_retention_expired gauge\nskymail_audit_retention_expired %d\n", m.expired)
		fmt.Fprintf(&b, "# HELP skymail_audit_retention_limit The last run's brake: the most lines it deletes.\n# TYPE skymail_audit_retention_limit gauge\nskymail_audit_retention_limit %d\n", m.limit)
	}
	mode := m.mode
	m.mu.Unlock()
	if m.db != nil {
		qctx, cancel := context.WithTimeout(ctx, scrapeTimeout)
		defer cancel()
		var last time.Time
		if err := m.db.QueryRow(qctx, `SELECT ran_at FROM job_runs WHERE name = $1`, runName(mode)).Scan(&last); err == nil {
			fmt.Fprintf(&b, "# HELP skymail_audit_retention_last_run_timestamp_seconds When the audit log retention run (in this mode) last went through, on any task.\n# TYPE skymail_audit_retention_last_run_timestamp_seconds gauge\nskymail_audit_retention_last_run_timestamp_seconds %d\n", last.Unix())
		}
		var oldest *time.Time
		if err := m.db.QueryRow(qctx, `SELECT min(at) FROM audit_log`).Scan(&oldest); err == nil && oldest != nil {
			fmt.Fprintf(&b, "# HELP skymail_audit_log_oldest_timestamp_seconds When the oldest audit line was written (kept 3 years).\n# TYPE skymail_audit_log_oldest_timestamp_seconds gauge\nskymail_audit_log_oldest_timestamp_seconds %d\n", oldest.Unix())
		}
	}
	_, _ = io.WriteString(w, b.String())
}
