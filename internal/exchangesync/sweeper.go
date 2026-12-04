package exchangesync

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
)

// SweepInterval is how often the sweeper runs.
const SweepInterval = 5 * time.Minute

// SweepLockName names the session advisory lock a sweep holds
// (hashtextextended(SweepLockName, 0)): with several tasks, one sweeps at a
// time.
const SweepLockName = "skymail-backend exchange sweeper"

// Sweeper keeps the commands moving (auto mode): it expires the ones past
// their expires_at with no result (the worker refuses them), writes a new
// command for every address that needs Exchange work and has none on its way
// (an expired one; one switched from manual), but not after a command of the
// same operation failed for good (YK's retry), and deletes the finished
// commands older than 90 days.
type Sweeper struct {
	db    *pgxpool.Pool
	store *addresses.Store
	relay *Relay
	now   func() time.Time
	logf  func(string, ...any)

	mu       sync.Mutex
	expired  int64
	enqueued int64
	failures int64
}

// NewSweeper sweeps store's commands, waking relay after writing some.
func NewSweeper(db *pgxpool.Pool, store *addresses.Store, relay *Relay, now func() time.Time, logf func(string, ...any)) *Sweeper {
	if now == nil {
		now = time.Now
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Sweeper{db: db, store: store, relay: relay, now: now, logf: logf}
}

// Run sweeps now and every interval until ctx ends. The channel closes when
// it stops.
func (s *Sweeper) Run(ctx context.Context, interval time.Duration) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if _, err := s.Sweep(ctx); err != nil && ctx.Err() == nil {
				s.mu.Lock()
				s.failures++
				s.mu.Unlock()
				s.logf(`{"event":"exchange_sweep_failed","level":"warn","error":%q}`, err.Error())
			}
			select {
			case <-ctx.Done():
			case <-ticker.C:
			}
		}
	}()
	return done
}

// Sweep runs once, holding the sweeper's advisory lock; ran is false when
// another task holds it.
func (s *Sweeper) Sweep(ctx context.Context) (ran bool, err error) {
	conn, err := s.db.Acquire(ctx)
	if err != nil {
		return false, fmt.Errorf("exchange sweep lock: %w", err)
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, SweepLockName).Scan(&locked); err != nil {
		return false, fmt.Errorf("exchange sweep lock: %w", err)
	}
	if !locked {
		return false, nil
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, SweepLockName)
	}()
	now := s.now()
	expired, err := s.store.ExpireCommands(ctx, now)
	if err != nil {
		return true, err
	}
	enqueued, err := s.store.EnqueueMissing(ctx, now)
	s.mu.Lock()
	s.expired += expired
	s.enqueued += int64(enqueued)
	s.mu.Unlock()
	if expired > 0 || enqueued > 0 {
		s.logf(`{"event":"exchange_sweep","expired":%d,"enqueued":%d}`, expired, enqueued)
	}
	if enqueued > 0 {
		s.relay.Wake()
	}
	if err != nil {
		return true, err
	}
	_, err = s.store.CleanupCommands(ctx, now)
	return true, err
}

// Prometheus is the sweeper's counts.
func (s *Sweeper) Prometheus() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "# TYPE skymail_exchange_commands_expired_total counter\nskymail_exchange_commands_expired_total %d\n", s.expired)
	fmt.Fprintf(&b, "# TYPE skymail_exchange_commands_resent_total counter\nskymail_exchange_commands_resent_total %d\n", s.enqueued)
	fmt.Fprintf(&b, "# TYPE skymail_exchange_sweep_failures_total counter\nskymail_exchange_sweep_failures_total %d\n", s.failures)
	return b.String()
}
