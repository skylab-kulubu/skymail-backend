package erasure_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/accessgate"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

const (
	person = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	yk     = "11111111-1111-4111-8111-111111111111"
)

var t0 = time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)

// coreSays answers m for everyone, or err.
type coreSays struct {
	m     core.Member
	err   error
	asked int
}

func (c *coreSays) Resolve(_ context.Context, subs []string) ([]core.Member, error) {
	c.asked++
	if c.err != nil {
		return nil, c.err
	}
	out := make([]core.Member, len(subs))
	for i, s := range subs {
		out[i] = c.m
		out[i].Sub = s
	}
	return out, nil
}

// drafts answers its turns in order: what was deleted and the error.
type drafts struct {
	db    *pgxpool.Pool
	turns []struct {
		done send.ErasedDrafts
		err  error
	}
	asked     int
	addresses []string
}

func (d *drafts) EraseDraftsWithProgress(ctx context.Context, _ string, owned []string, deadline time.Time, record send.RecordDrafts) (send.ErasedDrafts, error) {
	d.addresses = owned
	if deadline.Sub(time.Now()) > erasure.RequestBudget || deadline.Before(time.Now()) {
		return send.ErasedDrafts{}, errors.New("the budget is not the wall clock's")
	}
	if d.asked >= len(d.turns) {
		return send.ErasedDrafts{}, nil
	}
	t := d.turns[d.asked]
	d.asked++
	if t.done.Deleted+t.done.Forgotten > 0 {
		if err := pgx.BeginFunc(ctx, d.db, func(tx pgx.Tx) error { return record(ctx, tx, t.done) }); err != nil {
			return t.done, err
		}
	}
	return t.done, t.err
}

func (d *drafts) then(done send.ErasedDrafts, err error) *drafts {
	d.turns = append(d.turns, struct {
		done send.ErasedDrafts
		err  error
	}{done, err})
	return d
}

// deadlineDrafts records the deadline it was given and stops the erasure.
type deadlineDrafts struct{ deadline time.Time }

func (d *deadlineDrafts) EraseDraftsWithProgress(_ context.Context, _ string, _ []string, deadline time.Time, _ send.RecordDrafts) (send.ErasedDrafts, error) {
	d.deadline = deadline
	return send.ErasedDrafts{}, send.ErrNoGraph
}

func TestErase(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store := addresses.NewStore(db.Pool)
	member := addresses.Membership{Found: true, Member: true, Enabled: true}
	if _, err := store.AssignMember(ctx, yk, "ad.soyad@yildizskylab.com", person, member, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConfirmMember(ctx, yk, "ad.soyad@yildizskylab.com", person, member, t0); err != nil {
		t.Fatal(err)
	}
	erasing := &coreSays{m: core.Member{Found: true, Erasing: true}}
	now := func() time.Time { return t0.Add(time.Hour) }
	service := func(c erasure.Resolver, d erasure.Drafts) *erasure.Service {
		if f, ok := d.(*drafts); ok {
			f.db = db.Pool
		}
		return erasure.NewService(db.Pool, c, d, now, zerolog.Nop())
	}
	receipt := func(id uuid.UUID) (completed bool, deleted int64) {
		t.Helper()
		err := db.Pool.QueryRow(ctx, `SELECT completed_at IS NOT NULL, coalesce((counts ->> 'drafts_deleted_from_mailbox')::bigint, 0)
			FROM account_erasure_receipts WHERE request_id = $1`, id).Scan(&completed, &deleted)
		if err != nil {
			t.Fatal(err)
		}
		return completed, deleted
	}

	t.Run("core must be erasing the person, or know them no more", func(t *testing.T) {
		id := uuid.New()
		for _, c := range []struct {
			core erasure.Resolver
			want error
		}{
			{&coreSays{m: core.Member{Found: true, Member: true, Enabled: true}}, erasure.ErrSubjectNotBlocked},
			// Disabled is not erasing: a sign-in turned off keeps everything.
			{&coreSays{m: core.Member{Found: true, Member: true}}, erasure.ErrSubjectNotBlocked},
			{&coreSays{err: &core.StatusError{Status: 503}}, erasure.ErrSubjectUnverifiable},
			{nil, erasure.ErrCoreNotConfigured},
		} {
			if _, err := service(c.core, nil).Erase(ctx, erasure.Command{RequestID: id, Subject: person}); !errors.Is(err, c.want) {
				t.Fatalf("%v, want %v", err, c.want)
			}
		}
		var n int
		_ = db.Pool.QueryRow(ctx, `SELECT count(*) FROM addresses WHERE owner_sub = $1 AND state = 'active'`, person).Scan(&n)
		if n != 1 {
			t.Fatal("erased without core's word")
		}
		if blocked, err := accessgate.NewStore(db.Pool).Blocked(ctx, person); err != nil || blocked {
			t.Fatalf("blocked without core's word: %v %v", blocked, err)
		}
		if errors.Is(erasure.ErrCoreNotConfigured, erasure.ErrSubjectNotBlocked) || !errors.Is(erasure.ErrCoreNotConfigured, erasure.ErrSubjectUnverifiable) {
			t.Fatal("ErrCoreNotConfigured")
		}
	})

	t.Run("the request's time gone before core is asked: 202, nothing done", func(t *testing.T) {
		id := uuid.New()
		c := &coreSays{m: core.Member{Found: true, Erasing: true}}
		d := &drafts{}
		_, err := service(c, d).Erase(ctx, erasure.Command{RequestID: id, Subject: person, Deadline: time.Now().Add(-time.Second)})
		if !errors.Is(err, erasure.ErrInProgress) || c.asked != 0 || d.asked != 0 {
			t.Fatalf("%v, core asked %d, drafts %d", err, c.asked, d.asked)
		}
		// The drafts' deadline is the command's, a second before it.
		deadline := time.Now().Add(5 * time.Second)
		seen := &deadlineDrafts{}
		if _, err := service(c, seen).Erase(ctx, erasure.Command{RequestID: id, Subject: person, Deadline: deadline}); err == nil {
			t.Fatal("the fake does not finish")
		}
		if !seen.deadline.Equal(deadline.Add(-time.Second)) {
			t.Fatalf("drafts' deadline %v, command's %v", seen.deadline, deadline)
		}
	})

	t.Run("info@ down: nothing done but the drafts already gone, counted", func(t *testing.T) {
		id := uuid.New()
		d := (&drafts{}).then(send.ErasedDrafts{Deleted: 1}, fmt.Errorf("%w: graph: 503", send.ErrDraftGraph))
		if _, err := service(erasing, d).Erase(ctx, erasure.Command{RequestID: id, Subject: person}); !errors.Is(err, erasure.ErrMailboxUnavailable) {
			t.Fatalf("%v", err)
		}
		if len(d.addresses) != 1 || d.addresses[0] != "ad.soyad@yildizskylab.com" {
			t.Fatalf("drafts asked for %v", d.addresses)
		}
		// The person was blocked on /v1 before the first draft went
		// (accessgate), and stays blocked while the erasure goes on.
		var source string
		if err := db.Pool.QueryRow(ctx, `SELECT source FROM account_blocks WHERE sub_digest = $1`, accessgate.Digest(person)).Scan(&source); err != nil || source != accessgate.SourceErasureCommand {
			t.Fatalf("block %q %v", source, err)
		}
		if completed, deleted := receipt(id); completed || deleted != 1 {
			t.Fatalf("receipt %v %d", completed, deleted)
		}
		noGraph := (&drafts{}).then(send.ErasedDrafts{}, send.ErrNoGraph)
		if _, err := service(erasing, noGraph).Erase(ctx, erasure.Command{RequestID: id, Subject: person}); !errors.Is(err, erasure.ErrMailboxUnavailable) {
			t.Fatalf("no Graph: %v", err)
		}
	})

	t.Run("drafts left: in progress, then complete with every count", func(t *testing.T) {
		id := uuid.New()
		d := (&drafts{}).then(send.ErasedDrafts{Deleted: 2, Forgotten: 1}, send.ErrDraftsLeft).then(send.ErasedDrafts{Deleted: 3}, nil)
		s := service(erasing, d)
		if _, err := s.Erase(ctx, erasure.Command{RequestID: id, Subject: person}); !errors.Is(err, erasure.ErrInProgress) {
			t.Fatalf("%v", err)
		}
		if completed, deleted := receipt(id); completed || deleted != 2 {
			t.Fatalf("receipt %v %d", completed, deleted)
		}
		r, err := s.Erase(ctx, erasure.Command{RequestID: id, Subject: person})
		if err != nil {
			t.Fatal(err)
		}
		if r.Counts["drafts_deleted_from_mailbox"] != 5 || r.Counts["drafts_forgotten"] != 1 || r.Counts["addresses_released"] != 1 ||
			!r.CompletedAt.Equal(now()) || r.RequestID != id {
			t.Fatalf("%+v", r)
		}
		// A repeat is the receipt: core is not asked, nothing is done again.
		asked := erasing.asked
		again, err := service(nil, (&drafts{}).then(send.ErasedDrafts{}, errors.New("must not run"))).Erase(ctx, erasure.Command{RequestID: id, Subject: person})
		if err != nil || erasing.asked != asked || again.Counts["drafts_deleted_from_mailbox"] != 5 || !again.CompletedAt.Equal(r.CompletedAt) {
			t.Fatalf("repeat %+v %v", again, err)
		}
	})

	t.Run("every count is a known snake_case key", func(t *testing.T) {
		if len(erasure.CountKeys) > 32 {
			t.Fatal("more than 32 counts")
		}
		for _, k := range erasure.CountKeys {
			for _, r := range k {
				if (r < 'a' || r > 'z') && r != '_' {
					t.Fatalf("%q", k)
				}
			}
		}
	})
}
