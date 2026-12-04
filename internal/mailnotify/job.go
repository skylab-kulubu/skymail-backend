package mailnotify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/notices"
)

// The job's pace. One task runs it at a time (LockName): the instant
// notices every tick, the day's digests on the first tick after DigestHour
// that finds they have not run since (job_runs, as the membership check).
const (
	// JobName is the digests' row in job_runs.
	JobName = "mail-digest"
	// LockName names the session advisory lock a tick holds.
	LockName = "skymail-backend mail notices"
	// DigestHour is when the day's digests are due, in Istanbul (UTC+3 all
	// year).
	DigestHour = 8
	// TickInterval is how often a task looks for new mail and whether the
	// digests are due.
	TickInterval = time.Minute
	// InstantGap is the least time between two instant notices to a person.
	InstantGap = 10 * time.Minute
	// Settle: mail the database stamped (access.created_at) less than this
	// long ago is left to the next look, so a reader's transaction that
	// commits a little after its stamp is not passed over.
	Settle = 2 * time.Minute
	// latestItems is the most conversations a notice names.
	latestItems = 5
)

var istanbul = time.FixedZone("TRT", 3*60*60)

// DueSince is when the digests of the day now is in became due: DigestHour
// of today in Istanbul; the zero time before it.
func DueSince(now time.Time) time.Time {
	day := now.In(istanbul)
	due := time.Date(day.Year(), day.Month(), day.Day(), DigestHour, 0, 0, 0, istanbul)
	if now.Before(due) {
		return time.Time{}
	}
	return due
}

// Mode is SKYMAIL_MAIL_NOTICES: on (the default) or off (nothing is
// queued; the preferences are kept all the same).
type Mode string

const (
	ModeJobOff Mode = "off"
	ModeJobOn  Mode = "on"
)

// DefaultAppURL is SkyMail's address in production; the notices link to it.
const DefaultAppURL = "https://mail.yildizskylab.com"

// Config is the job's settings.
type Config struct {
	Mode Mode
	// AppURL is SkyMail's address (SKYMAIL_APP_URL), without a trailing
	// slash: the notices' links.
	AppURL string
}

// ConfigFromEnv reads SKYMAIL_MAIL_NOTICES (on or off; default on) and
// SKYMAIL_APP_URL (an http(s) address; default DefaultAppURL); anything else
// stops startup.
func ConfigFromEnv(value func(string) string) (Config, error) {
	cfg := Config{Mode: ModeJobOn, AppURL: DefaultAppURL}
	switch raw := Mode(strings.TrimSpace(value("SKYMAIL_MAIL_NOTICES"))); raw {
	case "":
	case ModeJobOff, ModeJobOn:
		cfg.Mode = raw
	default:
		return cfg, fmt.Errorf("SKYMAIL_MAIL_NOTICES is on or off, not %q", string(raw))
	}
	if raw := strings.TrimRight(strings.TrimSpace(value("SKYMAIL_APP_URL")), "/"); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return cfg, errors.New("SKYMAIL_APP_URL is not an http(s) address")
		}
		cfg.AppURL = raw
	}
	return cfg, nil
}

// Report is what one tick queued; it names nobody.
type Report struct {
	// Instant: instant notices queued.
	Instant int
	// Digests ran: the day's digests were due and ran in this tick.
	Digests bool
	// People: the people with an active address the digests looked at;
	// Digest: digests queued; Team: team digests queued.
	People, Digest, Team int
}

// Job queues the new mail notices.
type Job struct {
	db     *pgxpool.Pool
	mail   *mail.Store
	now    func() time.Time
	logger zerolog.Logger
	cfg    Config
	settle time.Duration
}

// NewJob reads db's mail through store and queues into db; now is the clock.
func NewJob(db *pgxpool.Pool, store *mail.Store, now func() time.Time, logger zerolog.Logger, cfg Config) *Job {
	return &Job{db: db, mail: store, now: now, logger: logger, cfg: cfg, settle: Settle}
}

// GiveUpQueued gives up every unsent new mail notice in db (the address
// notices stay), keeping none of their variables, and says how many: what
// SKYMAIL_MAIL_NOTICES=off does at startup, so turning it off stops what is
// queued too, and an image from before ticket 19 finds no notice it cannot
// read.
func GiveUpQueued(ctx context.Context, db *pgxpool.Pool, now time.Time) (int64, error) {
	tag, err := db.Exec(ctx, `
		UPDATE address_notices SET given_up_at = $1, last_error = 'notices_off', variables = NULL
		WHERE kind = ANY($2) AND sent_at IS NULL AND given_up_at IS NULL`, now, mailKinds)
	return tag.RowsAffected(), err
}

// mailKinds are the new mail notices' kinds.
var mailKinds = []string{notices.KindDigest, notices.KindNew, notices.KindTeamDigest}

// Run ticks every interval until ctx ends. Off, it gives up the queued new
// mail notices once (GiveUpQueued) and stops.
func (j *Job) Run(ctx context.Context, interval time.Duration) {
	if j.cfg.Mode == ModeJobOff {
		n, err := GiveUpQueued(ctx, j.db, j.now())
		if err != nil {
			j.logger.Warn().Str("event", "mail_notices_off_failed").Str("error", err.Error()).
				Msg("SKYMAIL_MAIL_NOTICES=off: the queued new mail notices could not be given up")
		} else {
			j.logger.Info().Str("event", "mail_notices_off").Int64("given_up", n).
				Msg("SKYMAIL_MAIL_NOTICES=off: nothing is queued; the queued new mail notices were given up")
		}
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		report, err := j.Tick(ctx)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil:
			j.logger.Warn().Str("event", "mail_notices_failed").Str("error", err.Error()).
				Msg("new mail notices could not be queued; tried again at the next tick")
		case report.Digests || report.Instant > 0:
			j.logger.Info().Str("event", "mail_notices").Int("instant", report.Instant).Bool("digests", report.Digests).
				Int("people", report.People).Int("digest", report.Digest).Int("team", report.Team).Msg("new mail notices queued")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick, holding the job's lock, queues the instant notices due and, when
// they are due and have not run today, the day's digests. Another task
// holding the lock: nothing.
func (j *Job) Tick(ctx context.Context) (Report, error) {
	var report Report
	if j.cfg.Mode == ModeJobOff {
		return report, nil
	}
	conn, err := j.db.Acquire(ctx)
	if err != nil {
		return report, fmt.Errorf("mail notices lock: %w", err)
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, LockName).Scan(&locked); err != nil {
		return report, fmt.Errorf("mail notices lock: %w", err)
	}
	if !locked {
		return report, nil
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, LockName)
	}()
	now := j.now()
	var through time.Time
	if err := conn.QueryRow(ctx, `SELECT now() - make_interval(secs => $1)`, j.settle.Seconds()).Scan(&through); err != nil {
		return report, err
	}
	if report.Instant, err = j.instant(ctx, now, through); err != nil {
		return report, err
	}
	due := DueSince(now)
	if due.IsZero() {
		return report, nil
	}
	var last time.Time
	err = conn.QueryRow(ctx, `SELECT ran_at FROM job_runs WHERE name = $1`, JobName).Scan(&last)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return report, err
	}
	if err == nil && !last.Before(due) {
		return report, nil
	}
	if err := j.digests(ctx, now, through, &report); err != nil {
		return report, err
	}
	report.Digests = true
	_, err = conn.Exec(ctx, `INSERT INTO job_runs (name, ran_at) VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET ran_at = EXCLUDED.ran_at`, JobName, now)
	return report, err
}

// day is the Istanbul date of t, as a notice's key names it.
func day(t time.Time) string { return t.In(istanbul).Format("2006-01-02") }

// settings is a person's row of notification_settings as it stands under
// their lock.
type settings struct {
	mode        string
	since       *time.Time
	lastInstant *time.Time
}

// lockPerson, in tx, holds sub's active address (FOR SHARE: the account
// erasure and a release wait) and their notification_settings row (made
// with the default when there is none; a change of choice waits), and
// answers the row as it is now. ok is false when sub has no active address
// any more (released, erased, being erased since the job listed them): then
// nothing is written for them.
func lockPerson(ctx context.Context, tx pgx.Tx, sub string) (settings, bool, error) {
	var out settings
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM addresses WHERE owner_sub = $1 AND state = 'active' AND NOT owner_erasing FOR SHARE`, sub).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO notification_settings (owner_sub) VALUES ($1)
		ON CONFLICT (owner_sub) DO UPDATE SET owner_sub = EXCLUDED.owner_sub
		RETURNING mode, notified_through, last_instant_at`, sub).Scan(&out.mode, &out.since, &out.lastInstant)
	return out, err == nil, err
}

// instant queues a notice to each person who chose instant, whose last one
// is at least InstantGap old and whose Inbox got unread mail since their
// last notice (up to through). Each person is read again under their lock:
// a choice changed since the list was read wins.
func (j *Job) instant(ctx context.Context, now, through time.Time) (int, error) {
	rows, err := j.db.Query(ctx, `
		SELECT s.owner_sub
		FROM notification_settings s
		JOIN addresses a ON a.owner_sub = s.owner_sub AND a.state = 'active' AND NOT a.owner_erasing
		WHERE s.mode = 'instant' AND s.owner_sub <> $3
			AND (s.last_instant_at IS NULL OR s.last_instant_at <= $1)
			AND EXISTS (SELECT 1 FROM access x WHERE x.view = 'person:' || s.owner_sub
				AND (s.notified_through IS NULL OR x.created_at > s.notified_through) AND x.created_at <= $2)`,
		now.Add(-InstantGap), through, addresses.ErasedOwner)
	if err != nil {
		return 0, err
	}
	people, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	queued := 0
	for _, sub := range people {
		err := pgx.BeginFunc(ctx, j.db, func(tx pgx.Tx) error {
			s, ok, err := lockPerson(ctx, tx, sub)
			if err != nil || !ok || s.mode != ModeInstant || (s.lastInstant != nil && s.lastInstant.After(now.Add(-InstantGap))) {
				return err
			}
			u, err := mail.UnreadIn(ctx, tx, sub, s.since, through, latestItems)
			if err != nil {
				return err
			}
			if u.New == 0 {
				// Only mail already read came in: nothing to tell.
				_, err := tx.Exec(ctx, `UPDATE notification_settings SET notified_through = greatest(notified_through, $2) WHERE owner_sub = $1`,
					sub, through)
				return err
			}
			key := "skymail:new:" + sub + ":" + strconv.FormatInt(through.UnixMicro(), 10)
			if err := queue(ctx, tx, notices.KindNew, key, sub, j.personal(u), now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE notification_settings SET notified_through = greatest(notified_through, $2), last_instant_at = $3
				WHERE owner_sub = $1`, sub, through, now); err != nil {
				return err
			}
			queued++
			return nil
		})
		if err != nil {
			return queued, err
		}
	}
	return queued, nil
}

// digests queues the day's digest to each person on daily whose Inbox got
// unread mail since their last notice, and YK's team digest to each YK
// member not off when info@ / Sahipsiz has open conversations or open
// "bırakılsın mı?" questions. Each person is read again under their lock: a
// choice changed since the list was read wins, and a person whose address
// went meanwhile gets nothing.
func (j *Job) digests(ctx context.Context, now, through time.Time, report *Report) error {
	rows, err := j.db.Query(ctx, `
		SELECT a.owner_sub, coalesce(a.in_yk, false)
		FROM addresses a
		WHERE a.state = 'active' AND a.owner_sub IS NOT NULL AND a.owner_sub <> $1 AND NOT a.owner_erasing
		ORDER BY a.owner_sub`, addresses.ErasedOwner)
	if err != nil {
		return err
	}
	type person struct {
		sub string
		yk  bool
	}
	people, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (person, error) {
		var p person
		err := row.Scan(&p.sub, &p.yk)
		return p, err
	})
	if err != nil {
		return err
	}
	report.People = len(people)
	date := day(now)
	for _, p := range people {
		err := pgx.BeginFunc(ctx, j.db, func(tx pgx.Tx) error {
			s, ok, err := lockPerson(ctx, tx, p.sub)
			if err != nil || !ok || s.mode != ModeDaily {
				return err
			}
			u, err := mail.UnreadIn(ctx, tx, p.sub, s.since, through, latestItems)
			if err != nil {
				return err
			}
			if u.New > 0 {
				if err := queue(ctx, tx, notices.KindDigest, "skymail:digest:"+p.sub+":"+date, p.sub, j.personal(u), now); err != nil {
					return err
				}
				report.Digest++
			}
			_, err = tx.Exec(ctx, `UPDATE notification_settings SET notified_through = greatest(notified_through, $2) WHERE owner_sub = $1`,
				p.sub, through)
			return err
		})
		if err != nil {
			return err
		}
	}

	open, err := j.mail.TeamOpen(ctx)
	if err != nil {
		return err
	}
	var questions int
	if err := j.db.QueryRow(ctx, `SELECT count(*) FROM release_questions WHERE answered_at IS NULL`).Scan(&questions); err != nil {
		return err
	}
	if open == 0 && questions == 0 {
		return nil
	}
	variables := map[string]any{
		"OpenCount":     open,
		"QuestionCount": questions,
		"TeamUrl":       j.cfg.AppURL + "/team",
		"QuestionsUrl":  j.cfg.AppURL + "/addresses",
	}
	for _, p := range people {
		if !p.yk {
			continue
		}
		err := pgx.BeginFunc(ctx, j.db, func(tx pgx.Tx) error {
			s, ok, err := lockPerson(ctx, tx, p.sub)
			if err != nil || !ok || s.mode == ModeOff {
				return err
			}
			if err := queue(ctx, tx, notices.KindTeamDigest, "skymail:team-digest:"+p.sub+":"+date, p.sub, variables, now); err != nil {
				return err
			}
			report.Team++
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// personal is a person's notice's variables.
func (j *Job) personal(u mail.Unread) map[string]any {
	return map[string]any{
		"UnreadCount": u.Conversations,
		"NewCount":    u.New,
		"Items":       u.Latest,
		"MailUrl":     j.cfg.AppURL,
	}
}

// queue puts a notice of kind for owner into the notices' queue under key
// (once: a key queued before stays as it is), giving up the owner's unsent
// notice of the same kind: the new one tells more.
func queue(ctx context.Context, tx pgx.Tx, kind, key, owner string, variables map[string]any, now time.Time) error {
	raw, err := json.Marshal(variables)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE address_notices SET given_up_at = $4, last_error = 'superseded', variables = NULL
		WHERE owner_sub = $1 AND kind = $2 AND idempotency_key <> $3 AND sent_at IS NULL AND given_up_at IS NULL`,
		owner, kind, key, now); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO address_notices (idempotency_key, kind, owner_sub, variables, created_at, next_attempt_at)
		VALUES ($1, $2, $3, $4, $5, $5)
		ON CONFLICT (idempotency_key) DO NOTHING`,
		key, kind, owner, raw, now)
	return err
}
