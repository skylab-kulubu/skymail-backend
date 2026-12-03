package mail

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

// MaxAssignees bounds the addresses one assignment names.
const MaxAssignees = 20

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

// activeOwner is the owner of address while it is an active club address
// (locked until the transaction ends, so it is not released meanwhile);
// ErrAssigneeNotActive otherwise.
func activeOwner(ctx context.Context, tx pgx.Tx, address string) (string, error) {
	var owner string
	err := tx.QueryRow(ctx, `SELECT owner_sub FROM addresses WHERE address = $1 AND state = 'active' AND owner_sub IS NOT NULL FOR SHARE`,
		address).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrAssigneeNotActive.WithParams(map[string]any{"address": address})
	}
	return owner, err
}

// give gives message id to owner (as address): the assignment, and an
// access row unless they see it already. It says whether it was new.
func give(ctx context.Context, tx pgx.Tx, id int64, owner, address, actor string, now time.Time) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO assignments (message_id, assignee_sub, address, assigned_by, assigned_at)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT (message_id, assignee_sub) DO NOTHING`, id, owner, address, actor, now)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO access (message_id, view, via, created_at) VALUES ($1, $2, 'assigned', $3)
		ON CONFLICT (message_id, view) DO NOTHING`, id, reader.PersonView(owner), now)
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
			owner, err := activeOwner(ctx, tx, address)
			if err != nil {
				return err
			}
			added, err := give(ctx, tx, id, owner, address, actor, now)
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
// addresses: the assignment goes, and their access with it when the
// assignment was why they saw it (their state of it too). An address it was
// not given to changes nothing. Each one taken back is written to the
// audit log. It answers whom the message is given to now.
func (s *Store) Unassign(ctx context.Context, actor string, id int64, addresses []string) ([]Assignee, error) {
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := teamMessage(ctx, tx, id); err != nil {
			return err
		}
		for _, address := range addresses {
			var owner string
			err := tx.QueryRow(ctx, `DELETE FROM assignments WHERE message_id = $1 AND address = $2 RETURNING assignee_sub`,
				id, address).Scan(&owner)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM access WHERE message_id = $1 AND view = $2 AND via = 'assigned'`,
				id, reader.PersonView(owner)); err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: AuditUnassigned,
				Target: "message:" + strconv.FormatInt(id, 10), Details: map[string]any{"assignee_sub": owner}}); err != nil {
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

// assigned is whom message id is given to.
func (s *Store) assigned(ctx context.Context, id int64) ([]Assignee, error) {
	rows, err := s.db.Query(ctx, `SELECT address, assigned_at FROM assignments WHERE message_id = $1 ORDER BY assigned_at, address`, id)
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
// emptying their trash) is given to to's active address, as an
// assignment. from must have had a club address (ErrPersonNotFound) and
// have none active now (ErrPersonStillActive: their mail is still theirs);
// to must have an active one (ErrAssigneeNotActive). from keeps their view
// (DK still reads it). Written to the audit log, one line. It answers how
// many messages were given (one the successor had already is not counted).
func (s *Store) Reassign(ctx context.Context, actor, from, to string, now time.Time) (int, error) {
	var given int
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var known, active bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM addresses WHERE owner_sub = $1) OR EXISTS (SELECT 1 FROM address_periods WHERE owner_sub = $1),
				EXISTS (SELECT 1 FROM addresses WHERE owner_sub = $1 AND state = 'active')`, from).Scan(&known, &active); err != nil {
			return err
		}
		switch {
		case !known:
			return ErrPersonNotFound
		case active:
			return ErrPersonStillActive
		}
		var address string
		err := tx.QueryRow(ctx, `SELECT address FROM addresses WHERE owner_sub = $1 AND state = 'active' FOR SHARE`, to).Scan(&address)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAssigneeNotActive
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			WITH given AS (
				INSERT INTO assignments (message_id, assignee_sub, address, assigned_by, assigned_at)
				SELECT a.message_id, $2, $3, $4, $5
				FROM access a
				JOIN messages m ON m.id = a.message_id
				LEFT JOIN message_states s ON s.message_id = a.message_id AND s.view = a.view
				WHERE a.view = $1 AND m.duplicate_of IS NULL AND s.hidden_at IS NULL
				ON CONFLICT (message_id, assignee_sub) DO NOTHING
				RETURNING message_id),
			seen AS (
				INSERT INTO access (message_id, view, via, created_at)
				SELECT message_id, $6, 'assigned', $5 FROM given
				ON CONFLICT (message_id, view) DO NOTHING)
			SELECT count(*) FROM given`,
			reader.PersonView(from), to, address, actor, now, reader.PersonView(to)).Scan(&given); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: AuditReassigned,
			Target: reader.PersonView(from), Details: map[string]any{"successor_sub": to, "messages": given}})
	})
	return given, err
}

// NormalizeAddress is an address as an assignment names it: trimmed, lower
// case.
func NormalizeAddress(address string) string { return strings.ToLower(strings.TrimSpace(address)) }
