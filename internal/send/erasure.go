package send

import (
	"context"
	"errors"
	"fmt"
	"time"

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
// it may have gone), each forgotten once it is gone. It starts no draft
// after deadline (the wall clock's: a time budget, not a record's time):
// ErrDraftsLeft, with what it did. A Graph failure stops it too and is
// returned (what it did before is done).
func (s *Service) EraseDrafts(ctx context.Context, sub string, addresses []string, deadline time.Time) (ErasedDrafts, error) {
	var out ErasedDrafts
	rows, err := s.store.db.Query(ctx, `SELECT d.id, d.team `+draftFrom+`
		WHERE ((d.owner_sub = $1 AND NOT d.team) OR (d.team AND d.from_address = ANY($2)))
			AND (d.send_id IS NULL OR s.state = 'failed')
		ORDER BY d.id`, sub, addresses)
	if err != nil {
		return out, err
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
			return out, err
		}
		list = append(list, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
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
		deleted, err := s.eraseDraft(ctx, owner, p.id, deadline)
		if err != nil {
			return out, err
		}
		if deleted {
			out.Deleted++
		} else {
			out.Forgotten++
		}
	}
	return out, nil
}

// eraseDraft deletes owner's draft id from info@ and forgets it (deleted),
// or only forgets it when info@ has it no more or not as a draft. One whose
// send began meanwhile is left for the erasure's transaction to forget.
func (s *Service) eraseDraft(ctx context.Context, owner string, id int64, deadline time.Time) (bool, error) {
	lctx, cancel := context.WithDeadline(ctx, deadline)
	unlock, err := s.store.LockDraft(lctx, id)
	cancel()
	if errors.Is(err, ErrDraftBusy) {
		return false, ErrDraftsLeft
	}
	if err != nil {
		return false, err
	}
	defer unlock()
	d, err := s.store.Draft(ctx, owner, id, true)
	if errors.Is(err, ErrDraftNotFound) || (err == nil && d.sent) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	m, err := s.graph.DraftState(ctx, s.mailbox, d.graphID)
	switch {
	case errors.Is(err, graph.ErrGone):
		return false, s.store.deleteDraft(ctx, d, audit.System)
	case err != nil:
		s.logger.Warn().Str("event", "erasure_draft_failed").Str("error", reader.FailureClass(err)).Msg("Graph did not answer for a draft of an erased account")
		return false, fmt.Errorf("%w: %w", ErrDraftGraph, err)
	case m.IsDraft == nil || !*m.IsDraft:
		return false, s.store.deleteDraft(ctx, d, audit.System)
	}
	if err := s.graph.DeleteMessage(ctx, s.mailbox, d.graphID); err != nil {
		s.logger.Warn().Str("event", "erasure_draft_failed").Str("error", reader.FailureClass(err)).Msg("Graph did not delete a draft of an erased account")
		return false, fmt.Errorf("%w: %w", ErrDraftGraph, err)
	}
	return true, s.store.deleteDraft(ctx, d, audit.System)
}
