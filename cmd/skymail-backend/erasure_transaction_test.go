package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/coreevents"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
)

type draftStateReply string

func (s draftStateReply) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet {
		return nil, errors.New("unexpected write")
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(s))), Request: r}, nil
}

// One connection for consumed_events must suffice. The draft's session
// lock and local transaction use the bounded preparation pool.
func TestErasureSmallPoolAndDraftProgress(t *testing.T) {
	f := newTeamFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := f.db.Pool.Config()
	cfg.MaxConns, cfg.MinConns, cfg.MinIdleConns = 1, 0, 0
	main, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer main.Close()
	side, err := erasurePool(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer side.Close()
	if side.Config().MaxConns != 2 || side.Config().MinConns != 0 || side.Config().MinIdleConns != 0 || main.Config().MaxConns != 1 {
		t.Fatal("unbounded preparation pool")
	}
	draft := func() {
		a := f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"subject": "sample", "body": map[string]string{"content_type": "html", "content": "<p>example</p>"}})
		f.want(a, 201, "")
	}
	draft()
	newDrafts := func(client *graph.Client) *send.Service {
		return send.NewService(send.NewStore(side), client, addresses.Mailbox, testLimits, time.Now, send.WithLogger(zerolog.Nop()))
	}
	count := func() int { return f.count(`SELECT count(*) FROM drafts WHERE owner_sub=$1`, subYK) }
	for _, body := range []string{`{}`, `{"isDraft":null}`} {
		client := graph.NewClient(fakegraph.BaseURL, graph.StaticToken("fake"), &http.Client{Transport: draftStateReply(body)})
		done, err := newDrafts(client).EraseDrafts(ctx, subYK, nil, time.Now().Add(3*time.Second))
		if !errors.Is(err, send.ErrDraftGraph) || done != (send.ErasedDrafts{}) || count() != 1 {
			t.Fatal("ambiguous draft state discarded a draft")
		}
	}
	failed := errors.New("simulated receipt write failure")
	_, err = newDrafts(f.fake.Graph()).EraseDraftsWithProgress(ctx, subYK, nil, time.Now().Add(3*time.Second), func(context.Context, pgx.Tx, send.ErasedDrafts) error { return failed })
	if !errors.Is(err, failed) || count() != 1 {
		t.Fatal("draft row and count did not roll back together")
	}
	// The mailbox no longer knows the first item. It counts as forgotten.
	// The second one is still present and is deleted exactly once.
	draft()
	var service *erasure.Service
	cmd := erasure.Command{RequestID: uuid.New(), Subject: subYK}
	removals := 0
	client := f.hooked(func(r *http.Request) error {
		if on(r, "/permanentDelete") {
			removals++
			if _, err := service.Erase(ctx, cmd); !errors.Is(err, erasure.ErrInProgress) {
				return errors.New("concurrent HTTP work did not back off")
			}
		}
		return nil
	})
	members := &fakeMembers{said: map[string]core.Member{subYK: {Found: true, Erasing: true}}}
	service = erasure.NewService(side, members, newDrafts(client), time.Now, zerolog.Nop()).WithEventTransactions(main)
	h := coreevents.NewHandler(nil, nil, nil).WithErasure(service, replyOutbox(), 15*time.Second, nil)
	data, _ := json.Marshal(map[string]any{"request_id": cmd.RequestID, "sub": subYK})
	e := events.Event{Type: coreevents.TypeErasureRequested, DataSchema: "tag:yildizskylab.com,2026:schema:core.account.erasure_requested:1",
		Source: coreevents.Source, ID: "0193a1b2-0000-7000-8000-000000000008", Data: data}
	_, err = events.NewPostgres(main).Consume(ctx, coreevents.Queue, e.Source, e.ID, func(tx pgx.Tx) error { return h.Handle(ctx, tx, e) })
	if err != nil {
		t.Fatal(err)
	}
	r, err := service.Erase(ctx, cmd)
	if err != nil || removals != 1 || count() != 0 || r.Counts["drafts_forgotten"] != 1 || r.Counts["drafts_deleted_from_mailbox"] != 1 ||
		f.count("SELECT count(*) FROM account_erasure_replies") != 1 {
		t.Fatal("expected one completed receipt and one reply")
	}
	backlog := replyBacklog(main, false)
	pending, err := backlog.Pending(ctx, time.Now())
	if err != nil || backlog.Active || pending.Count["erasure_completed"] != 1 {
		t.Fatal("the disabled relay must still report its pending reply")
	}
}
