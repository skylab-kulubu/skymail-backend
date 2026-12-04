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

// Keycloak is the sky-club-email API (Client).
type Keycloak interface {
	Put(ctx context.Context, sub, address string, check bool) error
	Delete(ctx context.Context, sub, address string) error
	List(ctx context.Context, after string, max int) ([]Entry, error)
}

// The audit log's actions of the sync; the target is the person's subject
// (ErasedOwner once their account was erased), never the address.
const (
	// Keycloak took a write of the person's Club e-mail.
	ActionWritten = "club_email.written"
	// Keycloak took the deletion of the person's Club e-mail.
	ActionDeleted = "club_email.deleted"
	// The nightly reconciliation changed what SkyMail wants on the account
	// or knows is on it (details.kind: missing, extra, different, stale).
	ActionReconciled = "club_email.reconciled"
)

// The worker's pace.
const (
	// Interval is how often due rows are looked for.
	Interval = 30 * time.Second
	// SyncLockName names the session advisory lock a pass holds: with
	// several tasks, one writes at a time (Keycloak's budget is the
	// client's, 600 a minute); an account erasure deletes a row only while
	// no pass holds it.
	SyncLockName = addresses.ClubEmailSyncLock
	// batch is the most rows one pass writes (100 a minute at most).
	batch = 50
	// firstBackoff doubles after each failure, up to maxBackoff (1 minute
	// to 1 hour); a longer Retry-After of Keycloak's is kept up to
	// maxBackoff.
	firstBackoff = time.Minute
	maxBackoff   = time.Hour
	// rateLimitWait is the wait after a 429 without a Retry-After.
	rateLimitWait = time.Minute
	// StuckAfter: a row pending longer is the alarm.
	StuckAfter = time.Hour
)

// Transient says whether a failure of class passes by itself (Keycloak or
// the network down, the ownership lock busy, the token): a warning. The
// others need a person (the address on another account, the permission not
// given): an error line, the alarm.
func Transient(class string) bool {
	switch class {
	case ClassNetwork, ClassTimeout, ClassServer, ClassToken, CodeOwnershipUnavailable, CodeInvalidToken, CodeRateLimited, "internal_error":
		return true
	}
	return false
}

// Worker writes what the outbox wants to Keycloak (SKYMAIL_CLUB_EMAIL_SYNC=on).
type Worker struct {
	db      *pgxpool.Pool
	kc      Keycloak
	now     func() time.Time
	logger  zerolog.Logger
	metrics *Metrics
	// stuckSaid is when this task last wrote the stuck alarm.
	stuckSaid time.Time
}

// NewWorker writes db's outbox to kc; now is the clock; metrics (nil: none)
// count the requests.
func NewWorker(db *pgxpool.Pool, kc Keycloak, now func() time.Time, logger zerolog.Logger, metrics *Metrics) *Worker {
	return &Worker{db: db, kc: kc, now: now, logger: logger, metrics: metrics}
}

// Run writes the due rows now and every interval until ctx ends.
func (w *Worker) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		result, err := w.Process(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			w.logger.Error().Str("event", "club_email_sync_failed").Str("error", err.Error()).
				Msg("the club e-mail sync could not read or write its outbox")
		} else if result.Written+result.Deleted+result.Failed > 0 || result.RateLimited {
			w.logger.Info().Str("event", "club_email_sync").Int("written", result.Written).Int("deleted", result.Deleted).
				Int("failed", result.Failed).Bool("rate_limited", result.RateLimited).Msg("club e-mail sync")
		}
		w.alarm(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Result counts what one pass did; it names nobody. RateLimited: Keycloak
// answered 429 and the pass stopped there.
type Result struct {
	Written, Deleted, Failed int
	RateLimited              bool
}

type due struct {
	sub     string
	want    *string
	version int64
	synced  *string
	attempt int
	erased  bool
}

// Process writes the rows due now (want ≠ synced), at most batch, holding
// the sync's lock (another task's pass: nothing): a wanted address is
// written (PUT), a let-go one deleted when it is still the account's
// (DELETE ?address=synced). A success records what the account carries
// now, and its audit line; a row nothing is wanted or synced for goes. A
// failure keeps its class and is tried again later (1 minute doubling to 1
// hour, or Keycloak's Retry-After); a 429, or a failure that passes by
// itself (Transient: Keycloak or the way to it down), stops the pass.
func (w *Worker) Process(ctx context.Context) (Result, error) {
	var result Result
	conn, err := w.db.Acquire(ctx)
	if err != nil {
		return result, fmt.Errorf("club e-mail sync lock: %w", err)
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, SyncLockName).Scan(&locked); err != nil {
		return result, fmt.Errorf("club e-mail sync lock: %w", err)
	}
	if !locked {
		return result, nil
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, SyncLockName)
	}()
	now := w.now()
	// Rows with nothing wanted and nothing synced go: an erased person's
	// left by the erasure while a pass was on its way.
	if _, err := conn.Exec(ctx, `DELETE FROM club_email_sync WHERE want_address IS NULL AND synced_address IS NULL`); err != nil {
		return result, err
	}
	// Rows a transition is changing right now are skipped: they are due
	// again with their new want when it commits.
	var rows []due
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		r, err := tx.Query(ctx, `
			SELECT owner_sub, want_address, want_version, synced_address, attempts, owner_erased
			FROM club_email_sync
			WHERE want_address IS DISTINCT FROM synced_address AND next_attempt_at <= $1
			ORDER BY next_attempt_at, owner_sub
			LIMIT $2
			FOR UPDATE SKIP LOCKED`, now, batch)
		if err != nil {
			return err
		}
		rows, err = pgx.CollectRows(r, func(row pgx.CollectableRow) (due, error) {
			var d due
			err := row.Scan(&d.sub, &d.want, &d.version, &d.synced, &d.attempt, &d.erased)
			return d, err
		})
		return err
	})
	if err != nil {
		return result, err
	}
	for i, d := range rows {
		op := OpPut
		callCtx, cancel := context.WithTimeout(ctx, requestTimeout)
		if d.want != nil {
			err = w.kc.Put(callCtx, d.sub, *d.want, false)
		} else {
			op = OpDelete
			err = w.kc.Delete(callCtx, d.sub, *d.synced)
		}
		cancel()
		if ctx.Err() != nil {
			// Shutting down: nothing is known of the answer; the row stays due.
			return result, ctx.Err()
		}
		w.metrics.request(op, err)
		if err == nil {
			if err := w.succeeded(ctx, d, w.now()); err != nil {
				return result, err
			}
			if op == OpPut {
				result.Written++
			} else {
				result.Deleted++
			}
			continue
		}
		class := ClassOf(err)
		var refused *Error
		errors.As(err, &refused)
		if class == CodeRateLimited {
			// Keycloak's budget is the client's: this row and the rest of
			// the pass wait, none of them failed.
			wait := rateLimitWait
			if refused != nil && refused.RetryAfter > 0 {
				wait = min(refused.RetryAfter, maxBackoff)
			}
			subs := make([]string, 0, len(rows)-i)
			for _, rest := range rows[i:] {
				subs = append(subs, rest.sub)
			}
			if _, err := w.db.Exec(ctx, `UPDATE club_email_sync SET next_attempt_at = $2 WHERE owner_sub = ANY($1)`,
				subs, w.now().Add(wait)); err != nil {
				return result, err
			}
			result.RateLimited = true
			w.logger.Warn().Str("event", "club_email_sync_rate_limited").Str("retry_in", wait.String()).
				Msg("Keycloak's budget for skymail-service is spent; the club e-mail sync waits")
			return result, nil
		}
		result.Failed++
		attempts := d.attempt + 1
		wait := min(firstBackoff<<min(attempts-1, 6), maxBackoff)
		if refused != nil && refused.RetryAfter > wait {
			wait = min(refused.RetryAfter, maxBackoff)
		}
		tag, err := w.db.Exec(ctx, `UPDATE club_email_sync SET attempts = $2, last_error_class = $3, next_attempt_at = $4
			WHERE owner_sub = $1 AND want_version = $5`, d.sub, attempts, class, w.now().Add(wait), d.version)
		if err != nil {
			return result, err
		}
		if tag.RowsAffected() == 0 && op == OpPut && unknownOutcome(refused) {
			// Let go while a write whose outcome is unknown was on its way:
			// the account may carry it. Recorded as synced, the next pass
			// deletes it (conditionally: nothing when it was not written).
			if _, err := w.db.Exec(ctx, `UPDATE club_email_sync SET synced_address = $2, synced_version = $3, next_attempt_at = $4
				WHERE owner_sub = $1 AND want_version <> $3 AND want_address IS NULL AND synced_address IS NULL`,
				d.sub, *d.want, d.version, w.now()); err != nil {
				return result, err
			}
		}
		event := w.logger.Error()
		if Transient(class) {
			event = w.logger.Warn()
		}
		event = event.Str("event", "club_email_sync_refused").Str("op", op).Str("class", class).
			Int("attempts", attempts).Str("retry_in", wait.String())
		if !d.erased {
			event = event.Str("sub", d.sub)
		}
		event.Msg("a club e-mail was not written to the account; it is tried again")
		if Transient(class) {
			// Keycloak or the way to it is down: the rest of the pass would
			// fail the same; they wait for the next pass, none of them failed.
			return result, nil
		}
	}
	return result, nil
}

// unknownOutcome says whether the request refused with e may have been
// carried out: no answer (network, timeout) or a 5xx that is not the
// ownership lock's (which says nothing was written).
func unknownOutcome(e *Error) bool {
	if e == nil {
		return false
	}
	if e.Status == 0 {
		return e.Class == ClassNetwork || e.Class == ClassTimeout
	}
	return e.Status >= 500 && e.Class != CodeOwnershipUnavailable
}

// succeeded records that Keycloak took d at now: the account carries what
// was written (or nothing after a deletion), whatever was wanted since (a
// newer want is due at once); the audit line names the person (ErasedOwner
// once erased), never the address. A row with nothing wanted or synced
// goes. A row that went while its write was on its way (let go before
// anything was synced) comes back: the value written is wanted gone.
func (w *Worker) succeeded(ctx context.Context, d due, now time.Time) error {
	return pgx.BeginFunc(ctx, w.db, func(tx pgx.Tx) error {
		var want *string
		var erased bool
		err := tx.QueryRow(ctx, `
			UPDATE club_email_sync SET synced_address = $2, synced_version = $3, attempts = 0,
				last_error_class = NULL, next_attempt_at = $4, updated_at = $4
			WHERE owner_sub = $1 RETURNING want_address, owner_erased`, d.sub, d.want, d.version, now).Scan(&want, &erased)
		if errors.Is(err, pgx.ErrNoRows) {
			if d.want == nil {
				return nil
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO club_email_sync (owner_sub, want_address, want_version, synced_address, synced_version, next_attempt_at, updated_at)
				VALUES ($1, NULL, $2 + 1, $3, $2, $4, $4)
				ON CONFLICT (owner_sub) DO NOTHING`, d.sub, d.version, *d.want, now); err != nil {
				return err
			}
			err = nil
		}
		if err != nil {
			return err
		}
		action := ActionWritten
		if d.want == nil {
			action = ActionDeleted
		}
		if err := audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: action, Target: target(d.sub, erased),
			Details: map[string]any{"version": d.version}}); err != nil {
			return err
		}
		if want == nil && d.want == nil {
			_, err = tx.Exec(ctx, `DELETE FROM club_email_sync
				WHERE owner_sub = $1 AND want_address IS NULL AND synced_address IS NULL`, d.sub)
		}
		return err
	})
}

// target is the audit line's target for sub: the Silinmiş kullanıcı
// placeholder once the person's account was erased.
func target(sub string, erased bool) string {
	if erased {
		return addresses.ErasedOwner
	}
	return sub
}

// Pending is the outbox now: the people whose account does not carry what
// SkyMail wants yet, the oldest of them, and the ones failing by class.
type Pending struct {
	Count   int
	Oldest  time.Duration
	Failing map[string]int
}

// PendingOf reads the outbox at now.
func PendingOf(ctx context.Context, db *pgxpool.Pool, now time.Time) (Pending, error) {
	p := Pending{Failing: map[string]int{}}
	var oldest *time.Time
	err := db.QueryRow(ctx, `SELECT count(*), min(updated_at) FROM club_email_sync
		WHERE want_address IS DISTINCT FROM synced_address`).Scan(&p.Count, &oldest)
	if err != nil {
		return p, err
	}
	if oldest != nil {
		p.Oldest = max(now.Sub(*oldest), 0)
	}
	rows, err := db.Query(ctx, `SELECT last_error_class, count(*) FROM club_email_sync
		WHERE want_address IS DISTINCT FROM synced_address AND last_error_class IS NOT NULL
		GROUP BY last_error_class`)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var class string
		var n int
		if err := rows.Scan(&class, &n); err != nil {
			return p, err
		}
		p.Failing[class] = n
	}
	return p, rows.Err()
}

// alarm writes the stuck alarm, at most once an hour on this task, when a
// person has waited for their account longer than StuckAfter: the count,
// the oldest wait and the failures by class, nobody named.
func (w *Worker) alarm(ctx context.Context) {
	now := w.now()
	if !w.stuckSaid.IsZero() && now.Sub(w.stuckSaid) < StuckAfter {
		return
	}
	p, err := PendingOf(ctx, w.db, now)
	if err != nil || p.Oldest <= StuckAfter {
		return
	}
	w.stuckSaid = now
	classes := make([]string, 0, len(p.Failing))
	for class := range p.Failing {
		classes = append(classes, class)
	}
	slices.Sort(classes)
	w.logger.Error().Str("event", "club_email_sync_stuck").Int("pending", p.Count).
		Int64("oldest_seconds", int64(p.Oldest/time.Second)).Strs("failing_classes", classes).
		Msg("a club e-mail has waited for its account longer than an hour")
}
