package membership

import (
	"context"
	"errors"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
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
// the hourly check does (Check, then addresses.Store.ApplyMembership; a dry
// run only counts addresses.Predict). The brake of mass releases holds here
// too (Microsoft Entra's accidental deletions threshold), with the check's
// window: a release that would take the releases SkyMail made in the last
// ReleaseWindow (24 hours) past the check's limit (Config.ReleaseLimit of
// the active owners) is not made (OutcomeHeld); the next check decides with
// its own brake. The count and the release are made under the release lock
// (withReleaseLock), so two events, or an event and the check, never both
// find room under the limit. An error is no answer from core or the
// database: nothing it did not answer for changed, and the event is tried
// again.
func (j *Job) Person(ctx context.Context, sub string, now time.Time) (PersonReport, error) {
	report := PersonReport{Mode: j.cfg.Mode, Outcomes: map[string]int{}}
	if j.cfg.Mode == ModeOff {
		return report, ErrOff
	}
	active, err := j.store.List(ctx, addresses.Filter{States: []string{addresses.StateActive}})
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
	limit := j.cfg.ReleaseLimit(len(owners))
	apply := func(ctx context.Context) error {
		for _, a := range owned {
			if m.Releases() != "" {
				released, err := j.releasedWithin(ctx, ReleaseWindow)
				if err != nil {
					return err
				}
				if released+1 > limit {
					report.Outcomes[OutcomeHeld]++
					j.logger.Error().Str("event", "membership_event_release_held").Int("released_in_window", released).Int("limit", limit).
						Msg("a release core's event asks for would pass the check's limit: not made; the hourly check decides with its own brake")
					continue
				}
			}
			if j.cfg.Mode != ModeOn {
				report.Outcomes[addresses.Predict(a, m)]++
				continue
			}
			outcome, err := j.store.ApplyMembership(ctx, addresses.Owner{Address: a.Address, Sub: sub}, m, now)
			if err != nil {
				return err
			}
			report.Outcomes[outcome]++
		}
		return nil
	}
	if m.Releases() != "" && j.cfg.Mode == ModeOn {
		err = j.withReleaseLock(ctx, apply)
	} else {
		err = apply(ctx)
	}
	if err != nil {
		return report, err
	}
	return report, nil
}

// ReleaseLockName names the transaction advisory lock under which the
// brake's count and the releases it allows are made: whoever holds it has
// its releases committed before another counts, so two of them (two of
// core's events, an event and the hourly check) cannot both find room under
// the limit and pass it together.
const ReleaseLockName = "skymail-backend membership releases"

// releaseLockPoll is how often a waiter tries the release lock again.
const releaseLockPoll = 100 * time.Millisecond

// withReleaseLock runs fn holding ReleaseLockName, a transaction advisory
// lock held until fn's releases are committed (ApplyMembership commits each
// in its own transaction, before fn returns). A waiter tries the lock
// (pg_try_advisory_xact_lock) and waits outside the database between tries,
// so it holds no pooled connection while it waits: the holder, which needs
// a second one for its releases, is never starved by waiters. It waits
// until ctx ends.
func (j *Job) withReleaseLock(ctx context.Context, fn func(context.Context) error) error {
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
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(releaseLockPoll):
		}
	}
}
