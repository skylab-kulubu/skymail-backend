package mailnotify

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SetSettle lets a test see mail the moment it is indexed.
func SetSettle(j *Job, d time.Duration) { j.settle = d }

// LockPerson is lockPerson's answer for sub, in its own transaction:
// whether the job would write for them and their choice under the lock.
func LockPerson(ctx context.Context, db *pgxpool.Pool, sub string) (mode string, ok bool, err error) {
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		s, found, err := lockPerson(ctx, tx, sub)
		mode, ok = s.mode, found
		return err
	})
	return mode, ok, err
}
