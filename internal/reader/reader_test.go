package reader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

const yk = "99999999-9999-4999-8999-999999999999"

// 13:00 in Turkey: the first poll's day.
var now0 = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

// opening is 06:00 in Turkey that day: on's first poll (env.open).
var opening = now0.Add(-7 * time.Hour)

type env struct {
	t       *testing.T
	db      *pgxpool.Pool
	addrs   *addresses.Store
	fake    *fakegraph.Server
	clock   time.Time
	reader  *Reader
	metrics *Metrics
	logs    *bytes.Buffer
}

func noSleep(context.Context, time.Duration) error { return nil }

// newEnv empties the database and gives a reader in mode over a new fake
// mailbox.
func newEnv(t *testing.T, db *pgxpool.Pool, mode Mode) *env {
	t.Helper()
	if _, err := db.Exec(context.Background(),
		`TRUNCATE access, messages, threads, sends, reader_state, address_periods, addresses, audit_log RESTART IDENTITY CASCADE`); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, db: db, addrs: addresses.NewStore(db), clock: now0, logs: &bytes.Buffer{}, metrics: NewMetrics(mode)}
	e.fake = fakegraph.New(info, fakegraph.WithClock(func() time.Time { return e.clock }))
	e.restart(mode)
	return e
}

// restart is a new process reading the same mailbox into the same database,
// in mode, counting into the same metrics.
func (e *env) restart(mode Mode) {
	e.reader = New(NewStore(e.db), e.fake.Graph(graph.WithSleep(noSleep)), info, mode,
		WithClock(func() time.Time { return e.clock }), WithLogger(zerolog.New(e.logs)), WithMetrics(e.metrics))
}

// open makes on's first poll at opening, the mailbox still empty: what
// the test delivers after it is read. The clock is back at now0.
func (e *env) open() {
	e.t.Helper()
	e.clock = opening
	e.poll()
	e.clock = now0
}

// openedAt is on's opening as recorded.
func (e *env) openedAt() time.Time {
	e.t.Helper()
	var at time.Time
	if err := e.db.QueryRow(context.Background(), `SELECT opened_at FROM reader_state WHERE mailbox = $1 AND mode = 'on'`, info).Scan(&at); err != nil {
		e.t.Fatal(err)
	}
	return at
}

// metric fails unless the metrics have every line of want.
func (e *env) metric(want ...string) {
	e.t.Helper()
	var m strings.Builder
	_, _ = e.metrics.WriteTo(&m)
	for _, w := range want {
		if !strings.Contains(m.String(), w) {
			e.t.Fatalf("metrics lack %s:\n%s", w, m.String())
		}
	}
}

// ykMember is what core says of the owners of these tests: YK, a Member.
var ykMember = addresses.Membership{Found: true, Member: true, YK: true, Enabled: true}

func (e *env) activate(address, owner string, at time.Time) {
	e.t.Helper()
	ctx := context.Background()
	if _, err := e.addrs.AssignMember(ctx, yk, address, owner, ykMember, at); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.addrs.ConfirmMember(ctx, yk, address, owner, ykMember, at); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) poll() {
	e.t.Helper()
	if err := e.reader.Poll(context.Background()); err != nil {
		e.t.Fatalf("poll: %v", err)
	}
}

func (e *env) deliver(in fakegraph.Inbound) string {
	if in.From.Address == "" {
		in.From = graph.EmailAddress{Address: dis}
	}
	if in.HTML == "" {
		in.HTML = "<p>" + in.Subject + "</p>"
	}
	return e.fake.Deliver(in)
}

// views are the access rows of the message with Graph id id, "view via",
// sorted; nil when it is not indexed.
func (e *env) views(id string) []string {
	e.t.Helper()
	rows, err := e.db.Query(context.Background(), `
		SELECT a.view || ' ' || a.via FROM access a JOIN messages m ON m.id = a.message_id
		WHERE m.graph_id = $1 ORDER BY 1`, id)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

// seenBy are the Graph ids a view sees, sorted.
func (e *env) seenBy(view string) []string {
	e.t.Helper()
	rows, err := e.db.Query(context.Background(), `
		SELECT m.graph_id FROM access a JOIN messages m ON m.id = a.message_id WHERE a.view = $1 ORDER BY 1`, view)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

type row struct {
	Indexed   bool
	Thread    int64
	Direction string
	Hint      *string
	Class     string
	Junk      bool
	Body      string
	Bcc       string
	Duplicate bool
}

func (e *env) row(id string) row {
	e.t.Helper()
	var r row
	err := e.db.QueryRow(context.Background(), `
		SELECT thread_id, direction, hint, class, junk, body_text, bcc_recipients::text, duplicate_of IS NOT NULL
		FROM messages WHERE graph_id = $1`, id).Scan(&r.Thread, &r.Direction, &r.Hint, &r.Class, &r.Junk, &r.Body, &r.Bcc, &r.Duplicate)
	if err == nil {
		r.Indexed = true
	}
	return r
}

func (e *env) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// graphCall makes a request to the fake as SkyMail's later tickets will.
func (e *env) graphCall(method, path string, body any) map[string]any {
	e.t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, fakegraph.BaseURL+"/users/"+info+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer fake")
	resp, err := e.fake.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		e.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, out)
	}
	var m map[string]any
	_ = json.Unmarshal(out, &m)
	return m
}

func addr(a string) []graph.EmailAddress { return []graph.EmailAddress{{Address: a}} }

func eq(t *testing.T, what string, got, want []string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s: got %q, want %q", what, got, want)
	}
}

func sorted(ids ...string) []string {
	out := slices.Clone(ids)
	sort.Strings(out)
	return out
}

// noPersonalData: the reader's log names nobody: no address, no subject.
func (e *env) noPersonalData(subjects ...string) {
	e.t.Helper()
	logs := e.logs.String()
	if strings.Contains(logs, "@") {
		e.t.Fatalf("the log names an address: %s", logs)
	}
	for _, s := range subjects {
		if strings.Contains(logs, s) {
			e.t.Fatalf("the log quotes a subject: %s", logs)
		}
	}
}

func TestReader(t *testing.T) {
	db := testpostgres.StartMigrated(t)
	ctx := context.Background()

	t.Run("indexes and classifies; drafts and mail before the opening are not read; the overlap adds nothing", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		e.activate(ayse, subA, now0.Add(-30*24*time.Hour))
		e.open()
		at := func(h int) time.Time { return now0.Add(time.Duration(-h) * time.Hour) }
		scl := 7
		toKagan := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Kagana", ReceivedAt: at(6), HTML: "<p>Sponsor <b>teklifi</b></p>"})
		ccAyse := e.deliver(fakegraph.Inbound{To: addr(dis), Cc: addr(ayse), Subject: "Ayseye", ReceivedAt: at(5)})
		toInfo := e.deliver(fakegraph.Inbound{To: addr(info), Subject: "Infoya", ReceivedAt: at(4)})
		bcc := e.deliver(fakegraph.Inbound{To: addr(dis), Bcc: true, Subject: "Gizli", ReceivedAt: at(3)})
		both := e.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: kagan}, {Address: info}}, Subject: "Ikisine", ReceivedAt: at(2)})
		junk := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Reklam", SCL: &scl, ReceivedAt: at(1)})
		old := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Eski", ReceivedAt: now0.Add(-8 * 24 * time.Hour)})
		draft := e.graphCall("POST", "/messages", map[string]any{"subject": "Taslak"})["id"].(string)

		e.poll()
		eq(t, "to kagan", e.views(toKagan), []string{"person:" + subK + " to"})
		eq(t, "cc ayse", e.views(ccAyse), []string{"person:" + subA + " cc"})
		eq(t, "to info", e.views(toInfo), []string{"team info"})
		eq(t, "bcc", e.views(bcc), []string{"team unowned"})
		eq(t, "both", e.views(both), []string{"person:" + subK + " to", "team info"})
		eq(t, "junk", e.views(junk), []string{"person:" + subK + " to"})
		if r := e.row(bcc); r.Hint == nil || *r.Hint != HintBcc || r.Class != "team" {
			t.Fatalf("bcc row: %+v", r)
		}
		if r := e.row(junk); !r.Junk {
			t.Fatal("SCL 7 is not junk")
		}
		if r := e.row(toKagan); r.Body != "Sponsor teklifi" || r.Direction != DirectionReceived || r.Class != "person" {
			t.Fatalf("row: %+v", r)
		}
		if e.row(old).Indexed || e.row(draft).Indexed {
			t.Fatal("a draft or mail from before the opening was indexed")
		}

		var watermark, reconciled *time.Time
		var lastError *string
		if err := db.Pool.QueryRow(ctx, `SELECT watermark, last_reconciled_at, last_error FROM reader_state WHERE mailbox = $1 AND mode = 'on'`, info).
			Scan(&watermark, &reconciled, &lastError); err != nil {
			t.Fatal(err)
		}
		if watermark == nil || !watermark.Equal(now0) || reconciled == nil || lastError != nil {
			// The draft, created at now0, is the newest item listed.
			t.Fatalf("state: %v %v %v", watermark, reconciled, lastError)
		}

		before := e.count(`SELECT count(*) FROM messages`)
		e.clock = e.clock.Add(time.Minute)
		e.poll()
		if after := e.count(`SELECT count(*) FROM messages`); after != before || before != 6 {
			t.Fatalf("messages %d then %d", before, after)
		}
		var metrics strings.Builder
		_, _ = e.metrics.WriteTo(&metrics)
		for _, want := range []string{
			`skymail_reader_polls_total{mode="on",result="ok"} 3`,
			`skymail_reader_messages_total{mode="on",result="indexed"} 6`,
			`skymail_reader_messages_total{mode="on",result="draft"} 2`,
			`skymail_reader_classified_total{mode="on",class="person_team"} 1`,
			`skymail_reader_hints_total{mode="on",hint="bcc"} 1`,
			`skymail_reader_reconciliations_total{mode="on"} 1`,
		} {
			if !strings.Contains(metrics.String(), want) {
				t.Fatalf("metrics lack %s:\n%s", want, metrics.String())
			}
		}
		e.noPersonalData("Kagana", "Ayseye", "Infoya", "Gizli", "Sponsor")
	})

	t.Run("privacy: a person sees only their own mail, whatever the headers claim", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		e.activate(ayse, subA, now0.Add(-30*24*time.Hour))
		e.open()
		at := func(m int) time.Time { return now0.Add(time.Duration(-60+m) * time.Minute) }
		private := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Kagana ozel", InternetMessageID: "<ozel@example.com>", ReceivedAt: at(0)})
		// The same Message-ID and sender, to ayse: a second copy, seen by
		// nobody; it never opens kagan's message to ayse.
		sameID := e.deliver(fakegraph.Inbound{To: addr(ayse), Subject: "Kopya", InternetMessageID: "<ozel@example.com>", ReceivedAt: at(1)})
		// The same Message-ID from someone else: its own message.
		spoof := e.deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: "kotu@example.org"}, To: addr(ayse),
			Subject: "Sahte", InternetMessageID: "<ozel@example.com>", ReceivedAt: at(2)})
		// A reply to kagan's message, to info@: kagan and the team see the
		// reply, the team never sees kagan's message.
		reply := e.deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: "kotu@example.org"}, To: addr(info),
			Subject: "Cevap", References: []string{"<ozel@example.com>"}, ReceivedAt: at(3)})
		ownAyse := e.deliver(fakegraph.Inbound{To: addr(ayse), Subject: "Ayseye", ReceivedAt: at(4)})
		e.poll()

		eq(t, "kagan's message", e.views(private), []string{"person:" + subK + " to"})
		eq(t, "kagan sees", e.seenBy(PersonView(subK)), sorted(private, reply))
		// The reply points at a Message-ID both kagan's message and the
		// spoof carry: both people get the reply (its sender's text), never
		// each other's message.
		eq(t, "ayse sees", e.seenBy(PersonView(subA)), sorted(spoof, ownAyse, reply))
		eq(t, "the team sees", e.seenBy(TeamView), []string{reply})
		eq(t, "nobody sees the copy", e.views(sameID), nil)
		if r := e.row(sameID); !r.Duplicate || r.Class != "none" {
			t.Fatalf("copy: %+v", r)
		}
		// The reply joins kagan's conversation, where the team sees only
		// the reply.
		if e.row(reply).Thread != e.row(private).Thread {
			t.Fatal("the reply is not in the conversation")
		}
		if n := e.count(`SELECT count(*) FROM messages m JOIN access a ON a.message_id = m.id
			WHERE m.thread_id = $1 AND a.view = 'team'`, e.row(private).Thread); n != 1 {
			t.Fatalf("the team sees %d messages of kagan's conversation", n)
		}
		// Every access row is one of the views above: nothing else leaks.
		if n := e.count(`SELECT count(*) FROM access WHERE view NOT IN ($1, $2, 'team')`, PersonView(subK), PersonView(subA)); n != 0 {
			t.Fatalf("%d other views", n)
		}
	})

	t.Run("the owner when it arrived; the nightly pass moves nothing to the new owner", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		// eski@ was subOld's two years ago; its quarantine ended a year ago.
		long := now0.AddDate(-2, 0, 0)
		e.activate(eski, subOld, long)
		if _, err := e.addrs.Release(ctx, yk, eski, long.Add(24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.addrs.EndQuarantines(ctx, now0.Add(-24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		e.open()
		early := e.deliver(fakegraph.Inbound{To: addr(eski), Subject: "Erken", ReceivedAt: now0.Add(-time.Hour)})
		e.poll()
		eq(t, "early", e.views(early), []string{"team unowned"})

		// A message Graph lists late: before the next window.
		late := e.deliver(fakegraph.Inbound{To: addr(eski), Subject: "Gec", ReceivedAt: now0.Add(-2 * time.Hour)})
		// YK gives the address to someone new (available: straight to active).
		e.clock = now0.Add(time.Hour)
		if a, err := e.addrs.AssignMember(ctx, yk, eski, subNew, ykMember, e.clock); err != nil || a.State != addresses.StateActive {
			t.Fatalf("assign: %+v %v", a, err)
		}
		after := e.deliver(fakegraph.Inbound{To: addr(eski), Subject: "Sonra", ReceivedAt: now0.Add(2 * time.Hour)})
		e.clock = now0.Add(3 * time.Hour)
		e.poll()
		if e.row(late).Indexed {
			t.Fatal("the window read a message 2 hours before its watermark")
		}
		eq(t, "after", e.views(after), []string{"person:" + subNew + " to"})

		// 04:00 in Turkey the next day: the nightly pass.
		e.clock = time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
		e.poll()
		eq(t, "late, by the nightly pass", e.views(late), []string{"team unowned"})
		if r := e.row(late); r.Hint == nil || *r.Hint != HintReleasedAddress {
			t.Fatalf("late: %+v", r)
		}
		eq(t, "early, still", e.views(early), []string{"team unowned"})
		eq(t, "the new owner sees", e.seenBy(PersonView(subNew)), []string{after})
		eq(t, "the old owner sees", e.seenBy(PersonView(subOld)), nil)
		if n := e.count(`SELECT count(*) FROM reader_state WHERE last_reconciled_at = $1`, e.clock); n != 1 {
			t.Fatal("the nightly pass was not recorded")
		}
		// Later that night: not again.
		e.clock = e.clock.Add(time.Hour)
		e.poll()
		var m strings.Builder
		_, _ = e.metrics.WriteTo(&m)
		if !strings.Contains(m.String(), `skymail_reader_reconciliations_total{mode="on"} 2`) {
			t.Fatalf("reconciliations:\n%s", m.String())
		}
	})

	t.Run("conversations and SkyMail's own sends", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		e.activate(ayse, subA, now0.Add(-30*24*time.Hour))
		e.open()
		e.clock = now0.Add(-time.Hour)
		first := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Teklif", InternetMessageID: "<teklif@example.com>"})
		e.poll()

		// SkyMail answers as kagan (ticket 15/16 do this): a send row, a
		// reply with from and the send UUID, sent.
		const sendID = "6f0e5c9a-1b2c-4d3e-8f90-a1b2c3d4e5f6"
		if _, err := db.Pool.Exec(ctx, `INSERT INTO sends (id, sender_sub, from_address) VALUES ($1, $2, $3)`, sendID, subK, kagan); err != nil {
			t.Fatal(err)
		}
		e.clock = now0.Add(-50 * time.Minute)
		draft := e.graphCall("POST", "/messages/"+first+"/createReply", map[string]any{
			"message": map[string]any{"from": map[string]any{"emailAddress": map[string]string{"address": kagan}}},
		})["id"].(string)
		e.graphCall("PATCH", "/messages/"+draft, map[string]any{"singleValueExtendedProperties": []map[string]string{{"id": graph.SendIDProperty, "value": sendID}}})
		e.graphCall("POST", "/messages/"+draft+"/send", nil)

		// kagan writes to ayse from Outlook (no UUID), with a Bcc.
		e.clock = now0.Add(-40 * time.Minute)
		e.graphCall("POST", "/sendMail", map[string]any{"message": map[string]any{
			"subject": "Toplanti", "from": map[string]any{"emailAddress": map[string]string{"address": kagan}},
			"toRecipients":  []map[string]any{{"emailAddress": map[string]string{"address": ayse}}},
			"bccRecipients": []map[string]any{{"emailAddress": map[string]string{"address": dis}}},
		}})

		// kagan writes to the sponsor with ayse as a Bcc; info@ writes to the
		// sponsor with kagan as a Bcc. The copies delivered back name no
		// Bcc; the sent copies do.
		e.clock = now0.Add(-35 * time.Minute)
		e.graphCall("POST", "/sendMail", map[string]any{"message": map[string]any{
			"subject": "Gizli kopya", "from": map[string]any{"emailAddress": map[string]string{"address": kagan}},
			"toRecipients":  []map[string]any{{"emailAddress": map[string]string{"address": dis}}},
			"bccRecipients": []map[string]any{{"emailAddress": map[string]string{"address": ayse}}},
		}})
		e.graphCall("POST", "/sendMail", map[string]any{"message": map[string]any{
			"subject":       "Info gizli",
			"toRecipients":  []map[string]any{{"emailAddress": map[string]string{"address": dis}}},
			"bccRecipients": []map[string]any{{"emailAddress": map[string]string{"address": kagan}}},
		}})

		// The sponsor answers: to info@, and a Bcc'd copy that only refers.
		e.clock = now0.Add(-30 * time.Minute)
		answer := e.deliver(fakegraph.Inbound{To: addr(info), Subject: "RE: Teklif", InReplyTo: "<teklif@example.com>",
			References: []string{"<teklif@example.com>"}})
		quiet := e.deliver(fakegraph.Inbound{To: addr(dis), Bcc: true, Subject: "RE: Teklif", References: []string{"<teklif@example.com>"}})
		e.clock = now0
		e.poll()

		var reply, outlookSent, outlookIn, bccSent, bccIn, infoSent, infoIn string
		for _, m := range e.fake.Messages() {
			sent := m.ParentFolderID == fakegraph.FolderID(graph.FolderSentItems)
			switch {
			case m.Property(graph.SendIDProperty) == sendID:
				reply = m.ID
			case *m.Subject == "Toplanti" && sent:
				outlookSent = m.ID
			case *m.Subject == "Toplanti":
				outlookIn = m.ID
			case *m.Subject == "Gizli kopya" && sent:
				bccSent = m.ID
			case *m.Subject == "Gizli kopya":
				bccIn = m.ID
			case *m.Subject == "Info gizli" && sent:
				infoSent = m.ID
			case *m.Subject == "Info gizli":
				infoIn = m.ID
			}
		}
		eq(t, "kagan's sent copy with a Bcc", e.views(bccSent), []string{"person:" + subK + " from"})
		eq(t, "its delivered copy: ayse, not the team", e.views(bccIn), []string{"person:" + subA + " bcc"})
		eq(t, "info@'s sent copy with a Bcc", e.views(infoSent), []string{"team info"})
		eq(t, "its delivered copy: kagan", e.views(infoIn), []string{"person:" + subK + " bcc"})
		thread := e.row(first).Thread
		eq(t, "SkyMail's reply", e.views(reply), []string{"person:" + subK + " sent"})
		if r := e.row(reply); r.Thread != thread || r.Direction != DirectionSent {
			t.Fatalf("reply: %+v, thread %d", r, thread)
		}
		eq(t, "Outlook sent copy", e.views(outlookSent), []string{"person:" + subK + " from"})
		eq(t, "its copy delivered to ayse", e.views(outlookIn), []string{"person:" + subA + " to"})
		if s, in := e.row(outlookSent), e.row(outlookIn); s.Thread != in.Thread || !strings.Contains(s.Bcc, dis) || in.Bcc != "[]" || in.Duplicate {
			t.Fatalf("outlook copies: %+v %+v", s, in)
		}
		eq(t, "the answer to info@", e.views(answer), []string{"person:" + subK + " thread", "team info"})
		eq(t, "the Bcc'd answer", e.views(quiet), []string{"person:" + subK + " thread"})
		for _, id := range []string{answer, quiet} {
			if e.row(id).Thread != thread {
				t.Fatalf("%s is not in the conversation", id)
			}
		}
		eq(t, "ayse sees", e.seenBy(PersonView(subA)), sorted(outlookIn, bccIn))
	})

	t.Run("every SkyMail send is checked against its sent copy: confirmed, or from_mismatch and the alarm", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		e.activate(ayse, subA, now0.Add(-30*24*time.Hour))
		e.open()
		state := func(id string) (string, bool, bool) {
			t.Helper()
			var st string
			var checked, linked bool
			if err := db.Pool.QueryRow(ctx, `SELECT state, checked_at IS NOT NULL, message_id IS NOT NULL FROM sends WHERE id = $1`, id).Scan(&st, &checked, &linked); err != nil {
				t.Fatal(err)
			}
			return st, checked, linked
		}
		// send writes a send row and sends a draft carrying its UUID, as
		// internal/send does.
		send := func(id, from, to, subject string) {
			t.Helper()
			if _, err := db.Pool.Exec(ctx, `INSERT INTO sends (id, sender_sub, from_address, state) VALUES ($1, $2, $3, 'sent')`, id, subK, from); err != nil {
				t.Fatal(err)
			}
			draft := e.graphCall("POST", "/messages", map[string]any{
				"subject": subject, "from": map[string]any{"emailAddress": map[string]string{"address": from}},
				"toRecipients":                  []map[string]any{{"emailAddress": map[string]string{"address": to}}},
				"singleValueExtendedProperties": []map[string]string{{"id": graph.SendIDProperty, "value": id}},
			})["id"].(string)
			e.graphCall("POST", "/messages/"+draft+"/send", nil)
		}
		const good, bad, forged = "0b6f2d36-7a1e-4c55-9a51-6c9e0f6c0001", "0b6f2d36-7a1e-4c55-9a51-6c9e0f6c0002", "0b6f2d36-7a1e-4c55-9a51-6c9e0f6c0003"
		e.clock = now0.Add(-20 * time.Minute)
		// kagan to ayse: the sent copy and the copy delivered back.
		send(good, kagan, ayse, "Dogru adres")
		// Microsoft changes what sending as an alias does: info@ it is.
		e.fake.IgnoreFrom(true)
		e.clock = now0.Add(-15 * time.Minute)
		send(bad, kagan, dis, "Yanlis adres")
		e.fake.IgnoreFrom(false)
		// Someone who learnt a send's UUID mails it in: a received message
		// never checks or opens a send.
		if _, err := db.Pool.Exec(ctx, `INSERT INTO sends (id, sender_sub, from_address, state) VALUES ($1, $2, $3, 'sent')`, forged, subK, kagan); err != nil {
			t.Fatal(err)
		}
		forgedIn := e.deliver(fakegraph.Inbound{To: addr(ayse), Subject: "Sahte UUID",
			Properties: []graph.ExtendedProperty{{ID: graph.SendIDProperty, Value: forged}}})
		e.clock = now0
		e.poll()

		var goodSent, goodIn, badSent string
		for _, m := range e.fake.Messages() {
			sent := m.ParentFolderID == fakegraph.FolderID(graph.FolderSentItems)
			switch {
			case *m.Subject == "Dogru adres" && sent:
				goodSent = m.ID
			case *m.Subject == "Dogru adres":
				goodIn = m.ID
				if m.Property(graph.SendIDProperty) != "" {
					t.Fatal("the delivered copy carries the send UUID")
				}
			case *m.Subject == "Yanlis adres":
				badSent = m.ID
				if m.From.EmailAddress.Address != info {
					t.Fatalf("IgnoreFrom: %v", m.From)
				}
			}
		}
		if st, checked, linked := state(good); st != "confirmed" || !checked || !linked {
			t.Fatalf("the good send: %s %v %v", st, checked, linked)
		}
		eq(t, "its sent copy: kagan's, by the UUID", e.views(goodSent), []string{"person:" + subK + " sent"})
		eq(t, "its delivered copy: ayse's, not by the UUID", e.views(goodIn), []string{"person:" + subA + " to"})
		if n := e.count(`SELECT count(*) FROM messages WHERE send_id IS NOT NULL`); n != 2 {
			t.Fatalf("%d messages carry a send UUID; only the two sent copies may", n)
		}
		if st, checked, linked := state(bad); st != "from_mismatch" || !checked || !linked {
			t.Fatalf("the bad send: %s %v %v", st, checked, linked)
		}
		eq(t, "the mismatched copy stays its sender's", e.views(badSent), []string{"person:" + subK + " sent"})
		if st, checked, _ := state(forged); st != "sent" || checked {
			t.Fatalf("a received message changed a send: %s %v", st, checked)
		}
		eq(t, "the forged UUID opens nothing", e.views(forgedIn), []string{"person:" + subA + " to"})
		e.metric(`skymail_reader_send_checks_total{mode="on",result="confirmed"} 1`,
			`skymail_reader_send_checks_total{mode="on",result="from_mismatch"} 1`)
		logs := e.logs.String()
		if !strings.Contains(logs, `"event":"send_from_mismatch"`) || !strings.Contains(logs, bad) || strings.Count(logs, "send_from_mismatch") != 1 {
			t.Fatalf("the alarm: %s", logs)
		}
		e.noPersonalData("Dogru adres", "Yanlis adres", "Sahte UUID")

		// The nightly pass reads them again: the first check stands, no
		// second alarm.
		if _, err := db.Pool.Exec(ctx, `UPDATE reader_state SET last_reconciled_at = $1`, now0.Add(-48*time.Hour)); err != nil {
			t.Fatal(err)
		}
		e.clock = now0.Add(20 * time.Hour)
		e.poll()
		if st, _, _ := state(bad); st != "from_mismatch" || strings.Count(e.logs.String(), "send_from_mismatch") != 1 {
			t.Fatalf("checked again: %s", st)
		}
	})

	t.Run("Graph throttled, unavailable, then back; the failure is recorded without names", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		e.open()
		first := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Birinci", ReceivedAt: now0.Add(-time.Minute)})
		e.fake.FailNext(2, http.StatusTooManyRequests, "ApplicationThrottled", "1")
		e.poll()
		eq(t, "after a throttle", e.views(first), []string{"person:" + subK + " to"})

		second := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Ikinci"})
		e.clock = e.clock.Add(time.Minute)
		// Four failures: every attempt of one request.
		e.fake.FailNext(4, http.StatusServiceUnavailable, "ServiceUnavailable", "")
		if err := e.reader.Poll(ctx); err == nil {
			t.Fatal("a poll against an unavailable Graph succeeded")
		}
		var lastError *string
		_ = db.Pool.QueryRow(ctx, `SELECT last_error FROM reader_state WHERE mode = 'on'`).Scan(&lastError)
		if lastError == nil || *lastError != "graph: 503 ServiceUnavailable" {
			t.Fatalf("last_error %v", lastError)
		}
		e.clock = e.clock.Add(time.Minute)
		e.reader.Run(cancelAfterFirstPoll(e))
		eq(t, "after Graph came back", e.views(second), []string{"person:" + subK + " to"})
		_ = db.Pool.QueryRow(ctx, `SELECT last_error FROM reader_state WHERE mode = 'on'`).Scan(&lastError)
		if lastError != nil {
			t.Fatalf("last_error after a good poll: %v", *lastError)
		}
		if !strings.Contains(e.logs.String(), "graph: 503 ServiceUnavailable") {
			t.Fatalf("the failure was not logged: %s", e.logs.String())
		}
		e.noPersonalData("Birinci", "Ikinci")
	})

	t.Run("a message whose body Graph keeps refusing is indexed without it; the mail after it flows", func(t *testing.T) {
		for _, status := range []int{http.StatusBadRequest, http.StatusGone} {
			e := newEnv(t, db.Pool, ModeOn)
			e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
			e.open()
			broken := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Bozuk", ReceivedAt: now0.Add(-2 * time.Minute)})
			next := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Sonraki", ReceivedAt: now0.Add(-time.Minute)})
			e.fake.FailNextOn("/"+broken, BodyPolls, status, "ErrorInvalidRequest", "")
			for range BodyPolls - 1 {
				if err := e.reader.Poll(ctx); err == nil {
					t.Fatalf("%d: given up too early", status)
				}
				e.clock = e.clock.Add(time.Minute)
			}
			if e.row(broken).Indexed || e.row(next).Indexed {
				t.Fatalf("%d: indexed before the last try", status)
			}
			e.poll()
			for _, id := range []string{broken, next} {
				eq(t, "views", e.views(id), []string{"person:" + subK + " to"})
			}
			if e.row(broken).Body != "" || e.row(next).Body != "Sonraki" {
				t.Fatalf("%d: bodies %q, %q", status, e.row(broken).Body, e.row(next).Body)
			}
			// The trace: which one, and why.
			class := fmt.Sprintf("graph: %d ErrorInvalidRequest", status)
			if n := e.count(`SELECT count(*) FROM messages WHERE graph_id = $1 AND body_failure = $2`, broken, class); n != 1 ||
				e.count(`SELECT count(*) FROM messages WHERE body_failure IS NOT NULL`) != 1 {
				t.Fatalf("%d: no trace of the missing body", status)
			}
			e.metric(`skymail_reader_messages_total{mode="on",result="body_refused"} 1`, `skymail_reader_messages_total{mode="on",result="indexed"} 2`)
			if strings.Count(e.logs.String(), `"event":"body_refused"`) != 1 {
				t.Fatalf("the log: %s", e.logs.String())
			}
			e.noPersonalData("Bozuk", "Sonraki")
			e.clock = e.clock.Add(time.Minute)
			e.poll()
			e.metric(`skymail_reader_messages_total{mode="on",result="body_refused"} 1`)
		}
	})

	t.Run("a message whose body is always a 500 is passed over once another one's body is read", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		e.open()
		// Three bodies the index has: one is compared with, one has gone bad
		// too, one is gone from the mailbox.
		e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Saglam", ReceivedAt: now0.Add(-5 * time.Minute)})
		bad := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Sonradan", ReceivedAt: now0.Add(-4 * time.Minute)})
		gone := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Silinen", ReceivedAt: now0.Add(-3 * time.Minute)})
		e.poll()
		e.fake.Remove(gone)
		broken := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Bozuk", ReceivedAt: now0.Add(-2 * time.Minute)})
		next := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Sonraki", ReceivedAt: now0.Add(-time.Minute)})
		e.fake.FailNextOn("/"+bad, 1, http.StatusInternalServerError, "ErrorInternalServerError", "")
		e.fake.FailNextOn("/"+broken, BodyPolls, http.StatusInternalServerError, "ErrorInternalServerError", "")
		for range BodyPolls - 1 {
			e.clock = e.clock.Add(time.Minute)
			if err := e.reader.Poll(ctx); err == nil || e.row(broken).Indexed || e.row(next).Indexed {
				t.Fatalf("given up too early (%v)", err)
			}
		}
		e.clock = e.clock.Add(time.Minute)
		e.poll()
		if r := e.row(broken); !r.Indexed || r.Body != "" || e.row(next).Body != "Sonraki" {
			t.Fatalf("passed over %t, bodies %q, %q", r.Indexed, r.Body, e.row(next).Body)
		}
		if e.count(`SELECT count(*) FROM messages WHERE graph_id = $1 AND body_failure = 'graph: 500 ErrorInternalServerError'`, broken) != 1 ||
			e.count(`SELECT count(*) FROM messages WHERE body_failure IS NOT NULL`) != 1 {
			t.Fatal("no trace of the missing body")
		}
	})

	t.Run("every body refused: nothing is indexed without its body", func(t *testing.T) {
		for _, status := range []int{http.StatusBadRequest, http.StatusGone, http.StatusInternalServerError} {
			e := newEnv(t, db.Pool, ModeOn)
			e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
			e.open()
			before := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Onceki", ReceivedAt: now0.Add(-3 * time.Minute)})
			e.poll()
			ids := []string{
				e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Bir", ReceivedAt: now0.Add(-2 * time.Minute)}),
				e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Iki", ReceivedAt: now0.Add(-time.Minute)}),
			}
			polls := 2 * BodyPolls
			e.fake.FailNextOn("/"+ids[0], polls, status, "ErrorX", "")
			e.fake.FailNextOn("/"+before, polls-BodyPolls+1, status, "ErrorX", "")
			for range polls {
				e.clock = e.clock.Add(time.Minute)
				if err := e.reader.Poll(ctx); err == nil || e.row(ids[0]).Indexed || e.row(ids[1]).Indexed {
					t.Fatalf("%d: passed over (%v)", status, err)
				}
			}
			e.clock = e.clock.Add(time.Minute)
			e.poll()
			if a, b := e.row(ids[0]).Body, e.row(ids[1]).Body; a != "Bir" || b != "Iki" ||
				e.count(`SELECT count(*) FROM messages WHERE body_failure IS NOT NULL`) != 0 {
				t.Fatalf("%d: after it, bodies %q, %q", status, a, b)
			}
		}
	})

	t.Run("an outage is waited for, however long: nothing is indexed without its body", func(t *testing.T) {
		// How many requests one poll makes for the body before it fails.
		// The index is empty: with nothing to compare with, a 500 waits too.
		for status, tries := range map[int]int{http.StatusUnauthorized: 2, http.StatusForbidden: 1, http.StatusTooManyRequests: 4,
			http.StatusInternalServerError: 1, http.StatusServiceUnavailable: 4} {
			e := newEnv(t, db.Pool, ModeOn)
			e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
			e.open()
			id := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Kesinti", ReceivedAt: now0.Add(-time.Minute)})
			e.fake.FailNextOn("/"+id, 2*BodyPolls*tries, status, "ErrorX", "")
			for range 2 * BodyPolls {
				if err := e.reader.Poll(ctx); err == nil || e.row(id).Indexed {
					t.Fatalf("%d: passed over (%v)", status, err)
				}
				e.clock = e.clock.Add(time.Minute)
			}
			e.poll()
			if r := e.row(id); r.Body != "Kesinti" || e.count(`SELECT count(*) FROM messages WHERE body_failure IS NOT NULL`) != 0 {
				t.Fatalf("%d: after it, body %q", status, r.Body)
			}
		}
	})

	t.Run("one reader at a time", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		e.open()
		requests := len(e.fake.Requests())
		id := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Kilit"})
		conn, err := db.Pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, LockName); err != nil {
			t.Fatal(err)
		}
		e.poll()
		if e.row(id).Indexed || len(e.fake.Requests()) != requests {
			t.Fatal("a second reader read the mailbox")
		}
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, LockName); err != nil {
			t.Fatal(err)
		}
		conn.Release()
		e.poll()
		if !e.row(id).Indexed {
			t.Fatal("not read once the lock was free")
		}
		var m strings.Builder
		_, _ = e.metrics.WriteTo(&m)
		if !strings.Contains(m.String(), `skymail_reader_polls_total{mode="on",result="skipped"} 1`) {
			t.Fatalf("metrics:\n%s", m.String())
		}
	})

	t.Run("dry-run classifies and writes nothing but its place", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeDryRun)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Kuru", ReceivedAt: now0.Add(-time.Hour)})
		e.deliver(fakegraph.Inbound{To: addr(info), Subject: "Kuru 2", ReceivedAt: now0.Add(-time.Minute)})
		e.poll()
		e.clock = e.clock.Add(time.Minute)
		e.poll()
		if n := e.count(`SELECT count(*) FROM messages`) + e.count(`SELECT count(*) FROM threads`); n != 0 {
			t.Fatalf("dry-run wrote %d rows", n)
		}
		if n := e.count(`SELECT count(*) FROM reader_state WHERE mode = 'dry-run' AND watermark IS NOT NULL`); n != 1 {
			t.Fatal("dry-run kept no place")
		}
		if n := e.count(`SELECT count(*) FROM reader_state WHERE mode = 'on' OR opened_at IS NOT NULL`); n != 0 {
			t.Fatal("dry-run moved or opened the real reader")
		}
		var m strings.Builder
		_, _ = e.metrics.WriteTo(&m)
		for _, want := range []string{
			`skymail_reader_messages_total{mode="dry-run",result="would_index"} 2`,
			`skymail_reader_classified_total{mode="dry-run",class="person"} 1`,
			`skymail_reader_classified_total{mode="dry-run",class="team"} 1`,
		} {
			if !strings.Contains(m.String(), want) {
				t.Fatalf("metrics lack %s:\n%s", want, m.String())
			}
		}
		// on, started after the dry run, opens at its own first poll: what
		// the dry run read stays out.
		e.clock = e.clock.Add(time.Minute)
		e.restart(ModeOn)
		e.poll()
		if !e.openedAt().Equal(e.clock) || e.count(`SELECT count(*) FROM messages`) != 0 {
			t.Fatalf("on after the dry run: opened %s, %d messages", e.openedAt(), e.count(`SELECT count(*) FROM messages`))
		}
	})

	t.Run("moved to Junk, then to Deleted Items: the index follows and keeps it", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		e.open()
		id := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Tasinan", ReceivedAt: now0.Add(-time.Minute)})
		e.poll()
		e.fake.Move(id, graph.FolderJunk)
		e.clock = e.clock.Add(time.Minute)
		e.poll()
		if !e.row(id).Junk {
			t.Fatal("moved to Junk, not junk")
		}
		e.fake.Move(id, graph.FolderDeleted)
		e.clock = e.clock.Add(time.Minute)
		e.poll()
		if r := e.row(id); !r.Indexed || r.Junk {
			t.Fatalf("after Deleted Items: %+v", r)
		}
		eq(t, "views", e.views(id), []string{"person:" + subK + " to"})
	})

	t.Run("body text is cut at 100 KB; what PostgreSQL cannot hold is cleaned", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		id := e.deliver(fakegraph.Inbound{To: addr(info), Subject: "Uzun", HTML: "<p>" + strings.Repeat("ğ", 80<<10) + "</p>"})
		odd := e.deliver(fakegraph.Inbound{
			From: graph.EmailAddress{Name: "A\x00B", Address: "x\x00y@example.com"}, To: []graph.EmailAddress{{Name: "\xff", Address: info}},
			Subject: "bo\x00zuk \xfe", InReplyTo: "<a\x00@b>", References: []string{"<c\x00@d>"},
		})
		e.poll()
		if r := e.row(id); len(r.Body) > MaxBodyText || len(r.Body) < MaxBodyText-1 {
			t.Fatalf("body %d bytes", len(r.Body))
		}
		eq(t, "odd", e.views(odd), []string{"team info"})
	})

	t.Run("a data error passes the message over, not the reader", func(t *testing.T) {
		if !dataError(&pgconn.PgError{Code: "22P05"}) || !dataError(&pgconn.PgError{Code: "23514"}) || dataError(&pgconn.PgError{Code: "40001"}) || dataError(errors.New("x")) {
			t.Fatal("dataError")
		}
		e := newEnv(t, db.Pool, ModeOn)
		// A constraint the reader's rows break: every message is refused.
		if _, err := db.Pool.Exec(ctx, `ALTER TABLE messages ADD CONSTRAINT test_refuse CHECK (subject <> 'Reddedilen')`); err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = db.Pool.Exec(ctx, `ALTER TABLE messages DROP CONSTRAINT test_refuse`) }()
		e.open()
		bad := e.deliver(fakegraph.Inbound{To: addr(info), Subject: "Reddedilen", ReceivedAt: now0.Add(-2 * time.Minute)})
		good := e.deliver(fakegraph.Inbound{To: addr(info), Subject: "Kabul", ReceivedAt: now0.Add(-time.Minute)})
		e.poll()
		if e.row(bad).Indexed || !e.row(good).Indexed {
			t.Fatal("the refused message stopped the reader")
		}
		var m strings.Builder
		_, _ = e.metrics.WriteTo(&m)
		if !strings.Contains(m.String(), `result="unindexable"} 1`) {
			t.Fatalf("metrics:\n%s", m.String())
		}
		e.noPersonalData("Reddedilen", "Kabul")
	})

	t.Run("on reads nothing received before its opening: not on a later poll, a restart or the nightly pass", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		days := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Uc gun once", ReceivedAt: now0.Add(-3 * 24 * time.Hour)})
		minute := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Bir dakika once", ReceivedAt: now0.Add(-time.Minute)})
		// The first poll is the opening (a dry run's would read 7 days).
		e.poll()
		if !e.openedAt().Equal(now0) {
			t.Fatalf("opened at %s", e.openedAt())
		}
		after := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Sonra", ReceivedAt: now0.Add(2 * time.Minute)})
		e.clock = now0.Add(3 * time.Minute)
		e.poll()
		// The watermark less 15 minutes is before the opening.
		e.clock = now0.Add(4 * time.Minute)
		e.poll()
		// A restart, and an opening recorded again: the first one stays.
		e.restart(ModeOn)
		e.clock = now0.Add(5 * time.Minute)
		e.poll()
		if got, err := NewStore(db.Pool).Open(ctx, info, e.clock); err != nil || !got.Equal(now0) || !e.openedAt().Equal(now0) {
			t.Fatalf("the opening moved: %s %v", got, err)
		}
		// 04:00 in Turkey the next day: the nightly pass reads 7 days back,
		// from the opening.
		e.clock = time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
		e.poll()
		e.metric(`skymail_reader_reconciliations_total{mode="on"} 2`)
		for _, id := range []string{days, minute} {
			if e.row(id).Indexed {
				t.Fatal("a message from before the opening was indexed")
			}
		}
		eq(t, "after the opening", e.views(after), []string{"person:" + subK + " to"})
		eq(t, "kagan sees", e.seenBy(PersonView(subK)), []string{after})

		// Graph listing an item from before the opening anyway: passed over
		// and counted; the one after it is indexed.
		e2 := newEnv(t, db.Pool, ModeOn)
		e2.open()
		before := e2.deliver(fakegraph.Inbound{To: addr(info), Subject: "Acilistan once", ReceivedAt: opening.Add(-time.Second)})
		at := e2.deliver(fakegraph.Inbound{To: addr(info), Subject: "Acilista", ReceivedAt: opening})
		var listed []graph.Message
		for _, id := range []string{before, at} {
			m, _ := e2.fake.Message(id)
			listed = append(listed, m)
		}
		counts := newCounts()
		var newest time.Time
		if err := e2.reader.page(ctx, listed, nil, &opening, &counts, &newest); err != nil {
			t.Fatal(err)
		}
		if e2.row(before).Indexed || !e2.row(at).Indexed || counts.Messages["before_opening"] != 1 || !newest.Equal(opening) {
			t.Fatalf("counts %v, newest %s", counts.Messages, newest)
		}
		e2.metrics.add(counts)
		e2.metric(`skymail_reader_messages_total{mode="on",result="before_opening"} 1`)
		e.noPersonalData("Uc gun", "Bir dakika", "Sonra")
		e2.noPersonalData("Acilis")
	})

	t.Run("a send's delivered copy listed before its sent copy: the Bcc, or the sender; never the team", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		e.activate(ayse, subA, now0.Add(-30*24*time.Hour))
		e.open()
		// kagan writes to the sponsor from Outlook, ayse a Bcc.
		send := func(subject string) {
			e.graphCall("POST", "/sendMail", map[string]any{"message": map[string]any{
				"subject": subject, "from": map[string]any{"emailAddress": map[string]string{"address": kagan}},
				"toRecipients":  []map[string]any{{"emailAddress": map[string]string{"address": dis}}},
				"bccRecipients": []map[string]any{{"emailAddress": map[string]string{"address": ayse}}},
			}})
		}
		copies := func(subject string) (sent, delivered string) {
			for _, m := range e.fake.Messages() {
				switch {
				case *m.Subject != subject:
				case m.ParentFolderID == fakegraph.FolderID(graph.FolderInbox):
					delivered = m.ID
				default:
					sent = m.ID
				}
			}
			return sent, delivered
		}
		// Both copies in one second, the delivered copy listed first.
		e.clock = now0.Add(-30 * time.Minute)
		e.fake.DeliveryDelay(0)
		send("Ayni saniye")
		// The delivered copy a second before the sent copy.
		e.clock = now0.Add(-20 * time.Minute)
		e.fake.DeliveryDelay(-time.Second)
		send("Ters sira")
		// The sent copy still in the Outbox when the reader comes.
		e.clock = now0.Add(-10 * time.Minute)
		e.fake.DeliveryDelay(time.Second)
		send("Giden kutusu")
		late, lateIn := copies("Giden kutusu")
		e.fake.Move(late, graph.FolderOutbox)
		// An item in Drafts is not read either.
		drafted := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Taslakta", ReceivedAt: now0.Add(-5 * time.Minute)})
		e.fake.Move(drafted, graph.FolderDrafts)
		e.clock = now0
		e.poll()

		// One page: Sent Items first, so the Bcc is known.
		for _, subject := range []string{"Ayni saniye", "Ters sira"} {
			sent, delivered := copies(subject)
			eq(t, subject+", sent copy", e.views(sent), []string{"person:" + subK + " from"})
			eq(t, subject+", delivered copy", e.views(delivered), []string{"person:" + subA + " bcc"})
		}
		if e.row(late).Indexed || e.row(drafted).Indexed {
			t.Fatal("an item in the Outbox or in Drafts was read")
		}
		// Its sent copy not read yet: the delivered copy is the sender's.
		eq(t, "the delivered copy alone", e.views(lateIn), []string{"person:" + subK + " from"})
		e.fake.Move(late, graph.FolderSentItems)
		e.clock = now0.Add(time.Minute)
		e.poll()
		eq(t, "its sent copy, a poll later", e.views(late), []string{"person:" + subK + " from"})
		if e.row(late).Thread != e.row(lateIn).Thread {
			t.Fatal("the two copies are not in one conversation")
		}
		eq(t, "the team sees", e.seenBy(TeamView), nil)
		e.metric(`skymail_reader_messages_total{mode="on",result="outbox"} 1`)
	})

	t.Run("a reply on the page of the message it answers: one conversation, whatever the order; forged References pull in nobody's mail", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		e.activate(ayse, subA, now0.Add(-30*24*time.Hour))
		e.open()
		// kagan's message, and his reply from Outlook in the same second,
		// ayse a Bcc: the sent copy (Sent Items, read first) and the copy
		// delivered back for the Bcc.
		e.clock = now0.Add(-40 * time.Minute)
		parent := e.deliver(fakegraph.Inbound{To: addr(kagan), Subject: "Ana", InternetMessageID: "<ana@example.com>"})
		e.fake.DeliveryDelay(0)
		e.graphCall("POST", "/sendMail", map[string]any{"message": map[string]any{
			"subject": "Re: Ana", "from": map[string]any{"emailAddress": map[string]string{"address": kagan}},
			"toRecipients":                  []map[string]any{{"emailAddress": map[string]string{"address": dis}}},
			"bccRecipients":                 []map[string]any{{"emailAddress": map[string]string{"address": ayse}}},
			"singleValueExtendedProperties": []map[string]string{{"id": graph.InReplyToProperty, "value": "<ana@example.com>"}},
		}})
		var sentReply, deliveredReply string
		for _, m := range e.fake.Messages() {
			switch {
			case *m.Subject != "Re: Ana":
			case m.ParentFolderID == fakegraph.FolderID(graph.FolderSentItems):
				sentReply = m.ID
			default:
				deliveredReply = m.ID
			}
		}
		// Graph lists a reply to info@ before ayse's message it answers
		// (the same second).
		e.clock = now0.Add(-30 * time.Minute)
		answer := e.deliver(fakegraph.Inbound{To: addr(info), Subject: "Re: Soru", InReplyTo: "<soru@example.com>"})
		question := e.deliver(fakegraph.Inbound{To: addr(ayse), Subject: "Soru", InternetMessageID: "<soru@example.com>"})
		// A message to kagan whose References are forged to ayse's message
		// listed after it, and two that name each other.
		e.clock = now0.Add(-20 * time.Minute)
		forged := e.deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: "kotu@example.org"}, To: addr(kagan),
			Subject: "Sahte bag", References: []string{"<gizli@example.com>"}})
		private := e.deliver(fakegraph.Inbound{To: addr(ayse), Subject: "Gizli", InternetMessageID: "<gizli@example.com>"})
		x := e.deliver(fakegraph.Inbound{To: addr(info), Subject: "X", InternetMessageID: "<x@example.com>", References: []string{"<y@example.com>"}})
		y := e.deliver(fakegraph.Inbound{To: addr(info), Subject: "Y", InternetMessageID: "<y@example.com>", References: []string{"<x@example.com>"}})
		e.clock = now0
		e.poll()

		// One conversation for kagan's message and both copies of his reply;
		// each copy classified as when read on its own.
		thread := e.row(parent).Thread
		for _, id := range []string{sentReply, deliveredReply} {
			if e.row(id).Thread != thread {
				t.Fatalf("%s is not in the conversation", id)
			}
		}
		eq(t, "the message", e.views(parent), []string{"person:" + subK + " to"})
		eq(t, "the sent reply", e.views(sentReply), []string{"person:" + subK + " from"})
		eq(t, "its delivered copy", e.views(deliveredReply), []string{"person:" + subA + " bcc"})
		if r := e.row(deliveredReply); r.Duplicate || r.Direction != DirectionReceived {
			t.Fatalf("delivered copy: %+v", r)
		}
		// The answer listed first joins ayse's conversation, as it would a
		// poll later.
		if e.row(answer).Thread != e.row(question).Thread {
			t.Fatal("the answer is not in the conversation of the message it answers")
		}
		eq(t, "the question", e.views(question), []string{"person:" + subA + " to"})
		eq(t, "the answer", e.views(answer), []string{"person:" + subA + " thread", "team info"})
		// The forged References put kagan's message in ayse's conversation;
		// nobody sees the other's message.
		if e.row(forged).Thread != e.row(private).Thread {
			t.Fatal("the forged message is not where its References say")
		}
		eq(t, "the forged message", e.views(forged), []string{"person:" + subK + " to"})
		eq(t, "ayse's private message", e.views(private), []string{"person:" + subA + " to"})
		eq(t, "kagan sees", e.seenBy(PersonView(subK)), sorted(parent, sentReply, forged))
		eq(t, "ayse sees", e.seenBy(PersonView(subA)), sorted(deliveredReply, question, answer, private))
		// Two messages naming each other: both read, one conversation.
		if rx, ry := e.row(x), e.row(y); !rx.Indexed || !ry.Indexed || rx.Thread != ry.Thread {
			t.Fatalf("x %+v, y %+v", rx, ry)
		}
		eq(t, "the team sees", e.seenBy(TeamView), sorted(answer, x, y))
		if n := e.count(`SELECT count(*) FROM threads`); n != 4 {
			t.Fatalf("%d conversations, want 4", n)
		}
	})

	t.Run("plus addressing: kagan.kivanc+x@ is kagan's, INFO+x@ the team's; the index keeps the address as it came", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0.Add(-30*24*time.Hour))
		e.activate(ayse, subA, now0.Add(-30*24*time.Hour))
		e.open()
		tagged := e.deliver(fakegraph.Inbound{To: addr("kagan.kivanc+abc@yildizskylab.com"), Subject: "Etiketli", ReceivedAt: now0.Add(-3 * time.Minute)})
		team := e.deliver(fakegraph.Inbound{To: addr("INFO+x@yildizskylab.com"), Subject: "Ekibe", ReceivedAt: now0.Add(-2 * time.Minute)})
		// kagan writes from Outlook, ayse+x a Bcc.
		e.clock = now0.Add(-time.Minute)
		e.graphCall("POST", "/sendMail", map[string]any{"message": map[string]any{
			"subject": "Etiketli gizli", "from": map[string]any{"emailAddress": map[string]string{"address": kagan}},
			"toRecipients":  []map[string]any{{"emailAddress": map[string]string{"address": dis}}},
			"bccRecipients": []map[string]any{{"emailAddress": map[string]string{"address": "ayse.yilmaz+x@yildizskylab.com"}}},
		}})
		e.clock = now0
		e.poll()
		eq(t, "kagan.kivanc+abc@", e.views(tagged), []string{"person:" + subK + " to"})
		eq(t, "INFO+x@", e.views(team), []string{"team info"})
		var bccIn string
		for _, m := range e.fake.Messages() {
			if *m.Subject == "Etiketli gizli" && m.ParentFolderID == fakegraph.FolderID(graph.FolderInbox) {
				bccIn = m.ID
			}
		}
		eq(t, "a Bcc to ayse.yilmaz+x@", e.views(bccIn), []string{"person:" + subA + " bcc"})
		if n := e.count(`SELECT count(*) FROM messages WHERE graph_id = $1 AND to_recipients @> '[{"address": "kagan.kivanc+abc@yildizskylab.com"}]'`, tagged); n != 1 {
			t.Fatal("the index did not keep the address as it came")
		}
	})

	t.Run("an address with a stretch is never deleted", func(t *testing.T) {
		e := newEnv(t, db.Pool, ModeOn)
		e.activate(kagan, subK, now0)
		var pgErr *pgconn.PgError
		if _, err := db.Pool.Exec(ctx, `DELETE FROM addresses WHERE address = $1`, kagan); !errors.As(err, &pgErr) || pgErr.Code != "23503" {
			t.Fatalf("delete: %v", err)
		}
	})
}

// cancelAfterFirstPoll is a context Run stops on after one poll.
func cancelAfterFirstPoll(e *env) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	e.reader.every = time.Hour
	go func() {
		for {
			var n int
			_ = e.db.QueryRow(context.Background(), `SELECT count(*) FROM reader_state WHERE last_error IS NULL AND last_poll_at = $1`, e.clock).Scan(&n)
			if n > 0 {
				cancel()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	return ctx
}
