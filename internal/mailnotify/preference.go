// Package mailnotify tells people of their new mail through SkyNotify
// (ticket 19, SPEC §9): each person chooses a daily digest (the default), an
// instant notice at most every 10 minutes, or nothing; YK is told once a day
// what waits in info@ / Sahipsiz. The notices go through the address
// notices' queue (package notices): the same worker, Idempotency-Key,
// retries and order per person. A notice carries counts, and the sender and
// subject of the newest unread conversations: never a body or an
// attachment. Nothing here logs a person, a sender or a subject.
package mailnotify

import (
	"context"
	"errors"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
)

// A person's choice.
const (
	// ModeDaily: one digest a day at 08:00 (Istanbul) when new mail came
	// in and is unread. The default.
	ModeDaily = "daily"
	// ModeInstant: a notice when new mail comes in, at most every
	// InstantGap.
	ModeInstant = "instant"
	// ModeOff: no new mail notice, and no team digest either.
	ModeOff = "off"
)

// ErrBad is a preference that cannot be read.
var ErrBad = apperrors.New("notification_preference.bad_request",
	"Tercih okunamadı: gövde {\"mode\": \"daily\" | \"instant\" | \"off\"} biçiminde olmalı.", fiber.StatusBadRequest)

// Valid says mode is a choice.
func Valid(mode string) bool {
	return mode == ModeDaily || mode == ModeInstant || mode == ModeOff
}

// Preference is a person's choice of new mail notices.
type Preference struct {
	// Mode: daily (the default: one digest a day at 08:00), instant (at
	// most every 10 minutes) or off.
	Mode string `json:"mode" enums:"daily,instant,off" example:"daily"`
	// UpdatedAt: when the person chose it; absent while it is the default.
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// Store keeps the choices (notification_settings).
type Store struct {
	db *pgxpool.Pool
}

// NewStore keeps them in db.
func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// Get is sub's choice; the default when they made none.
func (s *Store) Get(ctx context.Context, sub string) (Preference, error) {
	out := Preference{Mode: ModeDaily}
	var at *time.Time
	err := s.db.QueryRow(ctx, `SELECT mode, mode_set_at FROM notification_settings WHERE owner_sub = $1`, sub).Scan(&out.Mode, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return Preference{Mode: ModeDaily}, nil
	}
	if err != nil {
		return out, err
	}
	if at != nil {
		t := at.UTC()
		out.UpdatedAt = &t
	}
	return out, nil
}

// Put keeps sub's choice mode (Valid) at now; mail.ErrNoActiveAddress when
// sub has no active address (any more). Turning instant on, or
// turning notices back on after off, tells of mail from now on, not of what
// came before. Off gives up, in the same transaction, sub's new mail notices
// queued and not sent yet (the job reads the choice again under the same
// row's lock before it queues one).
func (s *Store) Put(ctx context.Context, sub, mode string, now time.Time) (Preference, error) {
	if !Valid(mode) {
		return Preference{}, ErrBad
	}
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// The active address first, as the job and the account erasure take
		// their locks: an address gone meanwhile (released, erased) makes no
		// row again.
		var one int
		err := tx.QueryRow(ctx, `SELECT 1 FROM addresses WHERE owner_sub = $1 AND state = 'active' AND NOT owner_erasing FOR SHARE`, sub).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return mail.ErrNoActiveAddress
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO notification_settings AS s (owner_sub, mode, mode_set_at, notified_through)
			VALUES ($1, $2, $3, CASE WHEN $2 = 'instant' THEN now() END)
			ON CONFLICT (owner_sub) DO UPDATE SET mode = EXCLUDED.mode, mode_set_at = EXCLUDED.mode_set_at,
				notified_through = CASE
					WHEN (EXCLUDED.mode = 'instant' AND s.mode <> 'instant') OR (EXCLUDED.mode <> 'off' AND s.mode = 'off')
					THEN greatest(s.notified_through, now()) ELSE s.notified_through END`,
			sub, mode, now); err != nil {
			return err
		}
		if mode != ModeOff {
			return nil
		}
		_, err = tx.Exec(ctx, `
			UPDATE address_notices SET given_up_at = $2, last_error = 'preference_off', variables = NULL
			WHERE owner_sub = $1 AND kind = ANY($3) AND sent_at IS NULL AND given_up_at IS NULL`,
			sub, now, mailKinds)
		return err
	})
	if err != nil {
		return Preference{}, err
	}
	at := now.UTC()
	return Preference{Mode: mode, UpdatedAt: &at}, nil
}
