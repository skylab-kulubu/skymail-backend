// Package membership asks core who the owners of club addresses are (core
// docs/club-members.md): whether a person may be given an address, and
// every hour whether the owners of active addresses still are Members
// (ticket 35; the club e-mail design, ADR-0100's 2026-12-03 addendum;
// hourly since ticket 20, the RabbitMQ review's S3: a departure reaches
// SkyMail within the hour, not the next night, until an event wakes it).
package membership

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
)

// Resolver is core's POST /v1/members/resolve (core.Client): one answer
// per subject, in the order asked; any error is no answer for anyone.
type Resolver interface {
	Resolve(ctx context.Context, subs []string) ([]core.Member, error)
}

// Of is what core said of a person, as the addresses take it.
func Of(m core.Member) addresses.Membership {
	return addresses.Membership{Found: m.Found, Erasing: m.Erasing, Member: m.Member, YK: m.YK, Enabled: m.Enabled}
}

// askTimeout bounds one question to core while a YK member waits.
const askTimeout = 5 * time.Second

// defaultRetryAfter is the Retry-After of an assignment refused because
// core did not answer and gave no Retry-After of its own.
const defaultRetryAfter = 30

// Unavailable is the answer to an assignment core gave no answer for (err):
// addresses.ErrMembershipUnavailable, with core's Retry-After when it gave
// one. Nothing was assigned.
func Unavailable(err error) error {
	retry := defaultRetryAfter
	var refused *core.StatusError
	if errors.As(err, &refused) && refused.RetryAfter > 0 {
		retry = int(refused.RetryAfter / time.Second)
	}
	return addresses.ErrMembershipUnavailable.WithRetryAfter(retry)
}

// Check is what core says of sub now, asked with r. Any error (r nil: no
// CORE_URL; core does not answer, refuses or answers off the contract) is
// no answer: the caller assigns nothing (Unavailable). The error names
// nobody.
func Check(ctx context.Context, r Resolver, sub string) (addresses.Membership, error) {
	if r == nil {
		return addresses.Membership{}, errors.New("members resolve: CORE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	answers, err := r.Resolve(ctx, []string{sub})
	if err != nil {
		return addresses.Membership{}, err
	}
	if len(answers) != 1 || answers[0].Sub != sub {
		return addresses.Membership{}, errors.New("members resolve: an answer about someone else")
	}
	return Of(answers[0]), nil
}

// The check's schedule: it runs once an hour, the first tick in an hour
// that finds it has not run in it (every owner, in one run: a whole round
// each time); a run core does not answer is tried again at the next tick.
// An owner is one question in a hundred to core (POST /v1/members/resolve
// takes core.MaxResolve at a time): a few hundred owners are a handful of
// calls an hour, far inside core's 60 a minute.
const (
	// JobName is the check's row in job_runs.
	JobName = "membership"
	// LockName names the session advisory lock a run holds: with several
	// tasks, one runs.
	LockName = "skymail-backend membership"
	// TickInterval is how often a task looks whether the hour's run is due.
	TickInterval = 15 * time.Minute
)

// DueSince is when the run of the hour now is in became due: the hour's
// start (Turkey is UTC+3 all year, so its hours start with UTC's).
func DueSince(now time.Time) time.Time {
	return now.Truncate(time.Hour)
}

// Mode is SKYMAIL_MEMBERSHIP_CHECK: off (no check), dry-run (core is asked
// and what would be done is counted and logged; nothing changes) or on.
type Mode string

const (
	ModeOff    Mode = "off"
	ModeDryRun Mode = "dry-run"
	ModeOn     Mode = "on"
)

// Config is the check's settings.
type Config struct {
	Mode Mode
	// MaxReleases, when set (SKYMAIL_MEMBERSHIP_MAX_RELEASES), is the most
	// releases one run applies, in place of the default brake
	// (ReleaseLimit): for a cleanup YK means.
	MaxReleases *int
}

// ConfigFromEnv reads SKYMAIL_MEMBERSHIP_CHECK (default dry-run: the first
// runs only count, until YK has seen their numbers) and SKYMAIL_MEMBERSHIP_MAX_RELEASES (a whole number,
// 0 or more); anything else stops startup.
func ConfigFromEnv(value func(string) string) (Config, error) {
	cfg := Config{Mode: ModeDryRun}
	switch raw := Mode(strings.TrimSpace(value("SKYMAIL_MEMBERSHIP_CHECK"))); raw {
	case "":
	case ModeOff, ModeDryRun, ModeOn:
		cfg.Mode = raw
	default:
		return cfg, fmt.Errorf("SKYMAIL_MEMBERSHIP_CHECK is off, dry-run or on, not %q", string(raw))
	}
	if raw := strings.TrimSpace(value("SKYMAIL_MEMBERSHIP_MAX_RELEASES")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("SKYMAIL_MEMBERSHIP_MAX_RELEASES is a whole number, 0 or more, not %q", raw)
		}
		cfg.MaxReleases = &n
	}
	return cfg, nil
}

// The brake on mass releases (the review of ticket 35; Microsoft Entra
// Connect's "prevent accidental deletes"): a run whose releases, with those
// SkyMail itself made in the ReleaseWindow before it, would pass
// ReleaseLimit applies none of them. The window keeps the hourly runs from
// releasing the limit every hour: the limit is a day's.
const (
	// ReleaseWindow is the brake's window: the releases of the hourly runs
	// (and of core's member events) in it count against a run's limit.
	ReleaseWindow = 24 * time.Hour
	// releaseFloor is the fewest releases the brake allows a run.
	releaseFloor = 5
	// releasePercent is the share of the owners asked the brake allows.
	releasePercent = 10
)

// ReleaseLimit is the most releases a run that asked about asked owners
// applies with the window's: max(5, 10% of asked), or the configured
// MaxReleases.
func (c Config) ReleaseLimit(asked int) int {
	if c.MaxReleases != nil {
		return *c.MaxReleases
	}
	return max(releaseFloor, asked*releasePercent/100)
}

// Report is what one run did, or in a dry run would do: how many owners
// core was asked about, how many addresses each outcome (addresses.Outcome…)
// met, and the brake: the releases it found, those SkyMail made in the
// window before it (Recent) and its limit. Held: the two together were more
// than the limit, and none of the run's was applied (each one an
// OutcomeHeld). It names nobody.
type Report struct {
	Mode     Mode           `json:"mode"`
	Asked    int            `json:"asked"`
	Skipped  int            `json:"skipped"`
	Outcomes map[string]int `json:"outcomes"`
	Releases int            `json:"releases"`
	Recent   int            `json:"recent"`
	Limit    int            `json:"limit"`
	Held     bool           `json:"held"`
}

// OutcomeHeld is a release the brake did not apply.
const OutcomeHeld = "release_held"

// Job is the hourly membership check.
type Job struct {
	db      *pgxpool.Pool
	store   *addresses.Store
	core    Resolver
	now     func() time.Time
	logger  zerolog.Logger
	cfg     Config
	metrics *Metrics
}

// NewJob checks store's active addresses (db holds them and job_runs) with
// core's answers, as cfg says; now is the clock; metrics (nil: none) count
// the runs for /v1/metrics.
func NewJob(db *pgxpool.Pool, store *addresses.Store, core Resolver, now func() time.Time, logger zerolog.Logger, cfg Config, metrics *Metrics) *Job {
	return &Job{db: db, store: store, core: core, now: now, logger: logger, cfg: cfg, metrics: metrics}
}

// runName is the run's row in job_runs: a dry run's is its own, so turning
// the check on in the same hour still runs it.
func (j *Job) runName() string {
	if j.cfg.Mode == ModeDryRun {
		return JobName + ":" + string(ModeDryRun)
	}
	return JobName
}

// Run ticks every interval until ctx ends: the hour's check when it is due.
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
			j.logger.Warn().Str("event", "membership_check_failed").Str("error", err.Error()).
				Msg("the membership check did not run through; nothing core did not answer for was changed, it is tried again")
		case ran && report.Held:
			j.logger.Error().Str("event", "membership_check_held").Str("mode", string(report.Mode)).Int("asked", report.Asked).
				Int("releases", report.Releases).Int("recent", report.Recent).Int("limit", report.Limit).Interface("outcomes", report.Outcomes).
				Msg("the membership check would release more addresses than its limit in 24 hours: none was released (SKYMAIL_MEMBERSHIP_MAX_RELEASES lets a meant cleanup through)")
		case ran:
			j.logger.Info().Str("event", "membership_check").Str("mode", string(report.Mode)).Int("asked", report.Asked).
				Int("skipped", report.Skipped).Int("releases", report.Releases).Int("recent", report.Recent).Int("limit", report.Limit).
				Interface("outcomes", report.Outcomes).Msg("membership check")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick runs the hour's check when it is due and has not run yet, holding
// the check's lock; ran is false when it already ran this hour, the check
// is off or another task holds the lock. A run the brake held counts as the
// hour's run (the next hour asks again, and holds again until the limit is
// raised or core's answers change).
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
		return false, report, fmt.Errorf("membership lock: %w", err)
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, LockName).Scan(&locked); err != nil {
		return false, report, fmt.Errorf("membership lock: %w", err)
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
	report, err = j.Check(ctx, now)
	j.metrics.observe(report, err, now)
	if err != nil {
		return true, report, err
	}
	_, err = conn.Exec(ctx, `INSERT INTO job_runs (name, ran_at) VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET ran_at = EXCLUDED.ran_at`, j.runName(), now)
	return true, report, err
}

// Check asks core about every active address's owner, all of them first
// (MaxResolve at a time): when core does not answer for everyone, nothing
// changes. Then it counts the releases what core said makes (the brake):
// past the limit none is applied. A dry run stops there, having counted
// what each address would take (addresses.Predict). Otherwise each address
// takes what core said (addresses.Store.ApplyMembership), the releases
// aside when the brake held. An owner that is not a subject as Keycloak
// writes it is skipped (core would refuse the whole question).
func (j *Job) Check(ctx context.Context, now time.Time) (Report, error) {
	report := Report{Mode: j.cfg.Mode, Outcomes: map[string]int{}}
	active, err := j.store.List(ctx, addresses.Filter{States: []string{addresses.StateActive}})
	if err != nil {
		return report, err
	}
	var asked []addresses.Address
	var subs []string
	seen := map[string]bool{}
	for _, a := range active {
		if a.OwnerSub == nil {
			continue
		}
		sub := *a.OwnerSub
		if id, err := uuid.Parse(sub); err != nil || id.String() != sub || sub == addresses.ErasedOwner {
			report.Skipped++
			continue
		}
		asked = append(asked, a)
		if !seen[sub] {
			seen[sub] = true
			subs = append(subs, sub)
		}
	}
	report.Limit = j.cfg.ReleaseLimit(len(subs))
	if len(subs) == 0 {
		return report, nil
	}
	if j.core == nil {
		return report, errors.New("membership: CORE_URL is not set; core cannot be asked")
	}
	answers := make(map[string]core.Member, len(subs))
	for start := 0; start < len(subs); start += core.MaxResolve {
		batch := subs[start:min(start+core.MaxResolve, len(subs))]
		members, err := j.core.Resolve(ctx, batch)
		if err != nil {
			return report, err
		}
		if len(members) != len(batch) {
			return report, errors.New("members resolve: core did not answer about everyone asked about")
		}
		for i, m := range members {
			if m.Sub != batch[i] {
				return report, errors.New("members resolve: core answered about someone else")
			}
			answers[m.Sub] = m
		}
	}
	report.Asked = len(subs)
	for _, a := range asked {
		if Of(answers[*a.OwnerSub]).Releases() != "" {
			report.Releases++
		}
	}
	// The count and the releases are made under the release lock
	// (withReleaseLock), shared with core's events: an event's release
	// cannot slip between them.
	apply := func(ctx context.Context) error {
		if report.Releases > 0 {
			if report.Recent, err = j.releasedWithin(ctx, j.db, ReleaseWindow); err != nil {
				return err
			}
		}
		report.Held = report.Releases > 0 && report.Recent+report.Releases > report.Limit
		for _, a := range asked {
			m := Of(answers[*a.OwnerSub])
			if report.Held && m.Releases() != "" {
				report.Outcomes[OutcomeHeld]++
				continue
			}
			if j.cfg.Mode != ModeOn {
				report.Outcomes[addresses.Predict(a, m)]++
				continue
			}
			outcome, err := j.store.ApplyMembership(ctx, addresses.Owner{Address: a.Address, Sub: *a.OwnerSub}, m, now)
			if err != nil {
				return err
			}
			report.Outcomes[outcome]++
		}
		return nil
	}
	if report.Releases > 0 && j.cfg.Mode == ModeOn {
		err = j.withReleaseLock(ctx, apply)
	} else {
		err = apply(ctx)
	}
	return report, err
}

// Metrics counts the check's runs for /v1/metrics: by result, and the last
// run's time, releases and limit. Counts only, never a person. Each task
// counts its own runs (the run is one task's).
type Metrics struct {
	mu       sync.Mutex
	mode     Mode
	runs     map[string]int64
	last     time.Time
	releases int
	recent   int
	limit    int
	// held counts the releases the brake did not make, by who asked for
	// them: the check or core's events (the watch alarms on any).
	held map[string]int64
}

// NewMetrics counts for a check in mode.
func NewMetrics(mode Mode) *Metrics {
	return &Metrics{mode: mode, runs: map[string]int64{}, held: map[string]int64{}}
}

func (m *Metrics) observe(r Report, err error, at time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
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
		m.last, m.releases, m.recent, m.limit = at, r.Releases, r.Recent, r.Limit
	}
	m.held["check"] += int64(r.Outcomes[OutcomeHeld])
}

// heldByEvent counts n releases core's events asked for that the brake did
// not make.
func (m *Metrics) heldByEvent(n int) {
	if m == nil || n == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.held["event"] += int64(n)
}

// WriteTo writes the metrics in Prometheus' text format.
func (m *Metrics) WriteTo(w io.Writer) (int64, error) {
	if m == nil {
		return 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	b.WriteString("# HELP skymail_membership_releases_held_total Releases the brake of mass releases did not make, by who asked for them (check, event); the watch alarms on any.\n# TYPE skymail_membership_releases_held_total counter\n")
	for _, by := range []string{"check", "event"} {
		fmt.Fprintf(&b, "skymail_membership_releases_held_total{by=%q} %d\n", by, m.held[by])
	}
	fmt.Fprintf(&b, "# HELP skymail_membership_check_mode 1 for the hourly membership check's mode.\n# TYPE skymail_membership_check_mode gauge\nskymail_membership_check_mode{mode=%q} 1\n", string(m.mode))
	b.WriteString("# HELP skymail_membership_check_runs_total The hourly membership check's runs on this task, by result (ok, dry_run, held: more releases than the limit, none applied; failed).\n# TYPE skymail_membership_check_runs_total counter\n")
	for _, result := range []string{"ok", "dry_run", "held", "failed"} {
		fmt.Fprintf(&b, "skymail_membership_check_runs_total{result=%q} %d\n", result, m.runs[result])
	}
	if !m.last.IsZero() {
		fmt.Fprintf(&b, "# HELP skymail_membership_check_last_run_timestamp_seconds When this task's last check ran through.\n# TYPE skymail_membership_check_last_run_timestamp_seconds gauge\nskymail_membership_check_last_run_timestamp_seconds %d\n", m.last.Unix())
		fmt.Fprintf(&b, "# HELP skymail_membership_check_releases The releases the last check found (applied unless held).\n# TYPE skymail_membership_check_releases gauge\nskymail_membership_check_releases %d\n", m.releases)
		fmt.Fprintf(&b, "# HELP skymail_membership_check_recent_releases The releases SkyMail made in the 24 hours before the last check (they count against its limit).\n# TYPE skymail_membership_check_recent_releases gauge\nskymail_membership_check_recent_releases %d\n", m.recent)
		fmt.Fprintf(&b, "# HELP skymail_membership_check_release_limit The last check's brake: the most releases it applies.\n# TYPE skymail_membership_check_release_limit gauge\nskymail_membership_check_release_limit %d\n", m.limit)
	}
	n, err := io.WriteString(w, b.String())
	return int64(n), err
}

// releasedWithin is how many addresses SkyMail itself released in the
// window before now, by the database's clock (audit_log's own): those whose
// owner left the club or whose account is gone, the hourly runs' and core's
// events' together. YK's own releases and account erasures do not count.
func (j *Job) releasedWithin(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, window time.Duration) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM audit_log
		WHERE actor_sub IS NULL AND action = $1 AND at > clock_timestamp() - make_interval(secs => $2)
		  AND details->>'reason' IN ($3, $4)`,
		addresses.ActionReleased, window.Seconds(), addresses.ReleasedNotAMember, addresses.ReleasedAccountGone).Scan(&n)
	return n, err
}
