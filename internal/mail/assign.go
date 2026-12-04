package mail

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

// MaxAssignees bounds the addresses one assignment names.
const MaxAssignees = 20

// liveAssignment is an assignment (g) that counts: the stretch of its
// address it was given in (period_id) is still open. One whose address was
// released, or given to someone else, counts as none: the message is open
// again, and its access no longer opens it in the person's own view
// (ticket 18); it does not count again when the same person gets the
// address back (a new stretch, no access by surprise): only a new
// assignment does. The stretch is compared by its identity, never by two
// clocks.
const liveAssignment = reader.LiveAssignment

// ErrReassignmentNotFound is a reassignment that does not exist or was
// revoked already.
var ErrReassignmentNotFound = apperrors.New("mail.reassignment_not_found", "Halef ataması bulunamadı.", 404)

// Reassignment is a leaver's mail given to a successor.
type Reassignment struct {
	ID int64 `json:"id" example:"3"`
	// Assigned is how many messages it gave (one the successor had already
	// is not counted).
	Assigned int `json:"assigned" example:"42"`
}

// teamMessage locks the message id the team sees (not a second copy, not
// hidden by emptying the team's trash); ErrNotFound otherwise.
func teamMessage(ctx context.Context, tx pgx.Tx, id int64) error {
	var ok bool
	err := tx.QueryRow(ctx, `
		SELECT true FROM access a
		JOIN messages m ON m.id = a.message_id
		LEFT JOIN message_states s ON s.message_id = a.message_id AND s.view = a.view
		WHERE a.view = $1 AND a.message_id = $2 AND m.duplicate_of IS NULL AND s.hidden_at IS NULL
		FOR SHARE OF a`, reader.TeamView, id).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// activeOwner is the owner of address while it is an active club address,
// and the open stretch it is active in (locked until the transaction ends,
// so it is not released meanwhile); ErrAssigneeNotActive otherwise.
func activeOwner(ctx context.Context, tx pgx.Tx, address string) (string, int64, error) {
	var owner string
	var period int64
	err := tx.QueryRow(ctx, `
		SELECT a.owner_sub, p.id FROM addresses a
		JOIN address_periods p ON p.address = a.address AND p.owner_sub = a.owner_sub AND p.active_until IS NULL
		WHERE a.address = $1 AND a.state = 'active' AND a.owner_sub IS NOT NULL
		FOR SHARE OF a`, address).Scan(&owner, &period)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, ErrAssigneeNotActive.WithParams(map[string]any{"address": address})
	}
	return owner, period, err
}

// give gives message id to owner (as address, active in period): the
// assignment, and an access row unless they see it already; out of their
// trash, shown again if they had hidden it, so they see it. One they have
// already that does not count, or came another way (inherited, or a
// leaver's mail given to them, which its revoke would take), becomes this
// assignment. It says whether it was new.
func give(ctx context.Context, tx pgx.Tx, id int64, owner, address string, period int64, actor string, now time.Time) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO assignments AS g (message_id, assignee_sub, address, assigned_by, assigned_at, period_id)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (message_id, assignee_sub) DO UPDATE
			SET address = excluded.address, assigned_by = excluded.assigned_by, assigned_at = excluded.assigned_at,
				period_id = excluded.period_id, inherited = false, reassignment_id = NULL, origin_message_id = NULL
			WHERE NOT `+liveAssignment+` OR g.inherited OR g.reassignment_id IS NOT NULL`, id, owner, address, actor, now, period)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	view := reader.PersonView(owner)
	if _, err := tx.Exec(ctx, `INSERT INTO access (message_id, view, via, created_at) VALUES ($1, $2, 'assigned', $3)
		ON CONFLICT (message_id, view) DO NOTHING`, id, view, now); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `UPDATE message_states SET trashed_at = NULL, hidden_at = NULL, updated_at = $3
		WHERE message_id = $1 AND view = $2 AND (trashed_at IS NOT NULL OR hidden_at IS NOT NULL)`, id, view, now)
	return true, err
}

// Assign gives the team's message id to the owners of addresses, each an
// active club address (SPEC §8): it is in their "Benim postalarım" from now
// on (access via assigned, unless they saw it already), and the team sees
// "Atanan: <address>". Giving it again to someone who has it changes
// nothing. All or nothing: one address that is not active is
// ErrAssigneeNotActive. Each new assignment is written to the audit log. It
// answers whom the message is given to now.
func (s *Store) Assign(ctx context.Context, actor string, id int64, addresses []string, now time.Time) ([]Assignee, error) {
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := teamMessage(ctx, tx, id); err != nil {
			return err
		}
		for _, address := range addresses {
			owner, period, err := activeOwner(ctx, tx, address)
			if err != nil {
				return err
			}
			added, err := give(ctx, tx, id, owner, address, period, actor, now)
			if err != nil {
				return err
			}
			if added {
				if err := audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: AuditAssigned,
					Target: "message:" + strconv.FormatInt(id, 10), Details: map[string]any{"assignee_sub": owner}}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.assigned(ctx, id)
}

// Unassign takes the team's message id back from those it was given to as
// addresses, for the whole conversation: the assignment goes, and so do
// the ones replies took over from it (inherited; by their origin, the
// message given: id, or id's own origin when id's was inherited), with
// their access wherever an assignment was why they saw it (their state too).
// An address it was not given to changes nothing. Each one taken back is
// written to the audit log, with the inherited ones it took too. It
// answers whom the message is given to now.
func (s *Store) Unassign(ctx context.Context, actor string, id int64, addresses []string) ([]Assignee, error) {
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := teamMessage(ctx, tx, id); err != nil {
			return err
		}
		for _, address := range addresses {
			var owner string
			var origin int64
			err := tx.QueryRow(ctx, `DELETE FROM assignments WHERE message_id = $1 AND address = $2
				RETURNING assignee_sub, coalesce(origin_message_id, message_id)`, id, address).Scan(&owner, &origin)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `
				WITH taken AS (
					DELETE FROM assignments
					WHERE assignee_sub = $2 AND reassignment_id IS NULL
						AND (message_id = $1 OR (inherited AND origin_message_id = $1))
					RETURNING message_id)
				SELECT message_id FROM taken ORDER BY message_id`, origin, owner)
			if err != nil {
				return err
			}
			inherited, err := pgx.CollectRows(rows, pgx.RowTo[int64])
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM access WHERE message_id = ANY($1) AND view = $2 AND via = 'assigned'`,
				append([]int64{id}, inherited...), reader.PersonView(owner)); err != nil {
				return err
			}
			details := map[string]any{"assignee_sub": owner}
			// The message given, when it was not this one, is named apart
			// from the ones inherited from it.
			if origin != id {
				details["origin_message"] = origin
				inherited = slices.DeleteFunc(inherited, func(m int64) bool { return m == origin })
			}
			if len(inherited) > 0 {
				details["inherited_messages"] = inherited
			}
			if err := audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: AuditUnassigned,
				Target: "message:" + strconv.FormatInt(id, 10), Details: details}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.assigned(ctx, id)
}

// assigned is whom message id is given to (the assignments that count).
func (s *Store) assigned(ctx context.Context, id int64) ([]Assignee, error) {
	rows, err := s.db.Query(ctx, `SELECT g.address, g.assigned_at FROM assignments g
		WHERE g.message_id = $1 AND `+liveAssignment+` ORDER BY g.assigned_at, g.address`, id)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Assignee, error) {
		var a Assignee
		err := row.Scan(&a.Address, &a.AssignedAt)
		a.AssignedAt = a.AssignedAt.UTC()
		return a, err
	})
	if out == nil {
		out = []Assignee{}
	}
	return out, err
}

// Reassign gives a leaver's mail to a successor (SPEC §8, §10: when a
// person leaves, YK may give their mail to whoever takes over): every
// message the view of from sees (not a second copy, not one they hid by
// emptying their trash) is given to to's active address, as assignments of
// one reassignment (Revoke takes them back). from must have had a club
// address (ErrPersonNotFound) and have none pending or active now
// (ErrPersonStillActive: their mail is still theirs; their address rows
// are locked meanwhile); to must have an active one
// (ErrAssigneeNotActive). from keeps their view (DK still reads it).
// Written to the audit log, one line with the messages.
func (s *Store) Reassign(ctx context.Context, actor, from, to string, now time.Time) (Reassignment, error) {
	var out Reassignment
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT state FROM addresses WHERE owner_sub = $1 FOR SHARE`, from)
		if err != nil {
			return err
		}
		states, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		known := len(states) > 0
		if !known {
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM address_periods WHERE owner_sub = $1)`, from).Scan(&known); err != nil {
				return err
			}
		}
		if !known {
			return ErrPersonNotFound
		}
		if slices.Contains(states, "pending") || slices.Contains(states, "active") {
			return ErrPersonStillActive
		}
		var address string
		var period int64
		err = tx.QueryRow(ctx, `
			SELECT a.address, p.id FROM addresses a
			JOIN address_periods p ON p.address = a.address AND p.owner_sub = a.owner_sub AND p.active_until IS NULL
			WHERE a.owner_sub = $1 AND a.state = 'active'
			FOR SHARE OF a`, to).Scan(&address, &period)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAssigneeNotActive
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO reassignments (from_sub, to_sub, address, assigned_by, assigned_at)
			VALUES ($1, $2, $3, $4, $5) RETURNING id`, from, to, address, actor, now).Scan(&out.ID); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `
			WITH given AS (
				INSERT INTO assignments (message_id, assignee_sub, address, assigned_by, assigned_at, reassignment_id, period_id)
				SELECT a.message_id, $2, $3, $4, $5, $7, $8
				FROM access a
				JOIN messages m ON m.id = a.message_id
				LEFT JOIN message_states s ON s.message_id = a.message_id AND s.view = a.view
				WHERE a.view = $1 AND m.duplicate_of IS NULL AND s.hidden_at IS NULL AND `+reader.AccessOpens+`
				ON CONFLICT (message_id, assignee_sub) DO NOTHING
				RETURNING message_id),
			seen AS (
				INSERT INTO access (message_id, view, via, created_at)
				SELECT message_id, $6, 'assigned', $5 FROM given
				ON CONFLICT (message_id, view) DO NOTHING),
			shown AS (
				UPDATE message_states SET trashed_at = NULL, hidden_at = NULL, updated_at = $5
				WHERE view = $6 AND message_id IN (SELECT message_id FROM given)
					AND (trashed_at IS NOT NULL OR hidden_at IS NOT NULL))
			SELECT message_id FROM given ORDER BY message_id`,
			reader.PersonView(from), to, address, actor, now, reader.PersonView(to), out.ID, period)
		if err != nil {
			return err
		}
		given, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		if given == nil {
			given = []int64{}
		}
		out.Assigned = len(given)
		return audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: AuditReassigned,
			Target:  "reassignment:" + strconv.FormatInt(out.ID, 10),
			Details: map[string]any{"from_sub": from, "successor_sub": to, "messages": given}})
	})
	return out, err
}

// Revoke takes a reassignment back: exactly the assignments it made, and
// the successor's access that came with them (their state of those
// messages too); what the successor sees for another reason stays.
// ErrReassignmentNotFound when there is none, or it was revoked already.
// Written to the audit log with the messages.
func (s *Store) Revoke(ctx context.Context, actor string, id int64, now time.Time) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var to string
		err := tx.QueryRow(ctx, `UPDATE reassignments SET revoked_by = $2, revoked_at = $3
			WHERE id = $1 AND revoked_at IS NULL RETURNING to_sub`, id, actor, now).Scan(&to)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrReassignmentNotFound
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			WITH taken AS (
				DELETE FROM assignments WHERE reassignment_id = $1 RETURNING message_id),
			gone AS (
				DELETE FROM access WHERE view = $2 AND via = 'assigned' AND message_id IN (SELECT message_id FROM taken))
			SELECT message_id FROM taken ORDER BY message_id`, id, reader.PersonView(to))
		if err != nil {
			return err
		}
		taken, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		if taken == nil {
			taken = []int64{}
		}
		return audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: AuditReassignmentRevoked,
			Target:  "reassignment:" + strconv.FormatInt(id, 10),
			Details: map[string]any{"successor_sub": to, "messages": taken}})
	})
}

// NormalizeAddress is an address as an assignment names it: trimmed, lower
// case.
func NormalizeAddress(address string) string { return strings.ToLower(strings.TrimSpace(address)) }
