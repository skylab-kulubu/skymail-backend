package coreevents

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skykit-go/events/outbox"
	"github.com/skylab-kulubu/skymail-backend/internal/accessgate"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

type fakeErasing struct {
	db               *pgxpool.Pool
	erasing          bool
	resolves, drafts int
}

func (f *fakeErasing) Resolve(_ context.Context, subs []string) ([]core.Member, error) {
	f.resolves++
	return []core.Member{{Sub: subs[0], Found: true, Erasing: f.erasing}}, nil
}
func (f *fakeErasing) EraseDraftsWithProgress(ctx context.Context, _ string, _ []string, _ time.Time, record send.RecordDrafts) (send.ErasedDrafts, error) {
	f.drafts++
	if f.drafts == 1 {
		done := send.ErasedDrafts{Deleted: 2}
		if err := pgx.BeginFunc(ctx, f.db, func(tx pgx.Tx) error { return record(ctx, tx, done) }); err != nil {
			return done, err
		}
		return done, send.ErrDraftsLeft
	}
	return send.ErasedDrafts{}, nil
}

func TestErasureTransaction(t *testing.T) {
	ctx := context.Background()
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(ctx, db.URL); err != nil {
		t.Fatal(err)
	}
	box, err := outbox.New(ReplyTable)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeErasing{db: db.Pool}
	s := erasure.NewService(db.Pool, f, f, time.Now, zerolog.Nop()).WithEventTransactions(db.Pool)
	h := NewHandler(nil, nil, nil).WithErasure(s, box, 30*time.Second, nil)
	store := events.NewPostgres(db.Pool)
	e := requestEvent()
	rollback := errors.New("simulated failure before commit")
	deliver := func(fail bool) (bool, error) {
		return store.Consume(ctx, Queue, e.Source, e.ID, func(tx pgx.Tx) error {
			if err := h.Handle(ctx, tx, e); err != nil {
				return err
			}
			if fail {
				return rollback
			}
			return nil
		})
	}
	check := func(block bool, complete, progress, received, replies int) {
		t.Helper()
		var c, p, r, o int
		err := db.Pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM account_erasure_receipts WHERE completed_at IS NOT NULL),
		(SELECT count(*) FROM account_erasure_receipts WHERE completed_at IS NULL AND counts->>'drafts_deleted_from_mailbox'='2'),
		(SELECT count(*) FROM consumed_events), (SELECT count(*) FROM account_erasure_replies)`).Scan(&c, &p, &r, &o)
		if err != nil {
			t.Fatal(err)
		}
		b, err := accessgate.NewStore(db.Pool).Blocked(ctx, sampleSubject)
		if err != nil || b != block || c != complete || p != progress || r != received || o != replies {
			t.Fatalf("block=%v receipts=%d progress=%d deliveries=%d replies=%d", b, c, p, r, o)
		}
	}
	if _, err := deliver(false); err == nil || events.IsPermanent(err) {
		t.Fatal("active account must retry")
	}
	check(false, 0, 0, 0, 0)
	f.erasing = true
	if _, err := deliver(false); !errors.Is(err, erasure.ErrInProgress) {
		t.Fatal("expected partial work")
	}
	check(true, 0, 1, 0, 0)
	if _, err := deliver(true); !errors.Is(err, rollback) {
		t.Fatal("could not simulate a rollback")
	}
	check(true, 0, 1, 0, 0)
	if dup, err := deliver(false); err != nil || dup {
		t.Fatal("event did not complete")
	}
	check(true, 1, 0, 1, 1)
	attempts := f.resolves
	if dup, err := deliver(false); err != nil || !dup || f.resolves != attempts {
		t.Fatal("duplicate was processed")
	}
	check(true, 1, 0, 1, 1)
	http, err := s.Erase(ctx, erasure.Command{RequestID: uuid.MustParse(sampleRequest), Subject: sampleSubject})
	if err != nil || f.resolves != attempts || http.Counts["drafts_deleted_from_mailbox"] != 2 {
		t.Fatal("HTTP must return the first receipt")
	}
	e.ID = "0193a1b2-0000-7000-8000-000000000009"
	before := f.drafts
	f.erasing = false
	if _, err := deliver(false); err == nil || events.IsPermanent(err) {
		t.Fatal("a repeated event still requires core confirmation")
	}
	check(true, 1, 0, 1, 1)
	f.erasing = true
	if dup, err := deliver(false); err != nil || dup || f.drafts != before {
		t.Fatal("redispatch must reply from receipt")
	}
	check(true, 1, 0, 2, 2)
	var body []byte
	if err := db.Pool.QueryRow(ctx, `SELECT body FROM account_erasure_replies WHERE id=$1`, "e5a834a9-37a6-5a43-8e19-4ee50565152f").Scan(&body); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Data struct {
			CompletedAt time.Time `json:"completed_at"`
			Counts      map[string]int64
		}
	}
	if json.Unmarshal(body, &got) != nil || !maps.Equal(got.Data.Counts, http.Counts) || !got.Data.CompletedAt.Equal(http.CompletedAt) {
		t.Fatal("receipt and reply differ")
	}
	// HTTP can be first, too. No draft work is repeated, and no relay is
	// needed to persist the reply.
	request := uuid.New()
	if _, err := s.Erase(ctx, erasure.Command{RequestID: request, Subject: sampleSubject}); err != nil {
		t.Fatal(err)
	}
	check(true, 2, 0, 2, 2)
	before = f.drafts
	e.ID = "0193a1b2-0000-7000-8000-000000000010"
	e.Data, _ = json.Marshal(map[string]any{"request_id": request, "sub": sampleSubject})
	if dup, err := deliver(false); err != nil || dup || f.drafts != before {
		t.Fatal("event ignored the HTTP receipt")
	}
	check(true, 2, 0, 3, 3)

	down, err := os.ReadFile("../../db/migrations/20261212223000_account_erasure_replies.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, string(down)); err == nil {
		t.Fatal("removed pending replies")
	}
	check(true, 2, 0, 3, 3)
	if _, err := db.Pool.Exec(ctx, "DELETE FROM account_erasure_replies"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, string(down)); err != nil {
		t.Fatal(err)
	}
}
