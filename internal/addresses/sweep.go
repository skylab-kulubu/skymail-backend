package addresses

import (
	"context"
	"time"
)

// SweepInterval is how often EndQuarantines (and PruneNotices,
// PruneClubEmail) runs. A quarantine is 12 months: ending it within the hour
// is the nightly job's job done more often, and the update is a no-op on
// every other run. Every task may run it; the row update happens once.
const SweepInterval = time.Hour

// NoticesKept is how long a notice to a person is kept once it was sent or
// given up (and a queued one at most): long enough to see what went, no
// longer than needed (ticket 35 review).
const NoticesKept = 30 * 24 * time.Hour

// PruneNotices deletes the notices sent or given up more than NoticesKept
// before now, and any queued that long ago (it was given up after 72
// hours), and says how many.
func (s *Store) PruneNotices(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM address_notices
		WHERE coalesce(sent_at, given_up_at, created_at) < $1`, now.Add(-NoticesKept))
	return tag.RowsAffected(), err
}

// Sweep runs EndQuarantines, PruneNotices and PruneClubEmail now and every
// interval until ctx ends. report gets each run's result.
func Sweep(ctx context.Context, store *Store, interval time.Duration, now func() time.Time, report func(ended []string, err error)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		at := now()
		ended, err := store.EndQuarantines(ctx, at)
		if err == nil {
			_, err = store.PruneNotices(ctx, at)
		}
		if err == nil {
			_, err = store.PruneClubEmail(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		report(ended, err)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
