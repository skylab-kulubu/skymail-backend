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

// Owner is an active address and its owner, as the hourly check asks core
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

// What the hourly check did to one active address (ApplyMembership).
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
	// state): left alone until the next run.
	OutcomeMoved = "moved"
)

// Releases is why what core said, m, lets an active address go: its owner
// has no account (ReleasedAccountGone) or is no longer a Member
// (ReleasedNotAMember); "" when it does not (a Member; being erased; sign-in
// off). The hourly check counts these before it applies any (its brake).
func (m Membership) Releases() string {
	switch {
	case !m.Found:
		return ReleasedAccountGone
	case m.Erasing, !m.Enabled:
		return ""
	case !m.Member:
		return ReleasedNotAMember
	}
	return ""
}

// Predict is what the hourly check does to a, an active address whose
// open release question a.ReleaseQuestion says, when core says m of its
// owner (one of the Outcome… values but OutcomeMoved). ApplyMembership does
// what it says; a dry run only counts it.
//
//   - No account (found false): released, nobody told.
//   - Being erased: kept, marked (owner_erasing); the Erasure command
//     releases it.
//   - Sign-in off: not touched, nothing kept of what core said.
//   - Not a Member: released, the owner told.
//   - A Member: in_yk kept. Left YK since last said (in_yk true → false):
//     YK is asked once (a release question); back in YK: the open question
//     is closed. A question answered keep is not asked again until the
//     person is in YK again and leaves again. An in_yk never known (null)
//     is no departure.
func Predict(a Address, m Membership) string {
	switch m.Releases() {
	case ReleasedAccountGone:
		return OutcomeAccountGone
	case ReleasedNotAMember:
		return OutcomeNotAMember
	}
	switch {
	case m.Erasing:
		if a.OwnerErasing {
			return OutcomeUnchanged
		}
		return OutcomeErasing
	case !m.Enabled:
		return OutcomeDisabled
	case m.YK && a.ReleaseQuestion != nil:
		return OutcomeQuestionClosed
	case !m.YK && a.InYK != nil && *a.InYK && a.ReleaseQuestion == nil:
		return OutcomeQuestionOpened
	}
	return OutcomeUnchanged
}

// ApplyMembership is the hourly check of one active address (ticket 35;
// the club e-mail design §7): what core said of its owner, m, read at now,
// as Predict says. Every change and its audit line in one transaction, the
// row locked; an address no longer owner's active one is OutcomeMoved.
func (s *Store) ApplyMembership(ctx context.Context, o Owner, m Membership, now time.Time) (string, error) {
	outcome := OutcomeUnchanged
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		outcome, err = s.ApplyMembershipIn(ctx, tx, o, m, now)
		return err
	})
	return outcome, err
}

// ApplyMembershipIn is ApplyMembership in tx: for core's member events, the
// consumed event's record and the address change commit together
// (ADR-0071 karar 6).
func (s *Store) ApplyMembershipIn(ctx context.Context, tx pgx.Tx, o Owner, m Membership, now time.Time) (string, error) {
	outcome := OutcomeUnchanged
	err := func() error {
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
		list := []Address{current}
		if err := withQuestions(ctx, tx, list); err != nil {
			return err
		}
		current = list[0]
		outcome = Predict(current, m)
		letGo := func(reason string) error {
			_, details, err := release(ctx, tx, current, reason, now)
			if err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionReleased, Target: o.Address, Details: details})
		}
		switch outcome {
		case OutcomeAccountGone:
			return letGo(ReleasedAccountGone)
		case OutcomeNotAMember:
			return letGo(ReleasedNotAMember)
		case OutcomeDisabled:
			return nil
		}
		if m.Erasing {
			if _, err := tx.Exec(ctx, `UPDATE addresses SET owner_erasing = true, owner_checked_at = $2 WHERE address = $1`,
				o.Address, now); err != nil {
				return err
			}
			if outcome != OutcomeErasing {
				return nil
			}
			return audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionOwnerErasing, Target: o.Address})
		}
		if _, err := tx.Exec(ctx, `UPDATE addresses SET in_yk = $2, owner_erasing = false, owner_checked_at = $3 WHERE address = $1`,
			o.Address, m.YK, now); err != nil {
			return err
		}
		switch outcome {
		case OutcomeQuestionClosed:
			_, err := closeQuestion(ctx, tx, o.Address, AnswerReturnedToYK, now)
			return err
		case OutcomeQuestionOpened:
			_, err := openQuestion(ctx, tx, o.Address, o.Sub, now)
			return err
		}
		return nil
	}()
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
