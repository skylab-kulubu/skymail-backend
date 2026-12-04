package addresses

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Held is an address a person holds: pending or active.
type Held struct {
	Address string
	State   string
}

// Held is the pending or active address of each of subs that has one
// (a person has at most one), by subject.
func (s *Store) Held(ctx context.Context, subs []string) (map[string]Held, error) {
	out := map[string]Held{}
	if len(subs) == 0 {
		return out, nil
	}
	rows, err := s.db.Query(ctx, `SELECT owner_sub, address, state FROM addresses
		WHERE owner_sub = ANY($1) AND state IN ('pending', 'active')`, subs)
	if err != nil {
		return nil, err
	}
	var sub string
	var h Held
	_, err = pgx.ForEachRow(rows, []any{&sub, &h.Address, &h.State}, func() error {
		out[sub] = h
		return nil
	})
	return out, err
}
