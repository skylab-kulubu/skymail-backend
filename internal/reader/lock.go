// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/database/bounce_reader.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package reader

import (
	"context"
	"fmt"
)

// LockName names the session advisory lock a poll holds
// (hashtextextended(LockName, 0)): with several tasks, one reads at a time.
const LockName = "skymail-backend reader"

// WithLock runs fn holding the reader's advisory lock, on a connection of
// its own; ran is false (and fn not run) when another process holds it. The
// lock goes with the connection if the process dies.
func (s *Store) WithLock(ctx context.Context, fn func(context.Context) error) (ran bool, err error) {
	conn, err := s.db.Acquire(ctx)
	if err != nil {
		return false, fmt.Errorf("reader lock: %w", err)
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, LockName).Scan(&locked); err != nil {
		return false, fmt.Errorf("reader lock: %w", err)
	}
	if !locked {
		return false, nil
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, LockName)
	}()
	return true, fn(ctx)
}
