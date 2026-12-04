package addresses

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
)

// The two transitions the person is told of (ticket 35; Yusuf, 2026-12-03):
// the address became theirs (active: added to their account, they may sign
// in with it) and it was let go (released: taken off their account).
const (
	NoticeActive   = "active"
	NoticeReleased = "released"
)

// becameActive is everything an address becoming owner's active address
// does in the transition's transaction (pending → active at
// confirm-exchange; released or available → active when given again):
//
//   - its stretch opens (address_periods: the mail of it is owner's from now);
//   - the owner is told (a notice for the notice worker);
//   - the club e-mail sync wants it on the owner's account (ticket 32).
func becameActive(ctx context.Context, tx pgx.Tx, address, owner string, now time.Time) error {
	period, err := openPeriod(ctx, tx, address, owner, now)
	if err != nil {
		return err
	}
	if err := setWant(ctx, tx, owner, address, now); err != nil {
		return err
	}
	return enqueueNotice(ctx, tx, NoticeActive, address, owner, period, now)
}

// wasReleased is everything letting an active address go does in the
// transition's transaction, whatever the reason (YK, the release question,
// the nightly check, account erasure):
//
//   - its stretch ends (the mail of it is nobody's from now);
//   - an open release question is closed (address_released);
//   - the owner's drafts follow releaseDrafts;
//   - the owner is told, unless the account is gone or being erased (the
//     Erasure command, or core said so: owner_erasing): nobody to tell, and
//     an erasure sends no notice (ticket 20);
//   - the club e-mail sync wants nothing on the owner's account any more
//     (ticket 32).
func wasReleased(ctx context.Context, tx pgx.Tx, current Address, reason string, now time.Time) error {
	period, err := closePeriod(ctx, tx, current.Address, now)
	if err != nil {
		return err
	}
	if _, err := closeQuestion(ctx, tx, current.Address, AnswerAddressReleased, now); err != nil {
		return err
	}
	owner := ""
	if current.OwnerSub != nil {
		owner = *current.OwnerSub
	}
	if err := releaseDrafts(ctx, tx, owner); err != nil {
		return err
	}
	if err := setWant(ctx, tx, owner, "", now); err != nil {
		return err
	}
	if reason == ReleasedAccountGone || reason == ReleasedAccountErased || current.OwnerErasing || owner == "" || period == 0 {
		return nil
	}
	return enqueueNotice(ctx, tx, NoticeReleased, current.Address, owner, period, now)
}

// The Exchange side of the transitions (hub ticket 10; exchange.go): in
// EXCHANGE_ALIAS_MODE=auto each writes the command the alias needs, in the
// transition's transaction; in manual none.

// becamePending is an address becoming pending (assigned; given again from
// removed, or with its removal asked for): the alias is to be added.
func becamePending(ctx context.Context, tx pgx.Tx, address string, now time.Time) error {
	return enqueueCommand(ctx, tx, address, exchangecmd.OperationAdd, now)
}

// removalAsked is YK asking for a released or available address's alias to
// be taken off.
func removalAsked(ctx context.Context, tx pgx.Tx, address string, now time.Time) error {
	return enqueueCommand(ctx, tx, address, exchangecmd.OperationRemove, now)
}

// pendingTakenBack is a pending assignment taken back (DELETE, the Erasure
// command): cancelExchange.
func pendingTakenBack(ctx context.Context, tx pgx.Tx, address string, now time.Time) error {
	return cancelExchange(ctx, tx, address, now)
}

// confirmedIn and confirmedOff are confirm-exchange's and confirm-removed's
// transitions, by hand or by the worker's result: the commands still on
// their way are settled (settleLive).
func confirmedIn(ctx context.Context, tx pgx.Tx, address string, now time.Time) error {
	return settleLive(ctx, tx, address, exchangecmd.OperationAdd, now)
}

func confirmedOff(ctx context.Context, tx pgx.Tx, address string, now time.Time) error {
	return settleLive(ctx, tx, address, exchangecmd.OperationRemove, now)
}

// releaseDrafts is the one place the decision on a released owner's drafts
// lives (ticket 35, the default of 2026-12-04 until Yusuf decides): they are
// kept. A draft is the person's (drafts.owner_sub), not the address's: while
// the person has no active address they see none of them (every /v1/me
// route needs one) and can send none; when the person is given any address
// again, the same or another, they are there again; whoever is given the
// released address later never sees them; account erasure deletes them
// (ticket 20). The team's drafts (drafts.team) are nobody's and never
// follow a person.
//
// Deleting them on release instead is a change of this function alone: the
// person's drafts rows (not team) in tx, and their copies in info@'s Drafts
// deleted through Graph after the commit (an outbox, like address_notices;
// a draft that may have gone, its send not failed, is a sent copy and
// stays).
func releaseDrafts(context.Context, pgx.Tx, string) error {
	return nil
}

// NoticeKey is the Idempotency-Key of the notice of address's transition
// (NoticeActive, NoticeReleased) in the stretch period: the address, the
// transition and its version. A retry sends the same key; SkyNotify sends
// it once.
func NoticeKey(address, kind string, period int64) string {
	return fmt.Sprintf("skymail:%s:%s:%d", address, kind, period)
}

// enqueueNotice queues the notice of address's transition to owner. The
// same transition queued again (it cannot be: a stretch opens and closes
// once) changes nothing.
func enqueueNotice(ctx context.Context, tx pgx.Tx, kind, address, owner string, period int64, now time.Time) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO address_notices (idempotency_key, kind, address, owner_sub, created_at, next_attempt_at)
		VALUES ($1, $2, $3, $4, $5, $5)
		ON CONFLICT (idempotency_key) DO NOTHING`,
		NoticeKey(address, kind, period), kind, address, owner, now)
	return err
}

// The answers a release question takes: YK's (release, keep) and
// SkyMail's own when it closes one (the owner came back to YK; the address
// was released another way).
const (
	AnswerRelease         = "release"
	AnswerKeep            = "keep"
	AnswerReturnedToYK    = "returned_to_yk"
	AnswerAddressReleased = "address_released"
)

// closeQuestion closes address's open release question, if it has one, as
// SkyMail (answer is AnswerReturnedToYK or AnswerAddressReleased), writes
// its audit line and says whether there was one.
func closeQuestion(ctx context.Context, tx pgx.Tx, address, answer string, now time.Time) (bool, error) {
	var id int64
	err := tx.QueryRow(ctx, `
		UPDATE release_questions SET answered_at = greatest($2, opened_at), answer = $3
		WHERE address = $1 AND answered_at IS NULL
		RETURNING id`, address, now, answer).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionQuestionClosed, Target: address,
		Details: map[string]any{"question": id, "reason": answer}})
}
