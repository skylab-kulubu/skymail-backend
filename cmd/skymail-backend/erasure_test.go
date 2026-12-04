package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
	"github.com/skylab-kulubu/skymail-backend/internal/erasuretoken"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
)

// erasureTokens stands in for the realm's keys: core-erasure's token is
// "Bearer core-erasure"; a person's (any other bearer) is refused as the
// verifier refuses it.
type erasureTokens struct{}

func (erasureTokens) Verify(_ context.Context, authorization string) (erasuretoken.Caller, error) {
	switch authorization {
	case "Bearer core-erasure":
		return erasuretoken.Caller{Subject: "0c0e0000-0000-4000-8000-000000000001", ClientID: erasuretoken.CallerClientID}, nil
	case "":
		return erasuretoken.Caller{}, erasuretoken.ErrUnauthorized
	}
	return erasuretoken.Caller{}, erasuretoken.ErrForbidden
}

// eraseCommand is core's command for sub under request.
func eraseCommand(request, sub string) []byte {
	raw, _ := json.Marshal(map[string]any{"request_id": request, "subject_id": sub,
		"emails": []string{"kagan@std.yildiz.edu.tr", "kagan@example.com"}})
	return raw
}

// erase sends core's command for sub under request to an app with the
// erasure route, core answering as members says.
func (f *teamFixture) erase(members erasure.Resolver, request, sub, bearer string) answer {
	f.t.Helper()
	noWait := graph.WithSleep(func(context.Context, time.Duration) error { return nil })
	return f.eraseWith(f.fake.Graph(noWait), members, request, sub, bearer)
}

// eraseWith is erase with client as Graph.
func (f *teamFixture) eraseWith(client *graph.Client, members erasure.Resolver, request, sub, bearer string) answer {
	f.t.Helper()
	service := f.drafts(client)
	now := func() time.Time { return f.clock }
	app := newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(f.t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		AccountErasure: handlers.NewAccountErasure(erasure.NewService(f.db.Pool, members, service, now, zerolog.New(f.logs)), erasureTokens{}),
	})
	own := f.app
	f.app = app
	defer func() { f.app = own }()
	header := map[string]string{"Content-Type": "application/json"}
	if bearer != "" {
		header["Authorization"] = "Bearer " + bearer
	}
	return f.request("PUT", "/v1/account-erasures/"+request, "", header, eraseCommand(request, sub))
}

// drafts is a send service deleting drafts through client.
func (f *teamFixture) drafts(client *graph.Client) *send.Service {
	return send.NewService(send.NewStore(f.db.Pool), client, addresses.Mailbox, testLimits, func() time.Time { return f.clock },
		send.WithLogger(zerolog.New(f.logs)))
}

// naming are the rows of every table of SkyMail's that still name sub (as
// it is, or as its view person:<sub>), as "table: row".
func (f *teamFixture) naming(sub string) []string {
	f.t.Helper()
	ctx := context.Background()
	rows, err := f.db.Pool.Query(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' AND table_name <> 'schema_migrations' ORDER BY table_name`)
	if err != nil {
		f.t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			f.t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	var out []string
	for _, table := range tables {
		rows, err := f.db.Pool.Query(ctx, fmt.Sprintf(`SELECT row_to_json(t)::text FROM %q t WHERE strpos(row_to_json(t)::text, $1) > 0`, table), sub)
		if err != nil {
			f.t.Fatal(err)
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				f.t.Fatal(err)
			}
			out = append(out, table+": "+row)
		}
		rows.Close()
	}
	return out
}

func TestAccountErasure(t *testing.T) {
	f := newTeamFixture(t)
	ctx := context.Background()
	store := addresses.NewStore(f.db.Pool)
	erasing := &fakeMembers{said: map[string]core.Member{subYK: {Found: true, Erasing: true}}}
	const request = "0b6f2a3e-1111-4222-8333-444455556666"

	// What Kağan (subYK, kagan.kivanc@) has in SkyMail.
	only := f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: kagan}}, Subject: "Yalnız Kağan'a"})
	f.want(f.post(subYK, f.key(), msg(kagan, "Kağan'dan", "dis@example.com")), 202, "")
	f.clock = f.clock.Add(time.Minute)
	f.poll()
	var sentByHim int64
	if err := f.db.Pool.QueryRow(ctx, `SELECT id FROM messages WHERE subject = 'Kağan''dan' AND direction = 'sent'`).Scan(&sentByHim); err != nil {
		t.Fatal(err)
	}
	draft := func(path, sub string, m map[string]any) send.DraftDetail {
		t.Helper()
		a := f.jsonRequest("POST", path, sub, m)
		f.want(a, 201, "")
		return a.draft(t)
	}
	body := func(s string) map[string]string { return map[string]string{"content": "<p>" + s + "</p>"} }
	to := []map[string]string{{"address": "dis@example.com"}}
	own := draft("/v1/me/drafts", subYK, map[string]any{"to": to, "subject": "Kişisel taslak", "body": body("k")})
	gone := draft("/v1/me/drafts", subYK, map[string]any{"to": to, "subject": "Giden taslak", "body": body("g")})
	f.want(f.request("POST", fmt.Sprintf("/v1/me/drafts/%d/send", gone.ID), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 202, "")
	teamFromHim := draft("/v1/team/drafts", subYK, map[string]any{"from": kagan, "to": to, "subject": "Ekipte Kağan'dan", "body": body("e")})
	teamFromInfo := draft("/v1/team/drafts", subYK, map[string]any{"to": to, "subject": "Ekipte info'dan", "body": body("i")})
	others := draft("/v1/team/drafts", subTeamOnly, map[string]any{"to": to, "subject": "Başkasının", "body": body("b")})
	f.want(f.jsonRequest("PUT", "/v1/me/signature", subYK, map[string]string{"html": "<p>Kağan</p>"}), 200, "")
	f.want(f.jsonRequest("PUT", "/v1/me/signature", subUse, map[string]string{"html": "<p>Ayşe</p>"}), 200, "")
	f.want(f.jsonRequest("PUT", "/v1/team/signature", subYK, map[string]string{"html": "<p>SKY LAB</p>"}), 200, "")
	// Given to him, and given by him.
	f.want(f.postJSON(teamPath("/messages/%d/assign", f.mInfo), subTeamOnly, `{"addresses": ["`+kagan+`"]}`), 200, "")
	f.want(f.postJSON(teamPath("/messages/%d/assign", f.mBcc), subYK, `{"addresses": ["`+ayse+`"]}`), 200, "")
	f.want(f.request("POST", teamPath("/messages/%d/star", f.mInfo), subYK, nil, nil), 200, "")
	// A leaver's mail given to him; a reassignment he made and took back.
	if _, err := store.Release(ctx, subTeamOnly, yeniUye, f.clock); err != nil {
		t.Fatal(err)
	}
	f.want(f.postJSON(teamPath("/reassign"), subTeamOnly, `{"from_sub": "`+subMember+`", "to_sub": "`+subYK+`"}`), 200, "")
	if _, err := f.db.Pool.Exec(ctx, `INSERT INTO reassignments (from_sub, to_sub, address, assigned_by, assigned_at, revoked_by, revoked_at)
		VALUES ($1, $2, $3, $4, $5, $4, $5)`, subMember, subUse, yeniUye, subYK, f.clock); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RequestRemoval(ctx, subYK, yeniUye, f.clock); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Pool.Exec(ctx, `INSERT INTO release_questions (address, owner_sub, opened_at, answered_by, answered_at, answer)
		VALUES ($1, $2, $3, $4, $3, 'keep')`, ayse, subUse, f.clock, subYK); err != nil {
		t.Fatal(err)
	}
	// DK opened his view: the audit line names it.
	f.get(fmt.Sprintf("/v1/people/%s/messages/%d", subYK, only), subDK, nil)

	// His account carries the address already (the sync wrote it).
	if _, err := f.db.Pool.Exec(ctx, `UPDATE club_email_sync SET synced_address = want_address, synced_version = want_version WHERE owner_sub = $1`, subYK); err != nil {
		t.Fatal(err)
	}
	graphIDs := map[int64]string{}
	for _, d := range []send.DraftDetail{own, teamFromHim} {
		var id string
		if err := f.db.Pool.QueryRow(ctx, `SELECT graph_id FROM drafts WHERE id = $1`, d.ID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		graphIDs[d.ID] = id
	}
	messages := f.count(`SELECT count(*) FROM messages`)
	inMailbox := len(f.fake.Messages())
	if len(f.naming(subYK)) == 0 {
		t.Fatal("the fixture names him nowhere")
	}

	t.Run("who may call: core-erasure's token alone", func(t *testing.T) {
		f.t = t
		f.want(f.erase(erasing, request, subYK, ""), 401, "erasure_unauthorized")
		f.want(f.erase(erasing, request, subYK, "a-person"), 403, "erasure_forbidden")
		// The people's route does not take core-erasure's token, nor the
		// erasure route a person's SkyMail token.
		f.want(f.request("GET", "/v1/me", "", map[string]string{"Authorization": "Bearer core-erasure"}, nil), 401, "")
		a := f.request("PUT", "/v1/account-erasures/"+request, subYK, map[string]string{"Content-Type": "application/json"}, eraseCommand(request, subYK))
		if a.status != 404 && a.status != 405 && a.status != 403 {
			t.Fatalf("the people's app answered the erasure route %d %s", a.status, a.body)
		}
	})

	t.Run("a live person is not erased; core down erases nothing", func(t *testing.T) {
		f.t = t
		live := &fakeMembers{said: map[string]core.Member{subYK: coreYK}}
		f.want(f.erase(live, request, subYK, "core-erasure"), 409, "subject_not_blocked")
		down := &fakeMembers{down: true}
		a := f.erase(down, request, subYK, "core-erasure")
		f.want(a, 503, "subject_block_unverifiable")
		if a.header.Get("Retry-After") != "30" {
			t.Fatalf("Retry-After %q", a.header.Get("Retry-After"))
		}
		a = f.erase(nil, request, subYK, "core-erasure")
		f.want(a, 503, "subject_block_unverifiable")
		if a.header.Get("Retry-After") != "300" {
			t.Fatalf("without core: Retry-After %q", a.header.Get("Retry-After"))
		}
		if f.count(`SELECT count(*) FROM drafts WHERE owner_sub = $1`, subYK) != 2 || f.count(`SELECT count(*) FROM account_erasure_receipts`) != 0 {
			t.Fatal("something was erased")
		}
	})

	t.Run("info@ down or out of time: the drafts wait, nothing else is done", func(t *testing.T) {
		f.t = t
		down := f.hooked(func(r *http.Request) error {
			if on(r, "/permanentDelete") {
				return errors.New("connection reset")
			}
			return nil
		})
		f.want(f.eraseWith(down, erasing, request, subYK, "core-erasure"), 503, "mailbox_unavailable")
		done, err := f.drafts(f.fake.Graph()).EraseDrafts(ctx, subYK, []string{kagan}, time.Now().Add(-time.Second))
		if !errors.Is(err, send.ErrDraftsLeft) || done.Deleted+done.Forgotten != 0 {
			t.Fatalf("out of time: %+v %v", done, err)
		}
		// Graph hanging: its call ends at the deadline, 202's way.
		hang := f.hooked(func(r *http.Request) error {
			if on(r, "/permanentDelete") {
				<-r.Context().Done()
				return r.Context().Err()
			}
			return nil
		})
		began := time.Now()
		done, err = f.drafts(hang).EraseDrafts(ctx, subYK, []string{kagan}, time.Now().Add(300*time.Millisecond))
		if !errors.Is(err, send.ErrDraftsLeft) || done.Deleted != 0 || time.Since(began) > 3*time.Second {
			t.Fatalf("Graph hanging: %+v %v after %s", done, err, time.Since(began))
		}
		if f.count(`SELECT count(*) FROM drafts WHERE owner_sub = $1 OR (team AND from_address = $2)`, subYK, kagan) != 3 ||
			f.count(`SELECT count(*) FROM account_erasure_receipts WHERE completed_at IS NOT NULL`) != 0 ||
			f.count(`SELECT count(*) FROM addresses WHERE address = $1 AND state = 'active'`, kagan) != 1 {
			t.Fatal("something was erased")
		}
	})

	var first answer
	t.Run("erased: his rows go, his mail stays, nobody named", func(t *testing.T) {
		f.t = t
		first = f.erase(erasing, request, subYK, "core-erasure")
		f.want(first, 200, "")
		// The token he still holds gets him no further on /v1 (the
		// account access gate); anyone else's still does.
		f.want(f.request("GET", "/v1/me", subYK, nil, nil), 401, "")
		f.want(f.request("GET", "/v1/me", subUse, nil, nil), 200, "")
		var r handlers.AccountErasureReceipt
		if err := json.Unmarshal([]byte(first.body), &r); err != nil {
			t.Fatal(err)
		}
		c := r.Counts
		if r.Status != "completed" || r.RequestID != request || c["addresses_released"] != 1 || c["drafts_deleted_from_mailbox"] != 2 ||
			c["drafts_forgotten"] != 1 || c["signatures_deleted"] != 1 || c["reassignments_deleted"] != 1 || c["assignments_deleted"] < 2 ||
			c["sends_cleared"] != 2 || c["messages_given_to_team"] < 2 || c["access_rows_deleted"] < 4 || c["address_periods_cleared"] != 1 ||
			c["actor_columns_replaced"] < 7 || c["audit_lines_changed"] < 5 {
			t.Fatalf("receipt %s", first.body)
		}
		for k := range c {
			if !strings.Contains(strings.Join(erasure.CountKeys, " "), k) {
				t.Errorf("count %q", k)
			}
		}
		// Nothing names him but the Club e-mail outbox's row, while his
		// account still carries the address: the worker needs his sub to
		// take it off (marked erased, nothing wanted); it goes once
		// Keycloak has nothing.
		left := f.naming(subYK)
		if len(left) != 1 || !strings.HasPrefix(left[0], "club_email_sync: ") || !strings.Contains(left[0], `"want_address":null`) ||
			!strings.Contains(left[0], `"owner_erased":true`) {
			t.Fatalf("still naming him:\n%s", strings.Join(left, "\n"))
		}
		if _, err := f.db.Pool.Exec(ctx, `UPDATE club_email_sync SET synced_address = NULL WHERE owner_sub = $1`, subYK); err != nil {
			t.Fatal(err)
		}
		if _, err := store.PruneClubEmail(ctx); err != nil {
			t.Fatal(err)
		}
		if left := f.naming(subYK); len(left) > 0 {
			t.Fatalf("still naming him after Keycloak:\n%s", strings.Join(left, "\n"))
		}
		// Deleted for good (permanentDelete), not moved to Deleted Items.
		if n := f.requests("POST", "/permanentDelete"); n != 2 {
			t.Fatalf("%d permanentDelete", n)
		}
		// No message is deleted; in info@ only his two drafts went.
		if n := f.count(`SELECT count(*) FROM messages`); n != messages {
			t.Fatalf("messages %d, were %d", n, messages)
		}
		if n := len(f.fake.Messages()); n != inMailbox-2 {
			t.Fatalf("info@ holds %d, held %d", n, inMailbox)
		}
		for _, d := range []send.DraftDetail{own, teamFromHim} {
			if _, ok := f.fake.Message(graphIDs[d.ID]); ok {
				t.Fatalf("draft %d left in info@", d.ID)
			}
		}
		// (The fake makes the sent copy a new item; Graph moves the draft.)
		if len(f.sentCopies("Giden taslak")) != 1 {
			t.Fatal("the sent draft's copy was touched")
		}
		if f.count(`SELECT count(*) FROM drafts WHERE id = ANY($1)`, []int64{own.ID, gone.ID, teamFromHim.ID}) != 0 {
			t.Fatal("his drafts' rows")
		}
		for _, d := range []send.DraftDetail{teamFromInfo, others} {
			if f.count(`SELECT count(*) FROM drafts WHERE id = $1`, d.ID) != 1 {
				t.Fatalf("team draft %d went", d.ID)
			}
		}
		if f.count(`SELECT count(*) FROM drafts WHERE id = $1 AND updated_by = $2`, teamFromInfo.ID, addresses.ErasedOwner) != 1 {
			t.Fatal("the team's draft he saved does not name Silinmiş kullanıcı")
		}
		// His address: released, nobody told, the Club e-mail wanted off.
		var state, owner string
		if err := f.db.Pool.QueryRow(ctx, `SELECT state, owner_sub FROM addresses WHERE address = $1`, kagan).Scan(&state, &owner); err != nil ||
			state != addresses.StateReleased || owner != addresses.ErasedOwner {
			t.Fatalf("kagan %s %s %v", state, owner, err)
		}
		if f.count(`SELECT count(*) FROM address_notices WHERE address = $1 AND kind = 'released'`, kagan) != 0 {
			t.Fatal("a release notice for an erased account")
		}
		if f.count(`SELECT count(*) FROM address_periods WHERE address = $1 AND owner_sub IS NULL AND active_until IS NOT NULL`, kagan) != 1 {
			t.Fatal("his stretch is not closed and nobody's")
		}
		// His mail no one else sees is the team's, unowned, archived; what
		// others see stays theirs.
		for _, id := range []int64{only, sentByHim} {
			if f.count(`SELECT count(*) FROM access a JOIN message_states s USING (message_id, view)
				WHERE a.message_id = $1 AND a.view = 'team' AND a.via = 'unowned' AND s.archived_at IS NOT NULL AND s.read_at IS NOT NULL`, id) != 1 {
				t.Fatalf("message %d is not the team's archived", id)
			}
		}
		if f.count(`SELECT count(*) FROM access WHERE message_id = $1 AND view = 'team' AND via = 'unowned'`, f.mShared) != 0 {
			t.Fatal("a message the team saw already was given to it again")
		}
		if f.count(`SELECT count(*) FROM sends WHERE sender_sub IS NULL AND idempotency_key IS NULL AND request_hash IS NULL`) != 2 {
			t.Fatal("his sends' records")
		}
		// Ayşe's things are hers.
		if f.count(`SELECT count(*) FROM signatures WHERE owner = 'person:' || $1`, subUse) != 1 ||
			f.count(`SELECT count(*) FROM assignments WHERE assignee_sub = $1 AND assigned_by = $2`, subUse, addresses.ErasedOwner) != 1 {
			t.Fatal("someone else's rows changed")
		}
		// Log: neither his subject nor an address of the command.
		for _, w := range []string{subYK, "kagan@std.yildiz.edu.tr", "kagan@example.com"} {
			if strings.Contains(f.logs.String(), w) {
				t.Fatalf("%q in the log", w)
			}
		}
	})

	t.Run("a repeat answers the receipt; another request finds nothing", func(t *testing.T) {
		f.t = t
		again := f.erase(erasing, request, subYK, "core-erasure")
		f.want(again, 200, "")
		if again.body != first.body {
			t.Fatalf("repeat %s\nfirst %s", again.body, first.body)
		}
		// core erased him meanwhile: found false is erased too.
		gone := &fakeMembers{said: map[string]core.Member{}}
		a := f.erase(gone, "0b6f2a3e-1111-4222-8333-444455557777", subYK, "core-erasure")
		f.want(a, 200, "")
		var r handlers.AccountErasureReceipt
		_ = json.Unmarshal([]byte(a.body), &r)
		for k, v := range r.Counts {
			if v != 0 {
				t.Fatalf("second erasure %s = %d", k, v)
			}
		}
	})

	t.Run("a bad command erases nothing", func(t *testing.T) {
		f.t = t
		bad := func(body string, contentType string) {
			t.Helper()
			const id = "0b6f2a3e-1111-4222-8333-444455558888"
			a := f.requestErasure(erasing, id, contentType, body)
			f.want(a, 400, "invalid_erasure_command")
			if strings.Contains(a.body, subUse) || strings.Contains(a.body, "x@example.com") {
				t.Fatalf("the answer echoes the body: %s", a.body)
			}
		}
		const id = "0b6f2a3e-1111-4222-8333-444455558888"
		ok := `{"request_id":"` + id + `","subject_id":"` + subUse + `","emails":["x@example.com"]}`
		bad(ok, "text/plain")
		bad(`{"request_id":"0b6f2a3e-1111-4222-8333-444455559999","subject_id":"`+subUse+`","emails":[]}`, "application/json")
		bad(`{"request_id":"`+id+`","subject_id":"`+strings.ToUpper(subDeletedLetters)+`","emails":[]}`, "application/json")
		bad(`{"request_id":"`+id+`","subject_id":"`+addresses.ErasedOwner+`","emails":[]}`, "application/json")
		bad(`{"request_id":"`+id+`","subject_id":"`+subUse+`","emails":["a@b.c","d@e.f","g@h.i","j@k.l"]}`, "application/json")
		bad(`{"request_id":"`+id+`","subject_id":"`+subUse+`","emails":["not an address"]}`, "application/json")
		bad(`{"request_id":"`+id+`","subject_id":"`+subUse+`","emails":[],"extra":1}`, "application/json")
		bad(`{"request_id":"`+id+`","request_id":"`+id+`","subject_id":"`+subUse+`","emails":[]}`, "application/json")
		bad(`{"request_id":"`+id+`","subject_id":"`+subUse+`"}`, "application/json")
		bad(ok+"{}", "application/json")
		bad(`{"request_id":"`+id+`","subject_id":"`+subUse+`","emails":["`+strings.Repeat("a", 4100)+`@x.y"]}`, "application/json")
		if f.count(`SELECT count(*) FROM signatures WHERE owner = 'person:' || $1`, subUse) != 1 {
			t.Fatal("a bad command erased")
		}
	})

	t.Run("each caller has 60 commands a minute", func(t *testing.T) {
		f.t = t
		now := time.Date(2026, 12, 4, 9, 0, 30, 0, time.UTC)
		h := handlers.NewAccountErasure(failingEraser{}, erasureTokens{})
		h.SetClock(func() time.Time { return now })
		app := newApp(appDeps{
			Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
			Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
			TrustedProxies: []string{"127.0.0.0/8"},
			AccountErasure: h,
		})
		own := f.app
		f.app = app
		defer func() { f.app = own }()
		header := map[string]string{"Content-Type": "application/json", "Authorization": "Bearer core-erasure"}
		for i := range handlers.ErasureCallsPerMinute {
			if a := f.request("PUT", "/v1/account-erasures/"+request, "", header, eraseCommand(request, subUse)); a.status != 503 {
				t.Fatalf("call %d: %d", i, a.status)
			}
		}
		a := f.request("PUT", "/v1/account-erasures/"+request, "", header, eraseCommand(request, subUse))
		f.want(a, 429, "erasure_rate_limited")
		if a.header.Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
		now = now.Add(time.Minute)
		f.want(f.request("PUT", "/v1/account-erasures/"+request, "", header, eraseCommand(request, subUse)), 503, "erasure_store_unavailable")
	})
}

// subDeletedLetters is a subject with letters: one Keycloak would write in
// lower case.
const subDeletedLetters = "abcdefab-cdef-4abc-8def-abcdefabcdef"

// failingEraser is a database that is down.
type failingEraser struct{}

func (failingEraser) Erase(context.Context, erasure.Command) (erasure.Receipt, error) {
	return erasure.Receipt{}, errors.New("database down")
}

// requestErasure sends body as core's command under id with contentType.
func (f *teamFixture) requestErasure(members erasure.Resolver, id, contentType, body string) answer {
	f.t.Helper()
	now := func() time.Time { return f.clock }
	app := newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(f.t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		AccountErasure: handlers.NewAccountErasure(erasure.NewService(f.db.Pool, members, nil, now, zerolog.New(f.logs)), erasureTokens{}),
	})
	own := f.app
	f.app = app
	defer func() { f.app = own }()
	return f.request("PUT", "/v1/account-erasures/"+id, "", map[string]string{"Content-Type": contentType, "Authorization": "Bearer core-erasure"}, []byte(body))
}
