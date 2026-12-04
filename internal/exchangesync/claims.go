package exchangesync

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
)

var (
	// ErrCommandUnknown: no exchange_commands row has the id.
	ErrCommandUnknown = errors.New("exchange command unknown")
	// ErrCommandGone: the command is not live any more: answered
	// (succeeded, failed), taken back (superseded) or out of date (expired,
	// or its expires_at passed while it waits for the sweeper).
	ErrCommandGone = errors.New("exchange command no longer live")
)

// Claims are the commands' records the Exchange worker reads (the claim
// check, e-skylab ADR 0104: GET /v1/exchange-commands/{id}). Only a live
// command answers: the worker never learns an address it is not asked to
// set or take off now.
type Claims struct {
	db  *pgxpool.Pool
	now func() time.Time
}

// NewClaims reads the records from db.
func NewClaims(db *pgxpool.Pool, now func() time.Time) *Claims {
	return &Claims{db: db, now: now}
}

// Claim is command id's record and its expiry while the command is live
// (pending or published, before expires_at): ErrCommandUnknown or
// ErrCommandGone otherwise.
func (c *Claims) Claim(ctx context.Context, id uuid.UUID) (exchangecmd.Claim, time.Time, error) {
	var claim exchangecmd.Claim
	var state string
	var expires time.Time
	err := c.db.QueryRow(ctx, `SELECT operation, address, version, state, expires_at FROM exchange_commands WHERE id = $1`, id).
		Scan(&claim.Operation, &claim.Address, &claim.Version, &state, &expires)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return exchangecmd.Claim{}, time.Time{}, ErrCommandUnknown
	case err != nil:
		return exchangecmd.Claim{}, time.Time{}, err
	}
	if (state != "pending" && state != "published") || !c.now().Before(expires) {
		return exchangecmd.Claim{}, time.Time{}, ErrCommandGone
	}
	claim.ID = id
	return claim, expires.UTC(), nil
}
