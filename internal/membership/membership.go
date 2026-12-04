// Package membership asks core who the owners of club addresses are (core
// docs/club-members.md): whether a person may be given an address, and
// every night whether the owners of active addresses still are Members
// (ticket 35; the club e-mail design, ADR-0100's 2026-12-03 addendum).
package membership

import (
	"context"
	"errors"
	"fmt"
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

// The nightly check's schedule: it runs once a day, the first tick after
// RunHour (Turkey time) that finds it has not run since; a run core does
// not answer is tried again at the next tick.
const (
	// JobName is the check's row in job_runs.
	JobName = "membership"
	// LockName names the session advisory lock a run holds: with several
	// tasks, one runs.
	LockName = "skymail-backend membership"
	// RunHour is when the day's run is due, in Turkey (UTC+3 all year).
	RunHour = 4
	// TickInterval is how often a task looks whether the day's run is due.
	TickInterval = 15 * time.Minute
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

// Report is what one run did: how many owners core was asked about and how
// many addresses each outcome (addresses.Outcome…) met. It names nobody.
type Report struct {
	Asked    int            `json:"asked"`
	Skipped  int            `json:"skipped"`
	Outcomes map[string]int `json:"outcomes"`
}

// Job is the nightly membership check.
type Job struct {
	db     *pgxpool.Pool
	store  *addresses.Store
	core   Resolver
	now    func() time.Time
	logger zerolog.Logger
}

// NewJob checks store's active addresses (db holds them and job_runs) with
// core's answers; now is the clock.
func NewJob(db *pgxpool.Pool, store *addresses.Store, core Resolver, now func() time.Time, logger zerolog.Logger) *Job {
	return &Job{db: db, store: store, core: core, now: now, logger: logger}
}

// Run ticks every interval until ctx ends: the day's check when it is due.
func (j *Job) Run(ctx context.Context, interval time.Duration) {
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
				Msg("the nightly membership check did not run through; nothing core did not answer for was changed, it is tried again")
		case ran:
			j.logger.Info().Str("event", "membership_check").Int("asked", report.Asked).Int("skipped", report.Skipped).
				Interface("outcomes", report.Outcomes).Msg("nightly membership check")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Tick runs the day's check when it is due and has not run yet, holding
// the check's lock; ran is false when it was not due, already ran or
// another task holds the lock.
func (j *Job) Tick(ctx context.Context) (ran bool, report Report, err error) {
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
	err = conn.QueryRow(ctx, `SELECT ran_at FROM job_runs WHERE name = $1`, JobName).Scan(&last)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, report, err
	}
	if err == nil && !last.Before(due) {
		return false, report, nil
	}
	report, err = j.Check(ctx, now)
	if err != nil {
		return true, report, err
	}
	_, err = conn.Exec(ctx, `INSERT INTO job_runs (name, ran_at) VALUES ($1, $2)
		ON CONFLICT (name) DO UPDATE SET ran_at = EXCLUDED.ran_at`, JobName, now)
	return true, report, err
}

// Check asks core about every active address's owner, all of them first
// (MaxResolve at a time): when core does not answer for everyone, nothing
// changes. Then each address takes what core said
// (addresses.Store.ApplyMembership). An owner that is not a subject as
// Keycloak writes it is skipped (core would refuse the whole question).
func (j *Job) Check(ctx context.Context, now time.Time) (Report, error) {
	report := Report{Outcomes: map[string]int{}}
	owners, err := j.store.ActiveOwners(ctx)
	if err != nil {
		return report, err
	}
	var asked []addresses.Owner
	var subs []string
	seen := map[string]bool{}
	for _, o := range owners {
		if id, err := uuid.Parse(o.Sub); err != nil || id.String() != o.Sub || o.Sub == addresses.ErasedOwner {
			report.Skipped++
			continue
		}
		asked = append(asked, o)
		if !seen[o.Sub] {
			seen[o.Sub] = true
			subs = append(subs, o.Sub)
		}
	}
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
	for _, o := range asked {
		outcome, err := j.store.ApplyMembership(ctx, o, Of(answers[o.Sub]), now)
		if err != nil {
			return report, err
		}
		report.Outcomes[outcome]++
	}
	return report, nil
}
