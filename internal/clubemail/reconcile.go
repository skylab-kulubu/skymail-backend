package clubemail

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
)

// The nightly reconciliation's schedule: once a day, the first tick after
// RunHour (Turkey time) that finds it has not run since (the membership
// check runs every hour; a release is in the outbox already, the night's
// reconciliation sees it either way); a run that failed is tried again at
// the next tick.
const (
	// JobName is the reconciliation's row in job_runs.
	JobName = "club_email_reconcile"
	// ReconcileLockName names the session advisory lock a run holds.
	ReconcileLockName = "skymail-backend club-email reconcile"
	// RunHour is when the day's run is due, in Turkey (UTC+3 all year).
	RunHour = 5
	// TickInterval is how often a task looks whether the day's run is due.
	TickInterval = 15 * time.Minute
	// maxPages bounds Keycloak's list (500 accounts a page).
	maxPages = 1000
	// retries is how many times a request Keycloak asked to wait for (429,
	// 503) is made again within a run; maxWait bounds each wait.
	retries = 3
	maxWait = time.Minute
)

var turkey = time.FixedZone("TRT", 3*60*60)

// DueSince is when the run of the day now is in became due: RunHour of
// today in Turkey; the zero time before it.
func DueSince(now time.Time) time.Time {
	day := now.In(turkey)
	due := time.Date(day.Year(), day.Month(), day.Day(), RunHour, 0, 0, 0, turkey)
	if now.Before(due) {
		return time.Time{}
	}
	return due
}

// What a reconciliation found of one person (the audit line's
// details.kind).
const (
	// The account lacks the person's active address.
	KindMissing = "missing"
	// The account carries a Club e-mail although the person has no active
	// address.
	KindExtra = "extra"
	// The account carries another value (or several).
	KindDifferent = "different"
	// The account is right, but the outbox thought otherwise.
	KindStale = "stale"
)

// Report is what one run did, or in a dry run would do. It names nobody.
//
//   - Accounts: accounts Keycloak listed with a Club e-mail; Active: active
//     addresses; Compared: the people compared (both together, the ones
//     core is erasing aside: Erasing).
//   - Diff: people whose account differs from SkyMail (Missing, Extra,
//     Different); most are in the outbox already (the worker writes them).
//   - Changes: the people whose outbox row the run changes: a difference
//     the outbox did not know, or a belief Keycloak's list proved wrong
//     (Stale). The brake counts the differences (Changes − Stale): past
//     Limit none is applied (Held).
//   - Applied, Moved: changes applied, and left alone because SkyMail or
//     the worker changed the person since they were read.
//   - Checks: the dry run's PUT ?check=true of each address it would write,
//     by result ("ok" or the class).
type Report struct {
	Mode      Mode           `json:"mode"`
	Accounts  int            `json:"accounts"`
	Active    int            `json:"active"`
	Compared  int            `json:"compared"`
	Erasing   int            `json:"erasing"`
	Diff      int            `json:"diff"`
	Missing   int            `json:"missing"`
	Extra     int            `json:"extra"`
	Different int            `json:"different"`
	Stale     int            `json:"stale"`
	Changes   int            `json:"changes"`
	Limit     int            `json:"limit"`
	Held      bool           `json:"held"`
	Applied   int            `json:"applied"`
	Moved     int            `json:"moved"`
	Checks    map[string]int `json:"checks,omitempty"`
}

// Job is the nightly reconciliation.
type Job struct {
	db      *pgxpool.Pool
	kc      Keycloak
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
	logger  zerolog.Logger
	cfg     Config
	metrics *Metrics
}

// NewJob reconciles db's active addresses and outbox with kc's list as cfg
// says; now is the clock; metrics (nil: none) count the runs.
func NewJob(db *pgxpool.Pool, kc Keycloak, now func() time.Time, logger zerolog.Logger, cfg Config, metrics *Metrics) *Job {
	return &Job{db: db, kc: kc, now: now, sleep: sleep, logger: logger, cfg: cfg, metrics: metrics}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// runName is the run's row in job_runs: a dry run's is its own, so turning
// the sync on the same day still reconciles.
func (j *Job) runName() string {
	if j.cfg.Mode == ModeDryRun {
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
			j.logger.Warn().Str("event", "club_email_reconcile_failed").Str("error", err.Error()).
				Msg("the club e-mail reconciliation did not run through; it is tried again")
		case ran && report.Held:
			j.logger.Error().Str("event", "club_email_reconcile_held").Interface("report", report).
				Msg("the club e-mail reconciliation would change more people than its limit: none was changed (SKYMAIL_CLUB_EMAIL_MAX_CHANGES lets a meant correction through)")
		case ran:
			j.logger.Info().Str("event", "club_email_reconcile").Interface("report", report).Msg("club e-mail reconciliation")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick runs the day's reconciliation when it is due and has not run yet,
// holding its lock; ran is false when it was not due, already ran, the
// sync is off or another task holds the lock. A run the brake held counts
// as the day's run.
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
		return false, report, fmt.Errorf("club e-mail reconcile lock: %w", err)
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, ReconcileLockName).Scan(&locked); err != nil {
		return false, report, fmt.Errorf("club e-mail reconcile lock: %w", err)
	}
	if !locked {
		return false, report, nil
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, ReconcileLockName)
	}()
	var last time.Time
	err = conn.QueryRow(ctx, `SELECT ran_at FROM job_runs WHERE name = $1`, j.runName()).Scan(&last)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, report, err
	}
	if err == nil && !last.Before(due) {
		return false, report, nil
	}
	report, err = j.Reconcile(ctx, now)
	j.metrics.reconciled(report, err, now)
	if err != nil {
		return true, report, err
	}
	_, err = conn.Exec(ctx, `INSERT INTO job_runs (name, ran_at) VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET ran_at = EXCLUDED.ran_at`, j.runName(), now)
	return true, report, err
}

// outboxRow is a club_email_sync row as the run read it.
type outboxRow struct {
	want    *string
	version int64
	synced  *string
}

// change is what the run does to one person's row.
type change struct {
	sub    string
	kind   string
	active string // the active address read, "" for none
	want   *string
	synced *string
	had    bool
	before outboxRow
}

// Reconcile compares Keycloak's list with the active addresses (SkyMail is
// the source) and, when on, sets each person's outbox row to what it found:
// an extra value is wanted gone (want = null), a missing or different one
// wanted (want = the address), and what the account carries is what the
// list says (synced); the worker then writes. SkyMail's side is read first,
// then the whole list (any page Keycloak does not give fails the run,
// nothing changed). People core is erasing are left alone: their want does
// not change until the erasure. The changes are counted before any is
// applied: past the limit none is (the brake). A dry run stops there,
// having checked with PUT ?check=true each address it would write.
// Otherwise each change is applied in its own transaction, unless the
// person's address or row changed since it was read (Moved: the next run
// sees them again).
func (j *Job) Reconcile(ctx context.Context, now time.Time) (Report, error) {
	report := Report{Mode: j.cfg.Mode}
	active := map[string]string{}
	erasing := map[string]bool{}
	rows, err := j.db.Query(ctx, `SELECT owner_sub, address, owner_erasing FROM addresses
		WHERE state = 'active' AND owner_sub IS NOT NULL AND owner_sub <> $1`, addresses.ErasedOwner)
	if err != nil {
		return report, err
	}
	for rows.Next() {
		var sub, address string
		var e bool
		if err := rows.Scan(&sub, &address, &e); err != nil {
			rows.Close()
			return report, err
		}
		active[sub] = address
		erasing[sub] = e
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return report, err
	}
	outbox := map[string]outboxRow{}
	rows, err = j.db.Query(ctx, `SELECT owner_sub, want_address, want_version, synced_address FROM club_email_sync`)
	if err != nil {
		return report, err
	}
	for rows.Next() {
		var sub string
		var r outboxRow
		if err := rows.Scan(&sub, &r.want, &r.version, &r.synced); err != nil {
			rows.Close()
			return report, err
		}
		outbox[sub] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return report, err
	}
	observed, accounts, err := j.list(ctx)
	if err != nil {
		return report, err
	}
	report.Accounts, report.Active = accounts, len(active)

	people := map[string]bool{}
	for sub := range active {
		people[sub] = true
	}
	for sub := range observed {
		people[sub] = true
	}
	for sub := range outbox {
		people[sub] = true
	}
	subs := make([]string, 0, len(people))
	for sub := range people {
		subs = append(subs, sub)
	}
	slices.Sort(subs)
	var changes []change
	var toCheck []change
	for _, sub := range subs {
		if erasing[sub] {
			report.Erasing++
			continue
		}
		address := active[sub]
		values := observed[sub]
		if _, listed := observed[sub]; listed || address != "" {
			report.Compared++
		}
		kind := ""
		switch {
		case address == "" && len(values) == 0:
		case len(values) == 1 && values[0] == address:
		case len(values) == 0:
			kind = KindMissing
		case address == "":
			kind = KindExtra
		default:
			kind = KindDifferent
		}
		if kind != "" {
			report.Diff++
		}
		switch kind {
		case KindMissing:
			report.Missing++
		case KindExtra:
			report.Extra++
		case KindDifferent:
			report.Different++
		}
		c := change{sub: sub, kind: kind, active: address, want: optional(address), synced: carried(values, address)}
		c.before, c.had = outbox[sub]
		if kind != "" && address != "" {
			toCheck = append(toCheck, c)
		}
		if c.had && same(c.before.want, c.want) && same(c.before.synced, c.synced) ||
			!c.had && c.want == nil && c.synced == nil {
			continue
		}
		if c.kind == "" {
			c.kind = KindStale
			report.Stale++
		}
		changes = append(changes, c)
	}
	report.Changes = len(changes)
	report.Limit = j.cfg.ChangeLimit(report.Compared)
	// A stale belief changes nothing on an account: the brake counts the
	// differences only.
	report.Held = report.Changes-report.Stale > report.Limit
	if j.cfg.Mode != ModeOn {
		report.Checks = map[string]int{}
		for _, c := range toCheck {
			err := j.patiently(ctx, func(ctx context.Context) error { return j.kc.Put(ctx, c.sub, c.active, true) })
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			j.metrics.request(OpCheck, err)
			if err != nil {
				report.Checks[ClassOf(err)]++
			} else {
				report.Checks["ok"]++
			}
		}
		return report, nil
	}
	if report.Held {
		return report, nil
	}
	for _, c := range changes {
		applied, err := j.apply(ctx, c, now)
		if err != nil {
			return report, err
		}
		if applied {
			report.Applied++
		} else {
			report.Moved++
		}
	}
	return report, nil
}

// list is Keycloak's whole list: each account's values, lower-cased, and
// how many accounts. An account on two pages (the list did not move on) is
// no list.
func (j *Job) list(ctx context.Context) (map[string][]string, int, error) {
	observed := map[string][]string{}
	after := ""
	for range maxPages {
		var page []Entry
		err := j.patiently(ctx, func(ctx context.Context) error {
			var err error
			page, err = j.kc.List(ctx, after, MaxPage)
			return err
		})
		j.metrics.request(OpList, err)
		if err != nil {
			return nil, 0, err
		}
		if len(page) == 0 {
			return observed, len(observed), nil
		}
		pageValues := map[string][]string{}
		for _, e := range page {
			pageValues[e.Sub] = append(pageValues[e.Sub], addresses.Normalize(e.Address))
		}
		for sub, values := range pageValues {
			if _, seen := observed[sub]; seen {
				return nil, 0, errors.New("club e-mail: Keycloak's list gave an account again on a later page")
			}
			slices.Sort(values)
			observed[sub] = slices.Compact(values)
		}
		after = page[len(page)-1].Sub
	}
	return nil, 0, fmt.Errorf("club e-mail: Keycloak's list is longer than %d pages", maxPages)
}

// patiently makes call, and again (at most retries times) while Keycloak
// asks to wait (429 rate_limited, 503 ownership_unavailable), as long as
// it asks, at most maxWait.
func (j *Job) patiently(ctx context.Context, call func(context.Context) error) error {
	for attempt := 0; ; attempt++ {
		callCtx, cancel := context.WithTimeout(ctx, requestTimeout)
		err := call(callCtx)
		cancel()
		var e *Error
		if err == nil || attempt == retries || !errors.As(err, &e) ||
			(e.Class != CodeRateLimited && e.Class != CodeOwnershipUnavailable) {
			return err
		}
		wait := min(max(e.RetryAfter, time.Second), maxWait)
		if err := j.sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// apply sets c's row, in one transaction with its audit line, unless the
// person's active address or row changed since the run read them (false).
func (j *Job) apply(ctx context.Context, c change, now time.Time) (bool, error) {
	applied := false
	err := pgx.BeginFunc(ctx, j.db, func(tx pgx.Tx) error {
		var cur outboxRow
		var erased bool
		err := tx.QueryRow(ctx, `SELECT want_address, want_version, synced_address, owner_erased
			FROM club_email_sync WHERE owner_sub = $1 FOR UPDATE`, c.sub).Scan(&cur.want, &cur.version, &cur.synced, &erased)
		has := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if has != c.had || has && (!same(cur.want, c.before.want) || cur.version != c.before.version || !same(cur.synced, c.before.synced)) {
			return nil
		}
		var address string
		var isErasing bool
		err = tx.QueryRow(ctx, `SELECT address, owner_erasing FROM addresses WHERE owner_sub = $1 AND state = 'active'`,
			c.sub).Scan(&address, &isErasing)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if address != c.active || isErasing {
			return nil
		}
		if has {
			_, err = tx.Exec(ctx, `
				UPDATE club_email_sync SET
					want_version = want_version + CASE WHEN want_address IS DISTINCT FROM $2 THEN 1 ELSE 0 END,
					want_address = $2,
					synced_version = CASE WHEN synced_address IS DISTINCT FROM $3 THEN 0 ELSE synced_version END,
					synced_address = $3,
					attempts = 0, last_error_class = NULL, next_attempt_at = $4, updated_at = $4
				WHERE owner_sub = $1`, c.sub, c.want, c.synced, now)
		} else {
			var tag interface{ RowsAffected() int64 }
			tag, err = tx.Exec(ctx, `
				INSERT INTO club_email_sync (owner_sub, want_address, want_version, synced_address, next_attempt_at, updated_at)
				VALUES ($1, $2, CASE WHEN $2::text IS NULL THEN 0 ELSE 1 END, $3, $4, $4)
				ON CONFLICT (owner_sub) DO NOTHING`, c.sub, c.want, c.synced, now)
			if err == nil && tag.RowsAffected() == 0 {
				// A transition wrote the person's row meanwhile.
				return nil
			}
		}
		if err != nil {
			return err
		}
		// A row left with nothing wanted or synced goes at the worker's
		// next pass (or the hourly sweep).
		applied = true
		return audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionReconciled, Target: target(c.sub, erased),
			Details: map[string]any{"kind": c.kind}})
	})
	return applied, err
}

// optional is address, nil for "".
func optional(address string) *string {
	if address == "" {
		return nil
	}
	return &address
}

// carried is what the outbox records the account as carrying, given its
// values in Keycloak's list and the active address: its one value; none
// when it carries several and an address is wanted (the write leaves only
// that one); the first when it carries several and none is wanted (the
// conditional deletion takes that one off and leaves the others, 204; the
// next night finds them and deletes the next).
func carried(values []string, address string) *string {
	switch {
	case len(values) == 0:
		return nil
	case len(values) == 1:
		return &values[0]
	case address != "":
		return nil
	default:
		return &values[0]
	}
}

func same(a, b *string) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}
