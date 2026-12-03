package addresses

import (
	"context"
	"time"
)

// SweepInterval is how often EndQuarantines runs. A quarantine is 12 months:
// ending it within the hour is the nightly job's job done more often, and the
// update is a no-op on every other run. Every task may run it; the row
// update happens once.
const SweepInterval = time.Hour

// Sweep runs EndQuarantines now and every interval until ctx ends. report
// gets each run's result.
func Sweep(ctx context.Context, store *Store, interval time.Duration, now func() time.Time, report func(ended []string, err error)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		ended, err := store.EndQuarantines(ctx, now())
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
