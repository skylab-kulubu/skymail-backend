package membership

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/events"
)

// One person's check, for core's member events (ADR-0100's 2026-12-04
// addendum, docs/core-events.md): an event names a person whose relations
// with the club changed; the person's active addresses take what core says
// of them now, by the hourly check's rule. The check stays as the safety
// net.

// ErrOff is a person's check while the check is off
// (SKYMAIL_MEMBERSHIP_CHECK=off): nothing is asked or changed.
var ErrOff = errors.New("membership: the check is off")

// PersonReport is what one person's check did, or in a dry run would do:
// whether the person owns an active address (Owner false: nothing to do,
// core was not asked), and how many addresses each outcome met
// (addresses.Outcome…, OutcomeHeld). It names nobody.
type PersonReport struct {
	Mode     Mode
	Owner    bool
	Outcomes map[string]int
}

// Person checks sub's active addresses with what core says of sub now, as
// the hourly check does (Check, then addresses.Store.ApplyMembershipIn; a
// dry run only counts addresses.Predict), in tx: the transaction that
// records core's event as consumed, so the record and the address changes
// commit together (ADR-0071 karar 6). The brake of mass releases holds here
// too (Microsoft Entra's accidental deletions threshold), with the check's
// window: a release that would take the releases SkyMail made in the last
// ReleaseWindow (24 hours) past the check's limit (Config.ReleaseLimit of
// the active owners) is not made (OutcomeHeld); the next check decides with
// its own brake. The count and the release are made under the release lock
// (ReleaseLockName), taken in tx: when another holds it (another event,
// the hourly check) the event fails as transient (ErrReleaseLockBusy) and is
// tried again, so two of them never both find room under the limit. An
// error is no answer from core or the database: nothing it did not answer
// for changed, and the event is tried again.
func (j *Job) Person(ctx context.Context, tx pgx.Tx, sub string, now time.Time) (PersonReport, error) {
	report := PersonReport{Mode: j.cfg.Mode, Outcomes: map[string]int{}}
	if j.cfg.Mode == ModeOff {
		return report, ErrOff
	}
	// Read through tx: the handler holds the event's connection already,
	// and a second one could wait for a pool its peers hold.
	active, err := j.store.ListIn(ctx, tx, addresses.Filter{States: []string{addresses.StateActive}})
	if err != nil {
		return report, err
	}
	var owned []addresses.Address
	owners := map[string]bool{}
	for _, a := range active {
		if a.OwnerSub == nil {
			continue
		}
		owners[*a.OwnerSub] = true
		if *a.OwnerSub == sub {
			owned = append(owned, a)
		}
	}
	if len(owned) == 0 {
		return report, nil
	}
	report.Owner = true
	m, err := Check(ctx, j.core, sub)
	if err != nil {
		return report, err
	}
	if m.Releases() != "" && j.cfg.Mode == ModeOn {
		var held bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, ReleaseLockName).Scan(&held); err != nil {
			return report, err
		}
		if !held {
			return report, ErrReleaseLockBusy
		}
	}
	limit := j.cfg.ReleaseLimit(len(owners))
	for _, a := range owned {
		if m.Releases() != "" {
			released, err := j.releasedWithin(ctx, tx, ReleaseWindow)
			if err != nil {
				return report, err
			}
			if released+1 > limit {
				report.Outcomes[OutcomeHeld]++
				// Counted once the event's transaction commits (once per
				// event, not per attempt).
				events.AfterCommit(ctx, func() { j.metrics.heldByEvent(1) })
				j.logger.Error().Str("event", "membership_event_release_held").Int("released_in_window", released).Int("limit", limit).
					Msg("a release core's event asks for would pass the check's limit: not made; the hourly check decides with its own brake")
				continue
			}
		}
		if j.cfg.Mode != ModeOn {
			report.Outcomes[addresses.Predict(a, m)]++
			continue
		}
		outcome, err := j.store.ApplyMembershipIn(ctx, tx, addresses.Owner{Address: a.Address, Sub: sub}, m, now)
		if err != nil {
			return report, err
		}
		report.Outcomes[outcome]++
	}
	return report, nil
}

// ErrReleaseLockBusy is an event whose release waits for the release lock
// another holds: transient, tried again.
var ErrReleaseLockBusy = errors.New("membership: the release lock is held (another release is being decided)")

// ReleaseLockName names the transaction advisory lock under which the
// brake's count and the releases it allows are made: whoever holds it has
// its releases committed before another counts, so two of them (two of
// core's events, an event and the hourly check) cannot both find room under
// the limit and pass it together.
const ReleaseLockName = "skymail-backend membership releases"

// releaseLockPoll is how often a waiter tries the release lock again, and
// releaseLockWait the longest it waits: then the check's run fails and is
// tried at the next tick.
const (
	releaseLockPoll = 100 * time.Millisecond
	releaseLockWait = time.Minute
)

// withReleaseLock runs fn holding ReleaseLockName, a transaction advisory
// lock held until fn's releases are committed (ApplyMembership commits each
// in its own transaction, before fn returns). A waiter tries the lock
// (pg_try_advisory_xact_lock) and waits outside the database between tries,
// so it holds no pooled connection while it waits: the holder, which needs
// a second one for its releases, is never starved by waiters. It waits at
// most releaseLockWait (and no longer than ctx).
func (j *Job) withReleaseLock(ctx context.Context, fn func(context.Context) error) error {
	deadline := time.Now().Add(releaseLockWait)
	for {
		tx, err := j.db.Begin(ctx)
		if err != nil {
			return err
		}
		var held bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, ReleaseLockName).Scan(&held); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return err
		}
		if held {
			if err := fn(ctx); err != nil {
				_ = tx.Rollback(context.WithoutCancel(ctx))
				return err
			}
			return tx.Commit(ctx)
		}
		_ = tx.Rollback(context.WithoutCancel(ctx))
		if time.Now().After(deadline) {
			return ErrReleaseLockBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(releaseLockPoll):
		}
	}
}
