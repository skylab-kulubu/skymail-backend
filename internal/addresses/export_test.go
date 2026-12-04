package addresses

import (
	"context"
	"time"
)

// Assign gives address to owner without asking whether they may have one:
// the store's tests, which are about the address's states, not core's
// answer. Production code has only AssignMember.
func (s *Store) Assign(ctx context.Context, actor, address, owner string, now time.Time) (Address, error) {
	return s.assign(ctx, actor, address, owner, nil, now)
}

// ConfirmExchange is ConfirmMember without core's answer, for the same
// tests.
func (s *Store) ConfirmExchange(ctx context.Context, actor, address string, now time.Time) (Address, error) {
	return s.confirm(ctx, actor, address, "", nil, now)
}
