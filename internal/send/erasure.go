package send

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

// Account erasure (ticket 20, the comments of tickets 17 and 41): the
// person's drafts go from info@'s Drafts, their own and the team's written
// from one of their club addresses (no one could send those any more: only
// the address's owner sends from it). A draft whose send may have gone out
// (its send not failed) is the sent copy in info@ and stays there; the
// erasure only forgets its row, in its own transaction.

// ErasedDrafts are what EraseDrafts did.
type ErasedDrafts struct {
	// Deleted from info@'s Drafts, and forgotten.
	Deleted int
	// Forgotten only: gone from info@ already, or no longer a draft there
	// (sent meanwhile: a sent copy, never deleted).
	Forgotten int
}

// ErrDraftsLeft says EraseDrafts stopped at its deadline, or at a draft
// another change still holds: what it did is done; the next call goes on.
var ErrDraftsLeft = errors.New("send: drafts of the erased account are left")

// ErrNoGraph says there are drafts to delete from info@ and no Graph client
// to do it with.
var ErrNoGraph = errors.New("send: no Graph client to delete drafts with")

// ErrDraftGraph marks Graph not answering for, or not deleting, a draft of
// an erased account (the cause is wrapped; it names no address).
var ErrDraftGraph = errors.New("send: Graph failed on a draft of an erased account")

// EraseDrafts deletes from info@ the drafts an account erasure takes: sub's
// own, and the team's whose from address is one of addresses (the person's
// club addresses), one at a time under each draft's lock, as DiscardDraft
// deletes one (deleted only while info@ says it is a draft and no send of
// it may have gone), each forgotten once it is gone. deadline is the wall
// clock's (a time budget, not a record's time): no draft is started after
// it, and every call to Graph and the database ends by it; then it answers
// ErrDraftsLeft with what it did. A Graph failure stops it too and is
// returned (what it did before is done). A draft whose send began meanwhile
// is left to the erasure's transaction and counted nowhere here.
func (s *Service) EraseDrafts(ctx context.Context, sub string, addresses []string, deadline time.Time) (ErasedDrafts, error) {
	return s.EraseDraftsWithProgress(ctx, sub, addresses, deadline, nil)
}

// RecordDrafts saves the count in the same transaction that forgets the
// local draft. A failed write leaves that row available to the next attempt.
type RecordDrafts func(context.Context, pgx.Tx, ErasedDrafts) error

func (s *Service) EraseDraftsWithProgress(ctx context.Context, sub string, addresses []string, deadline time.Time, record RecordDrafts) (ErasedDrafts, error) {
	var out ErasedDrafts
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	rows, err := s.store.db.Query(ctx, `SELECT d.id, d.team `+draftFrom+`
		WHERE ((d.owner_sub = $1 AND NOT d.team) OR (d.team AND d.from_address = ANY($2)))
			AND (d.send_id IS NULL OR s.state = 'failed')
		ORDER BY d.id`, sub, addresses)
	if err != nil {
		return out, outOfTime(err)
	}
	type pending struct {
		id   int64
		team bool
	}
	var list []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.team); err != nil {
			rows.Close()
			return out, outOfTime(err)
		}
		list = append(list, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, outOfTime(err)
	}
	if len(list) == 0 {
		return out, nil
	}
	if s.graph == nil {
		return out, ErrNoGraph
	}
	for _, p := range list {
		if !time.Now().Before(deadline) {
			return out, ErrDraftsLeft
		}
		owner := sub
		if p.team {
			owner = TeamOwner
		}
		outcome, err := s.eraseDraft(ctx, owner, p.id, record)
		if err != nil {
			return out, outOfTime(err)
		}
		switch outcome {
		case draftDeleted:
			out.Deleted++
		case draftForgotten:
			out.Forgotten++
		}
	}
	return out, nil
}

// outOfTime is err, or ErrDraftsLeft when it is the deadline's.
func outOfTime(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDraftBusy) {
		return ErrDraftsLeft
	}
	return err
}

// What eraseDraft did to a draft.
type draftOutcome int

const (
	// draftSkipped: gone from the table meanwhile, or its send began
	// meanwhile (the erasure's transaction forgets its row and counts it).
	draftSkipped draftOutcome = iota
	// draftDeleted: deleted from info@ for good, and forgotten.
	draftDeleted
	// draftForgotten: info@ had it no more, or not as a draft: forgotten.
	draftForgotten
)

// eraseDraft deletes owner's draft id from info@ for good and forgets it,
// or only forgets it when info@ has it no more or not as a draft.
func (s *Service) eraseDraft(ctx context.Context, owner string, id int64, record RecordDrafts) (draftOutcome, error) {
	unlock, err := s.store.LockDraft(ctx, id)
	if err != nil {
		return draftSkipped, err
	}
	defer unlock()
	d, err := s.store.Draft(ctx, owner, id, true)
	if errors.Is(err, ErrDraftNotFound) || (err == nil && d.sent) {
		return draftSkipped, nil
	}
	if err != nil {
		return draftSkipped, err
	}
	forget := func(outcome draftOutcome) (draftOutcome, error) {
		err := pgx.BeginFunc(ctx, s.store.db, func(tx pgx.Tx) error {
			if err := deleteDraftIn(ctx, tx, d, audit.System); err != nil || record == nil {
				return err
			}
			if outcome == draftDeleted {
				return record(ctx, tx, ErasedDrafts{Deleted: 1})
			}
			return record(ctx, tx, ErasedDrafts{Forgotten: 1})
		})
		return outcome, err
	}
	m, err := s.graph.DraftState(ctx, s.mailbox, d.graphID)
	switch {
	case errors.Is(err, graph.ErrGone):
		return forget(draftForgotten)
	case err != nil:
		return draftSkipped, s.graphFailed(ctx, err, "Graph did not answer for a draft of an erased account")
	case m.IsDraft == nil:
		// Missing state cannot establish that the item is a sent copy.
		return draftSkipped, ErrDraftGraph
	case !*m.IsDraft:
		return forget(draftForgotten)
	}
	if err := s.graph.DeleteDraft(ctx, s.mailbox, d.graphID); err != nil {
		return draftSkipped, s.graphFailed(ctx, err, "Graph did not delete a draft of an erased account")
	}
	return forget(draftDeleted)
}

// graphFailed is Graph's failure on a draft of an erased account: the
// deadline's (ErrDraftsLeft, through outOfTime), or ErrDraftGraph.
func (s *Service) graphFailed(ctx context.Context, err error, message string) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	s.logger.Warn().Ctx(ctx).Str("event", "erasure_draft_failed").Str("error", reader.FailureClass(err)).Msg(message)
	return fmt.Errorf("%w: %w", ErrDraftGraph, err)
}
