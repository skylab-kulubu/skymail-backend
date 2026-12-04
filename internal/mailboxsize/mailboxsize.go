// Package mailboxsize watches info@'s size (ticket 20; SPEC §10, D5: a
// UserMailbox of 100 GB, and SkyMail deletes no message). Once a day it
// adds up the size of every folder (graph.Client.MailboxSize: Graph has no
// mailbox size SkyMail may read), keeps the measurement (mailbox_size, for
// /v1/metrics on every task) and, from the threshold on (80 % by default),
// raises the alarm: an error line every day it is over, and YK told
// through SkyNotify (the notices' queue of tickets 35 and 19, kind
// mailbox_size) once per band: the threshold, then every 5 % above it.
// What to do when it fills (online archive, attachments taken out) is a
// decision of its own (SPEC §10).
package mailboxsize

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/notices"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

// The measurement's schedule: once a day, the first tick after RunHour
// (Istanbul) that finds it has not run since (job_runs, as the other daily
// jobs); one task at a time (LockName). A measurement Graph does not answer
// is tried again at the next tick.
const (
	JobName      = "mailbox-size"
	LockName     = "skymail-backend mailbox size"
	RunHour      = 6
	TickInterval = 15 * time.Minute
)

// The defaults: info@ is a 100 GB UserMailbox (D5); YK is warned from 80 %
// (SPEC §10), and again every BandStep above it.
const (
	DefaultQuotaGB      = 100
	DefaultAlertPercent = 80
	BandStep            = 5
	gb                  = int64(1) << 30
)

var istanbul = time.FixedZone("TRT", 3*60*60)

// DueSince is when the measurement of the day now is in became due:
// RunHour of today in Istanbul; the zero time before it.
func DueSince(now time.Time) time.Time {
	day := now.In(istanbul)
	due := time.Date(day.Year(), day.Month(), day.Day(), RunHour, 0, 0, 0, istanbul)
	if now.Before(due) {
		return time.Time{}
	}
	return due
}

// Config is the job's settings.
type Config struct {
	// QuotaBytes is what info@ is measured against (SKYMAIL_MAILBOX_QUOTA_GB).
	QuotaBytes int64
	// AlertPercent is the threshold (SKYMAIL_MAILBOX_ALERT_PERCENT).
	AlertPercent int
	// AppURL is SkyMail's address: the notice's link.
	AppURL string
}

// ConfigFromEnv reads SKYMAIL_MAILBOX_QUOTA_GB (a whole number of GB, 1 to
// 1024; default 100) and SKYMAIL_MAILBOX_ALERT_PERCENT (50 to 99; default
// 80); anything else stops startup. appURL is SkyMail's address.
func ConfigFromEnv(value func(string) string, appURL string) (Config, error) {
	cfg := Config{QuotaBytes: DefaultQuotaGB * gb, AlertPercent: DefaultAlertPercent, AppURL: appURL}
	if raw := strings.TrimSpace(value("SKYMAIL_MAILBOX_QUOTA_GB")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 1024 {
			return cfg, errors.New("SKYMAIL_MAILBOX_QUOTA_GB is a whole number of GB from 1 to 1024")
		}
		cfg.QuotaBytes = int64(n) * gb
	}
	if raw := strings.TrimSpace(value("SKYMAIL_MAILBOX_ALERT_PERCENT")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 50 || n > 99 {
			return cfg, errors.New("SKYMAIL_MAILBOX_ALERT_PERCENT is a whole number from 50 to 99")
		}
		cfg.AlertPercent = n
	}
	return cfg, nil
}

// Band is the warning band of percent: 0 under the threshold, else the
// threshold and every BandStep above it (80, 85, 90 … by default).
func (c Config) Band(percent int) int {
	if percent < c.AlertPercent {
		return 0
	}
	return c.AlertPercent + BandStep*((percent-c.AlertPercent)/BandStep)
}

// Measurer measures a mailbox (graph.Client).
type Measurer interface {
	MailboxSize(ctx context.Context, mailbox string) (graph.MailboxSize, error)
}

// Report is one measurement and what it did; it names nobody.
type Report struct {
	Bytes, Quota     int64
	Percent          int
	Folders, Unsized int
	// Band is the warning band (0: under the threshold); Told how many YK
	// members were queued a notice (a band higher than the last one told).
	Band, Told int
}

// Job measures info@ once a day.
type Job struct {
	db      *pgxpool.Pool
	graph   Measurer
	mailbox string
	now     func() time.Time
	logger  zerolog.Logger
	cfg     Config
	metrics *Metrics
}

// NewJob measures mailbox through graph and keeps it in db, as cfg says;
// metrics (nil: none) count the runs.
func NewJob(db *pgxpool.Pool, graph Measurer, mailbox string, now func() time.Time, logger zerolog.Logger, cfg Config, metrics *Metrics) *Job {
	return &Job{db: db, graph: graph, mailbox: mailbox, now: now, logger: logger, cfg: cfg, metrics: metrics}
}

// Run ticks every interval until ctx ends.
func (j *Job) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		_, _, err := j.Tick(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			class := reader.FailureClass(err)
			if errors.Is(err, ErrNoSize) {
				class = "no_size"
			}
			j.logger.Warn().Str("event", "mailbox_size_failed").Str("error", class).
				Msg("info@'s size was not measured; the last measurement stays, it is tried again")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// log writes what a measurement found: the alarm (an error line) every day
// the mailbox is over the threshold; a warning when some folders answered
// no size (the sum is then a lower bound).
func (j *Job) log(r Report) {
	if r.Band > 0 {
		j.logger.Error().Str("event", "mailbox_size_high").Int64("bytes", r.Bytes).Int64("quota_bytes", r.Quota).
			Int("percent", r.Percent).Int("band", r.Band).Int("told", r.Told).
			Msg("info@ is over its size threshold: YK decides (online archive, attachments taken out)")
	}
	if r.Folders > 0 && r.Unsized > 0 {
		j.logger.Warn().Str("event", "mailbox_size_partial").Int("folders", r.Folders).Int("unsized", r.Unsized).
			Msg("some of info@'s folders answered no size: the measurement is a lower bound")
	}
	j.logger.Info().Str("event", "mailbox_size").Int64("bytes", r.Bytes).Int64("quota_bytes", r.Quota).Int("percent", r.Percent).
		Int("folders", r.Folders).Msg("info@ measured")
}

// Tick measures when the day's measurement is due and has not run yet,
// holding the job's lock; ran is false when it was not due, already ran or
// another task holds the lock.
func (j *Job) Tick(ctx context.Context) (ran bool, report Report, err error) {
	now := j.now()
	due := DueSince(now)
	if due.IsZero() {
		return false, report, nil
	}
	conn, err := j.db.Acquire(ctx)
	if err != nil {
		return false, report, fmt.Errorf("mailbox size lock: %w", err)
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, LockName).Scan(&locked); err != nil {
		return false, report, fmt.Errorf("mailbox size lock: %w", err)
	}
	if !locked {
		return false, report, nil
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, LockName)
	}()
	var last time.Time
	err = conn.QueryRow(ctx, `SELECT ran_at FROM job_runs WHERE name = $1`, JobName).Scan(&last)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, report, err
	}
	if err == nil && !last.Before(due) {
		return false, report, nil
	}
	report, err = j.Measure(ctx, now)
	j.metrics.observe(err)
	if err != nil {
		return true, report, err
	}
	j.log(report)
	_, err = conn.Exec(ctx, `INSERT INTO job_runs (name, ran_at) VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET ran_at = EXCLUDED.ran_at`, JobName, now)
	return true, report, err
}

// ErrNoSize: Graph answered no folder's size (no folder, or none with the
// property): no measurement, the last one stays, the run failed.
var ErrNoSize = errors.New("mailbox size: no folder answered a size")

// Measure measures info@ at now, keeps it and, in a higher band than YK
// was last told of, queues YK's notices, all in one transaction. A
// measurement without a single sized folder is none (ErrNoSize).
func (j *Job) Measure(ctx context.Context, now time.Time) (Report, error) {
	size, err := j.graph.MailboxSize(ctx, j.mailbox)
	if err != nil {
		return Report{}, err
	}
	if size.Folders == 0 || size.Unsized >= size.Folders {
		return Report{Folders: size.Folders, Unsized: size.Unsized}, ErrNoSize
	}
	r := Report{Bytes: size.Bytes, Quota: j.cfg.QuotaBytes, Folders: size.Folders, Unsized: size.Unsized}
	r.Percent = int(min(size.Bytes*100/j.cfg.QuotaBytes, 1000))
	r.Band = j.cfg.Band(r.Percent)
	err = pgx.BeginFunc(ctx, j.db, func(tx pgx.Tx) error {
		var told *int
		err := tx.QueryRow(ctx, `SELECT alerted_band FROM mailbox_size WHERE mailbox = $1 FOR UPDATE`, j.mailbox).Scan(&told)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var band *int
		if r.Band > 0 {
			b := r.Band
			if told != nil && *told > b {
				// Down a band but still over: told of the higher one already.
				b = *told
			}
			band = &b
			if told == nil || r.Band > *told {
				if r.Told, err = j.tell(ctx, tx, r, now); err != nil {
					return err
				}
			}
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO mailbox_size (mailbox, measured_at, size_bytes, quota_bytes, folders, unsized_folders, alerted_band)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (mailbox) DO UPDATE SET measured_at = EXCLUDED.measured_at, size_bytes = EXCLUDED.size_bytes,
				quota_bytes = EXCLUDED.quota_bytes, folders = EXCLUDED.folders, unsized_folders = EXCLUDED.unsized_folders,
				alerted_band = EXCLUDED.alerted_band`,
			j.mailbox, now, r.Bytes, r.Quota, r.Folders, r.Unsized, band)
		return err
	})
	return r, err
}

// tell queues the mailbox_size notice of r to every YK member with an
// active address (core's in_yk; the team digest's people, ticket 19), not
// being erased. The key is the person, the band and the day: told once.
func (j *Job) tell(ctx context.Context, tx pgx.Tx, r Report, now time.Time) (int, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT owner_sub FROM addresses
		WHERE state = 'active' AND owner_sub IS NOT NULL AND owner_sub <> $1 AND NOT owner_erasing AND coalesce(in_yk, false)
		ORDER BY owner_sub`, addresses.ErasedOwner)
	if err != nil {
		return 0, err
	}
	people, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	raw, err := json.Marshal(map[string]any{
		"UsedGb":       strconv.FormatFloat(math.Round(float64(r.Bytes)/float64(gb)*10)/10, 'f', 1, 64),
		"QuotaGb":      r.Quota / gb,
		"Percent":      r.Percent,
		"AlertPercent": j.cfg.AlertPercent,
		"TeamUrl":      j.cfg.AppURL + "/team",
	})
	if err != nil {
		return 0, err
	}
	day := now.In(istanbul).Format("2006-01-02")
	told := 0
	for _, sub := range people {
		key := "skymail:mailbox-size:" + sub + ":" + strconv.Itoa(r.Band) + ":" + day
		// A newer warning gives up the person's unsent one: it tells more.
		if _, err := tx.Exec(ctx, `
			UPDATE address_notices SET given_up_at = $4, last_error = 'superseded', variables = NULL
			WHERE owner_sub = $1 AND kind = $2 AND idempotency_key <> $3 AND sent_at IS NULL AND given_up_at IS NULL`,
			sub, notices.KindMailboxSize, key, now); err != nil {
			return told, err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO address_notices (idempotency_key, kind, owner_sub, variables, created_at, next_attempt_at)
			VALUES ($1, $2, $3, $4, $5, $5)
			ON CONFLICT (idempotency_key) DO NOTHING`, key, notices.KindMailboxSize, sub, raw, now)
		if err != nil {
			return told, err
		}
		told += int(tag.RowsAffected())
	}
	return told, nil
}

// Metrics are the measurement's numbers for /v1/metrics: the last
// measurement, read from the database at each scrape (any task answers
// it), and this task's runs.
type Metrics struct {
	db      *pgxpool.Pool
	mailbox string
	alert   int

	mu   sync.Mutex
	runs map[string]int64
}

// NewMetrics reads mailbox's measurement from db (nil: none) and states
// the threshold alertPercent.
func NewMetrics(db *pgxpool.Pool, mailbox string, alertPercent int) *Metrics {
	return &Metrics{db: db, mailbox: mailbox, alert: alertPercent, runs: map[string]int64{}}
}

func (m *Metrics) observe(err error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.runs["failed"]++
		return
	}
	m.runs["ok"]++
}

// scrapeTimeout bounds the measurement's read at a scrape.
const scrapeTimeout = 2 * time.Second

// Write writes the metrics in Prometheus' text format. The alarm rule:
// skymail_mailbox_size_ratio >= skymail_mailbox_size_alert_ratio.
func (m *Metrics) Write(ctx context.Context, w io.Writer) {
	if m == nil {
		return
	}
	var b strings.Builder
	m.mu.Lock()
	b.WriteString("# HELP skymail_mailbox_size_runs_total info@'s daily size measurements on this task, by result (ok, failed).\n# TYPE skymail_mailbox_size_runs_total counter\n")
	for _, result := range []string{"ok", "failed"} {
		fmt.Fprintf(&b, "skymail_mailbox_size_runs_total{result=%q} %d\n", result, m.runs[result])
	}
	m.mu.Unlock()
	fmt.Fprintf(&b, "# HELP skymail_mailbox_size_alert_ratio The share of the quota from which YK is warned.\n# TYPE skymail_mailbox_size_alert_ratio gauge\nskymail_mailbox_size_alert_ratio %g\n", float64(m.alert)/100)
	if m.db != nil {
		qctx, cancel := context.WithTimeout(ctx, scrapeTimeout)
		defer cancel()
		var at time.Time
		var size, quota int64
		var folders, unsized int
		err := m.db.QueryRow(qctx, `SELECT measured_at, size_bytes, quota_bytes, folders, unsized_folders FROM mailbox_size WHERE mailbox = $1`,
			m.mailbox).Scan(&at, &size, &quota, &folders, &unsized)
		if err == nil {
			fmt.Fprintf(&b, "# HELP skymail_mailbox_size_bytes info@'s size at the last measurement (the folders' sum).\n# TYPE skymail_mailbox_size_bytes gauge\nskymail_mailbox_size_bytes %d\n", size)
			fmt.Fprintf(&b, "# HELP skymail_mailbox_quota_bytes What info@ is measured against.\n# TYPE skymail_mailbox_quota_bytes gauge\nskymail_mailbox_quota_bytes %d\n", quota)
			fmt.Fprintf(&b, "# HELP skymail_mailbox_size_ratio info@'s size over its quota.\n# TYPE skymail_mailbox_size_ratio gauge\nskymail_mailbox_size_ratio %g\n", float64(size)/float64(quota))
			fmt.Fprintf(&b, "# HELP skymail_mailbox_size_unsized_folders Folders that answered no size at the last measurement (the size is a lower bound).\n# TYPE skymail_mailbox_size_unsized_folders gauge\nskymail_mailbox_size_unsized_folders %d\n", unsized)
			fmt.Fprintf(&b, "# HELP skymail_mailbox_size_measured_timestamp_seconds When info@ was last measured.\n# TYPE skymail_mailbox_size_measured_timestamp_seconds gauge\nskymail_mailbox_size_measured_timestamp_seconds %d\n", at.Unix())
		}
	}
	_, _ = io.WriteString(w, b.String())
}
