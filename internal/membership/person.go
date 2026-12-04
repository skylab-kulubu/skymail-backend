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

// eventReleaseWindow is the window of the event path's brake: the releases
// SkyMail itself made in it count against the check's limit.
const eventReleaseWindow = time.Hour

// Person checks sub's active addresses with what core says of sub now, as
// the hourly check does (Check, then addresses.Store.ApplyMembership; a dry
// run only counts addresses.Predict). The brake of mass releases holds here
// too (Microsoft Entra's accidental deletions threshold): a release that
// would take the releases SkyMail made in the last hour past the check's
// limit (Config.ReleaseLimit of the active owners) is not made
// (OutcomeHeld); the next check decides with its own brake. An error is no
// answer from core or the database: nothing it did not answer for changed,
// and the event is tried again.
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
	for _, a := range owned {
		if m.Releases() != "" {
			released, err := j.recentReleases(ctx)
			if err != nil {
				return report, err
			}
			if released+1 > limit {
				report.Outcomes[OutcomeHeld]++
				j.logger.Error().Str("event", "membership_event_release_held").Int("released_last_hour", released).Int("limit", limit).
					Msg("a release core's event asks for would pass the hourly limit: not made; the hourly check decides with its own brake")
				continue
			}
		}
		if j.cfg.Mode != ModeOn {
			report.Outcomes[addresses.Predict(a, m)]++
			continue
		}
		outcome, err := j.store.ApplyMembership(ctx, addresses.Owner{Address: a.Address, Sub: sub}, m, now)
		if err != nil {
			return report, err
		}
		report.Outcomes[outcome]++
	}
	return report, nil
}

// recentReleases is how many addresses SkyMail itself released, because
// the owner left the club or the account is gone, in the last window by the
// database's clock (audit_log's own): the hourly check's and the events'
// together.
func (j *Job) recentReleases(ctx context.Context) (int, error) {
	var n int
	err := j.db.QueryRow(ctx, `SELECT count(*) FROM audit_log
		WHERE actor_sub IS NULL AND action = $1 AND at > clock_timestamp() - make_interval(secs => $2)
		  AND details->>'reason' IN ($3, $4)`,
		addresses.ActionReleased, eventReleaseWindow.Seconds(), addresses.ReleasedNotAMember, addresses.ReleasedAccountGone).Scan(&n)
	return n, err
}
