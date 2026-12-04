package addresses

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// The club e-mail sync's states of an active address on its owner's
// account (AccountSync.State).
const (
	// AccountSynced: the account carries the address as its Club e-mail.
	AccountSynced = "synced"
	// AccountPending: SkyMail has not written it yet ("Hesaba yazılıyor").
	AccountPending = "pending"
	// AccountFailed: the last write failed; ErrorClass says why (address_taken:
	// "Hesaba yazılamadı: adres başka bir hesapta"). It is tried again.
	AccountFailed = "failed"
)

// AccountSync is how far an active address is written to its owner's
// Keycloak account as their Club e-mail (ticket 32; the club e-mail design
// K6, K11).
type AccountSync struct {
	State string `json:"state" enums:"synced,pending,failed"`
	// failed: the class of the last failure: Keycloak's problem code
	// (address_taken, address_is_primary, address_is_personal,
	// invalid_address, user_not_found, forbidden, …) or network, timeout,
	// server_error, token. Null otherwise.
	ErrorClass *string `json:"error_class" example:"address_taken"`
}

// ClubEmailSyncLock names the session advisory lock the club e-mail sync's
// worker holds for a pass (internal/clubemail): an erasure deletes the
// person's row only while no pass may be writing it.
const ClubEmailSyncLock = "skymail-backend club-email sync"

// setWant is the club e-mail sync's want for owner, in the transition's
// transaction (the design §5): address when it became owner's active
// address, "" when it was let go. A want that does not change touches
// nothing; a new one is due at once, its predecessor's failures forgotten.
// A new address forgets what is synced too: every request is written once
// more (an idempotent PUT), so an address given back after a write whose
// outcome was unknown is never taken as on the account when it is not. A
// row with nothing wanted and nothing on the account goes (dropIfEmpty).
func setWant(ctx context.Context, tx pgx.Tx, owner, address string, now time.Time) error {
	if owner == "" || owner == ErasedOwner {
		return nil
	}
	if address == "" {
		if _, err := tx.Exec(ctx, `
			UPDATE club_email_sync SET want_address = NULL, want_version = want_version + 1,
				attempts = 0, last_error_class = NULL, next_attempt_at = $2, updated_at = $2
			WHERE owner_sub = $1 AND want_address IS NOT NULL`, owner, now); err != nil {
			return err
		}
		return dropIfEmpty(ctx, tx, owner)
	}
	_, err := tx.Exec(ctx, `
			INSERT INTO club_email_sync AS s (owner_sub, want_address, want_version, next_attempt_at, updated_at)
			VALUES ($1, $2, 1, $3, $3)
			ON CONFLICT (owner_sub) DO UPDATE SET want_address = EXCLUDED.want_address,
				want_version = s.want_version + 1, synced_address = NULL, synced_version = 0,
				attempts = 0, last_error_class = NULL,
				next_attempt_at = EXCLUDED.next_attempt_at, updated_at = EXCLUDED.updated_at,
				owner_erased = false
			WHERE s.want_address IS DISTINCT FROM EXCLUDED.want_address`, owner, address, now)
	return err
}

// dropIfEmpty deletes sub's row when nothing is wanted and nothing synced,
// unless a pass of the worker may be writing it right now (it holds
// ClubEmailSyncLock): a write on its way then finds the row (marked, after
// an erasure) and the pass after it deletes what it wrote.
func dropIfEmpty(ctx context.Context, tx pgx.Tx, sub string) error {
	var free bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, ClubEmailSyncLock).Scan(&free); err != nil || !free {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM club_email_sync
		WHERE owner_sub = $1 AND want_address IS NULL AND synced_address IS NULL`, sub)
	return err
}

// PruneClubEmail deletes every row with nothing wanted and nothing synced,
// unless a pass of the worker may be writing one right now (then the
// worker's next pass does): the ones an erasure or a release left while a
// pass was on its way. It says how many.
func (s *Store) PruneClubEmail(ctx context.Context) (int64, error) {
	var n int64
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var free bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, ClubEmailSyncLock).Scan(&free); err != nil || !free {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM club_email_sync WHERE want_address IS NULL AND synced_address IS NULL`)
		n = tag.RowsAffected()
		return err
	})
	return n, err
}

// eraseWant is the club e-mail part of sub's account erasure (K13): nothing
// is wanted on the account any more, and the row is marked so that the
// worker's audit lines name the Silinmiş kullanıcı placeholder, not the
// person. The erasure does not wait for Keycloak (the identity goes last,
// ADR-0051); the row goes once Keycloak has nothing (dropIfEmpty now, else
// the worker after its deletion or at its next pass).
func eraseWant(ctx context.Context, tx pgx.Tx, sub string, now time.Time) error {
	_, err := tx.Exec(ctx, `
		UPDATE club_email_sync SET owner_erased = true,
			want_version = want_version + CASE WHEN want_address IS NULL THEN 0 ELSE 1 END,
			want_address = NULL, attempts = 0, last_error_class = NULL, next_attempt_at = $2,
			updated_at = CASE WHEN want_address IS NULL THEN updated_at ELSE $2 END
		WHERE owner_sub = $1`, sub, now)
	if err != nil {
		return err
	}
	return dropIfEmpty(ctx, tx, sub)
}

// withSync puts on each active address of list how far it is written to its
// owner's account; the other states carry none.
func withSync(ctx context.Context, q Querier, list []Address) error {
	var owners []string
	for _, a := range list {
		if a.State == StateActive && a.OwnerSub != nil {
			owners = append(owners, *a.OwnerSub)
		}
	}
	if len(owners) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT owner_sub, want_address, synced_address, last_error_class
		FROM club_email_sync WHERE owner_sub = ANY($1)`, owners)
	if err != nil {
		return err
	}
	defer rows.Close()
	type syncRow struct{ want, synced, class *string }
	byOwner := map[string]syncRow{}
	for rows.Next() {
		var owner string
		var r syncRow
		if err := rows.Scan(&owner, &r.want, &r.synced, &r.class); err != nil {
			return err
		}
		byOwner[owner] = r
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i, a := range list {
		if a.State != StateActive || a.OwnerSub == nil {
			continue
		}
		s := &AccountSync{State: AccountPending}
		r, ok := byOwner[*a.OwnerSub]
		switch {
		case ok && r.want != nil && *r.want == a.Address && r.synced != nil && *r.synced == a.Address:
			s.State = AccountSynced
		case ok && r.want != nil && *r.want == a.Address && r.class != nil:
			s.State, s.ErrorClass = AccountFailed, r.class
		}
		list[i].AccountSync = s
	}
	return nil
}
