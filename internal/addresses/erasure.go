package addresses

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
)

// Erased is what an account erasure did to the person's addresses.
type Erased struct {
	// Their active address, released (nobody is told).
	Released []string `json:"released"`
	// Their pending addresses, taken back (as DELETE: a row with a history
	// goes back to it).
	Cancelled []string `json:"cancelled"`
	// The rows that named them as owner (released, available or removed,
	// the ones released above included) and now name ErasedOwner.
	Anonymized []string `json:"anonymized"`
}

// EraseOwner is the address part of sub's account erasure (ADR-0051; the
// Erasure command of ticket 20 calls it), at now, in one transaction.
func (s *Store) EraseOwner(ctx context.Context, sub string, now time.Time) (Erased, error) {
	var out Erased
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = EraseOwnerTx(ctx, tx, sub, now)
		return err
	})
	return out, err
}

// EraseOwnerTx is EraseOwner in tx, for an Erasure command that erases more
// in the same transaction (ticket 35, the club e-mail design §7):
//
//   - the active address is released (12 months' quarantine), its stretch
//     closed, an open question closed; nobody is told (the account is being
//     deleted);
//   - the club e-mail sync wants nothing on the account (want = null,
//     ticket 32), whatever was active, and its row is marked erased: the
//     worker's audit lines name ErasedOwner. The erasure is not held for
//     Keycloak: the identity goes last anyway (ADR-0051);
//   - a pending address is taken back;
//   - every row naming the person as owner, and a pending row's previous
//     owner, names ErasedOwner instead: the person cannot take the address
//     back in its quarantine and the row links nobody;
//   - their release questions name ErasedOwner; their notices, sent or not,
//     and their choice of new mail notices (ticket 19) are deleted.
//
// The audit lines it writes do not name the person. What the erasure of
// the rest of SkyMail does (address_periods' owner, access, drafts,
// signatures, assignments and the other columns naming them) is ticket 20's.
func EraseOwnerTx(ctx context.Context, tx pgx.Tx, sub string, now time.Time) (Erased, error) {
	out := Erased{Released: []string{}, Cancelled: []string{}, Anonymized: []string{}}
	rows, err := tx.Query(ctx, `SELECT `+columns+` FROM addresses WHERE owner_sub = $1 ORDER BY address FOR UPDATE`, sub)
	if err != nil {
		return out, err
	}
	owned, err := collect(rows)
	if err != nil {
		return out, err
	}
	for _, a := range owned {
		switch a.State {
		case StatePending:
			restored, err := cancel(ctx, tx, a.Address, now)
			if err != nil {
				return out, err
			}
			details := map[string]any{"reason": ReleasedAccountErased}
			if restored != "" {
				details["restored"] = restored
			}
			if err := audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionCancelled, Target: a.Address, Details: details}); err != nil {
				return out, err
			}
			out.Cancelled = append(out.Cancelled, a.Address)
		case StateActive:
			_, details, err := release(ctx, tx, a, ReleasedAccountErased, now)
			if err != nil {
				return out, err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionReleased, Target: a.Address, Details: details}); err != nil {
				return out, err
			}
			out.Released = append(out.Released, a.Address)
		}
	}
	rows, err = tx.Query(ctx, `UPDATE addresses SET owner_sub = $2 WHERE owner_sub = $1 RETURNING address`, sub, ErasedOwner)
	if err != nil {
		return out, err
	}
	anonymized, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return out, err
	}
	slices.Sort(anonymized)
	for _, address := range anonymized {
		if err := audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionOwnerErased, Target: address}); err != nil {
			return out, err
		}
	}
	out.Anonymized = append(out.Anonymized, anonymized...)
	if err := eraseWant(ctx, tx, sub, now); err != nil {
		return out, err
	}
	for _, q := range []string{
		// A pending row given again keeps the row before in previous:
		// cancelling it must not bring the person back.
		`UPDATE addresses SET previous = jsonb_set(previous, '{owner_sub}', to_jsonb($2::text))
			WHERE previous ->> 'owner_sub' = $1`,
		`UPDATE release_questions SET owner_sub = $2 WHERE owner_sub = $1`,
	} {
		if _, err := tx.Exec(ctx, q, sub, ErasedOwner); err != nil {
			return out, err
		}
	}
	if _, err = tx.Exec(ctx, `DELETE FROM address_notices WHERE owner_sub = $1`, sub); err != nil {
		return out, err
	}
	// Their choice of new mail notices (ticket 19).
	_, err = tx.Exec(ctx, `DELETE FROM notification_settings WHERE owner_sub = $1`, sub)
	return out, err
}
