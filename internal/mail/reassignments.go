package mail

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// The states a reassignment's list keeps (ReassignmentFilter.State).
const (
	ReassignmentsOpen    = "open"
	ReassignmentsRevoked = "revoked"
)

// MaxReassignments is the most reassignments one list answers.
const MaxReassignments = 100

// ReassignmentFilter narrows the list of reassignments: by the leaver, the
// successor, open (not revoked) or revoked; empty fields keep every one.
type ReassignmentFilter struct {
	FromSub string
	ToSub   string
	State   string
	Limit   int
}

// ReassignmentRecord is a leaver's mail given to a successor (POST
// /v1/team/reassign), and whether it was taken back.
type ReassignmentRecord struct {
	ID int64 `json:"id" example:"3"`
	// The leaver and the successor.
	FromSub string `json:"from_sub" example:"6f1c2b0e-8a52-4a3e-9d0e-1f2a3b4c5d6e"`
	ToSub   string `json:"to_sub" example:"0b7d3c1a-2e4f-4a6b-8c9d-0e1f2a3b4c5d"`
	// The successor's active address it was given to.
	ToAddress string `json:"to_address" example:"kagan.kivanc@yildizskylab.com"`
	// The YK member who gave it, and when; null by: SkyMail itself, or
	// Silinmiş kullanıcı's subject after their account erasure.
	AssignedBy *string   `json:"assigned_by"`
	AssignedAt time.Time `json:"assigned_at"`
	// Who took it back, and when; null while it is open.
	RevokedBy *string    `json:"revoked_by"`
	RevokedAt *time.Time `json:"revoked_at"`
	// How many messages it still gives the successor (0 once revoked).
	Messages int `json:"messages" example:"42"`
}

// Reassignments lists the reassignments f keeps, newest first, at most
// f.Limit (1 to MaxReassignments).
func (s *Store) Reassignments(ctx context.Context, f ReassignmentFilter) ([]ReassignmentRecord, error) {
	limit := f.Limit
	if limit < 1 || limit > MaxReassignments {
		limit = MaxReassignments
	}
	rows, err := s.db.Query(ctx, `
		SELECT r.id, r.from_sub, r.to_sub, r.address, r.assigned_by, r.assigned_at, r.revoked_by, r.revoked_at,
			(SELECT count(*) FROM assignments g WHERE g.reassignment_id = r.id)
		FROM reassignments r
		WHERE ($1 = '' OR r.from_sub = $1) AND ($2 = '' OR r.to_sub = $2)
			AND ($3 = '' OR ($3 = 'open') = (r.revoked_at IS NULL))
		ORDER BY r.assigned_at DESC, r.id DESC
		LIMIT $4`, f.FromSub, f.ToSub, f.State, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ReassignmentRecord, error) {
		var r ReassignmentRecord
		err := row.Scan(&r.ID, &r.FromSub, &r.ToSub, &r.ToAddress, &r.AssignedBy, &r.AssignedAt, &r.RevokedBy, &r.RevokedAt, &r.Messages)
		r.AssignedAt = r.AssignedAt.UTC()
		if r.RevokedAt != nil {
			at := r.RevokedAt.UTC()
			r.RevokedAt = &at
		}
		return r, err
	})
	if out == nil {
		out = []ReassignmentRecord{}
	}
	return out, err
}
