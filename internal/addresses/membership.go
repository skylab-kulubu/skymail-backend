package addresses

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
)

// Owner is an active address and its owner, as the nightly check asks core
// about them.
type Owner struct {
	Address string
	Sub     string
}

// ActiveOwners are the active addresses and their owners, by owner.
func (s *Store) ActiveOwners(ctx context.Context) ([]Owner, error) {
	rows, err := s.db.Query(ctx, `SELECT address, owner_sub FROM addresses
		WHERE state = 'active' AND owner_sub IS NOT NULL ORDER BY owner_sub, address`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Owner
	for rows.Next() {
		var o Owner
		if err := rows.Scan(&o.Address, &o.Sub); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// What the nightly check did to one active address (ApplyMembership).
const (
	// Nothing: still a Member, nothing to ask.
	OutcomeUnchanged = "unchanged"
	// Released: core has no account for the owner any more (nobody told).
	OutcomeAccountGone = "released_account_gone"
	// Released: the owner left UYELER (the owner is told).
	OutcomeNotAMember = "released_not_a_member"
	// Marked: core is erasing the owner; the account deletion releases it.
	OutcomeErasing = "marked_erasing"
	// Not touched: the owner's sign-in is off (Yusuf, 2026-12-03).
	OutcomeDisabled = "disabled"
	// The owner left YK: YK is asked whether to release it.
	OutcomeQuestionOpened = "question_opened"
	// The owner came back to YK: the open question is closed.
	OutcomeQuestionClosed = "question_closed"
	// The address changed since it was listed (another owner, another
	// state): left alone until the next night.
	OutcomeMoved = "moved"
)

// ApplyMembership is the nightly check of one active address (ticket 35;
// the club e-mail design §7): what core said of its owner, m, read at now.
//
//   - No account (found false): released, nobody told.
//   - Being erased: kept, marked (owner_erasing); the Erasure command
//     releases it.
//   - Sign-in off: not touched, nothing kept of what core said.
//   - Not a Member: released, the owner told.
//   - A Member: in_yk kept. Left YK since last said (in_yk true → false):
//     YK is asked once (a release question); back in YK: the open question
//     is closed. A question answered keep is not asked again until the
//     person is in YK again and leaves again.
//
// Every change and its audit line in one transaction, the row locked; an
// address no longer owner's active one is OutcomeMoved.
func (s *Store) ApplyMembership(ctx context.Context, o Owner, m Membership, now time.Time) (string, error) {
	outcome := OutcomeUnchanged
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		current, err := lockRow(ctx, tx, o.Address)
		if errors.Is(err, ErrNotFound) {
			outcome = OutcomeMoved
			return nil
		}
		if err != nil {
			return err
		}
		if current.State != StateActive || current.OwnerSub == nil || *current.OwnerSub != o.Sub {
			outcome = OutcomeMoved
			return nil
		}
		releaseFor := func(reason, result string) error {
			_, details, err := release(ctx, tx, current, reason, now)
			if err != nil {
				return err
			}
			outcome = result
			return audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionReleased, Target: o.Address, Details: details})
		}
		switch {
		case !m.Found:
			return releaseFor(ReleasedAccountGone, OutcomeAccountGone)
		case m.Erasing:
			if _, err := tx.Exec(ctx, `UPDATE addresses SET owner_erasing = true, owner_checked_at = $2 WHERE address = $1`,
				o.Address, now); err != nil {
				return err
			}
			if current.OwnerErasing {
				return nil
			}
			outcome = OutcomeErasing
			return audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionOwnerErasing, Target: o.Address})
		case !m.Enabled:
			outcome = OutcomeDisabled
			return nil
		case !m.Member:
			return releaseFor(ReleasedNotAMember, OutcomeNotAMember)
		}
		wasYK := current.InYK != nil && *current.InYK
		if _, err := tx.Exec(ctx, `UPDATE addresses SET in_yk = $2, owner_erasing = false, owner_checked_at = $3 WHERE address = $1`,
			o.Address, m.YK, now); err != nil {
			return err
		}
		if m.YK {
			closed, err := closeQuestion(ctx, tx, o.Address, AnswerReturnedToYK, now)
			if closed {
				outcome = OutcomeQuestionClosed
			}
			return err
		}
		if !wasYK {
			return nil
		}
		opened, err := openQuestion(ctx, tx, o.Address, o.Sub, now)
		if opened {
			outcome = OutcomeQuestionOpened
		}
		return err
	})
	return outcome, err
}

// openQuestion asks YK whether to release address, whose owner left YK;
// false when a question is already open.
func openQuestion(ctx context.Context, tx pgx.Tx, address, owner string, now time.Time) (bool, error) {
	var id int64
	err := tx.QueryRow(ctx, `
		INSERT INTO release_questions (address, owner_sub, opened_at) VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING RETURNING id`, address, owner, now).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionQuestionOpened, Target: address,
		Details: map[string]any{"question": id, "owner_sub": owner}})
}

// Answers are the answers YK gives a release question.
var Answers = []string{AnswerRelease, AnswerKeep}

// AnswerReleaseQuestion is actor's (YK) answer to address's open release
// question at now: release lets the address go (as Release does: the owner
// is told), keep closes the question and leaves the address active; it is
// not asked again until its owner is in YK again and leaves again. Both
// are written to the audit log. ErrNoReleaseQuestion when none is open.
func (s *Store) AnswerReleaseQuestion(ctx context.Context, actor, address, answer string, now time.Time) (Address, error) {
	if !slices.Contains(Answers, answer) {
		return Address{}, fmt.Errorf("release question: %q is not an answer", answer)
	}
	var out Address
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		current, err := lockRow(ctx, tx, address)
		if err != nil {
			return err
		}
		var id int64
		err = tx.QueryRow(ctx, `SELECT id FROM release_questions WHERE address = $1 AND answered_at IS NULL FOR UPDATE`,
			address).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoReleaseQuestion
		}
		if err != nil {
			return err
		}
		if current.State != StateActive {
			return wrongState(current, "")
		}
		if _, err := tx.Exec(ctx, `UPDATE release_questions SET answered_by = $2, answered_at = greatest($3, opened_at), answer = $4
			WHERE id = $1`, id, actor, now, answer); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: ActionQuestionAnswered, Target: address,
			Details: map[string]any{"question": id, "answer": answer}}); err != nil {
			return err
		}
		out = current
		if answer == AnswerKeep {
			return nil
		}
		var details map[string]any
		out, details, err = release(ctx, tx, current, ReleasedByQuestion, now)
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: ActionReleased, Target: address, Details: details})
	})
	if err != nil {
		return Address{}, err
	}
	return s.withQuestion(ctx, out)
}
