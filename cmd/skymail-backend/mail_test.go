package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/imageproxy"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// The people of the mail tests: Ayşe (subUse) and Kağan (subYK) have active
// addresses; subMember had eski.uye@ until it was released; DK (subDK) has
// none and reads everyone's.
const (
	ayse    = "ayse.yilmaz@yildizskylab.com"
	kagan   = "kagan.kivanc@yildizskylab.com"
	eskiUye = "eski.uye@yildizskylab.com"
)

var pngBytes = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 24)...)

type mailFixture struct {
	t     *testing.T
	c     client
	db    testpostgres.Database
	fake  *fakegraph.Server
	clock time.Time
	r     *reader.Reader
	// Message and conversation ids.
	m1, m1dup, sentReply, deliveredReply, m3, m4, m5, m7, m8 int64
	t1, t4, t5, t7, t8                                       int64
	imageURL                                                 string
}

func (f *mailFixture) ids(where string, args ...any) (int64, int64) {
	f.t.Helper()
	var id, thread int64
	if err := f.db.Pool.QueryRow(context.Background(), `SELECT id, thread_id FROM messages WHERE `+where, args...).Scan(&id, &thread); err != nil {
		f.t.Fatalf("%s: %v", where, err)
	}
	return id, thread
}

func (f *mailFixture) fetch(method, path, sub, body string) (*http.Response, string) {
	f.t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if sub != "" {
		req.Header.Set("Authorization", bearer(f.t, sub))
	}
	resp, err := f.c.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
	if err != nil {
		f.t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	return resp, string(raw)
}

// json makes a GET as sub, fails unless it is 200, and decodes the answer.
func (f *mailFixture) json(path, sub string, v any) string {
	f.t.Helper()
	resp, body := f.fetch("GET", path, sub, "")
	if resp.StatusCode != 200 {
		f.t.Fatalf("GET %s as %s: %d %s", path, sub, resp.StatusCode, body)
	}
	if err := json.Unmarshal([]byte(body), v); err != nil {
		f.t.Fatalf("GET %s: %v %s", path, err, body)
	}
	return body
}

func (f *mailFixture) status(method, path, sub, body string, want int, code string) {
	f.t.Helper()
	resp, got := f.fetch(method, path, sub, body)
	if resp.StatusCode != want || (code != "" && !strings.Contains(got, `"code":"`+code+`"`)) {
		f.t.Errorf("%s %s as %s: %d %s, want %d %s", method, path, sub, resp.StatusCode, got, want, code)
	}
}

func threadIDs(p mail.ThreadPage) []int64 {
	out := []int64{}
	for _, t := range p.Items {
		out = append(out, t.ID)
	}
	return out
}

func messageIDs(t mail.Thread) []int64 {
	out := []int64{}
	for _, m := range t.Messages {
		out = append(out, m.ID)
	}
	return out
}

func same(a, b []int64) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

// namesOf is core's answer for the mail tests: Ayşe and Kağan are named;
// subMember is someone core gives no name (being erased).
type namesOf map[string]string

func (n namesOf) Of(_ context.Context, subs []string) map[string]string {
	out := map[string]string{}
	for _, sub := range subs {
		if name, ok := n[sub]; ok {
			out[sub] = name
		}
	}
	return out
}

var coreNames = namesOf{subUse: "Ayşe Yılmaz", subYK: "Kağan Kıvanç"}

// newMailFixture indexes, through the real reader and the fake Graph (one
// poll at 10:00), the mail of a morning in info@ (times UTC,
// 2026-12-03):
//
//	08:00 m1        dis@example.com → Ayşe, with attachments: T1
//	08:01 m1dup     a second copy of m1: seen by nobody
//	08:10 m4        From: Ayşe forged, Bcc to info@ (via=from, received): T4
//	08:20 m5        junk to Ayşe: T5
//	08:30 sentReply Ayşe's reply to m1 from Outlook, Bcc Kağan: T1
//	08:30 deliveredReply its copy delivered back for Kağan's Bcc: T1
//	08:40 m7        to Kağan alone: T7
//	08:50 m8        to eski.uye@ (subMember's then): T8
//	09:00 m3        to Kağan, References forged to m1: T1
func newMailFixture(t *testing.T) *mailFixture {
	t.Helper()
	db := testpostgres.StartMigrated(t)
	f := &mailFixture{t: t, db: db, clock: time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC)}
	ctx := context.Background()
	store := addresses.NewStore(db.Pool)
	for address, owner := range map[string]string{ayse: subUse, kagan: subYK, eskiUye: subMember} {
		if _, err := store.AssignMember(ctx, subYK, address, owner, ykMember, f.clock); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmMember(ctx, subYK, address, owner, ykMember, f.clock); err != nil {
			t.Fatal(err)
		}
	}
	f.fake = fakegraph.New(addresses.Mailbox, fakegraph.WithClock(func() time.Time { return f.clock }))
	noWait := graph.WithSleep(func(context.Context, time.Duration) error { return nil })
	r := reader.New(reader.NewStore(db.Pool), f.fake.Graph(noWait), addresses.Mailbox, reader.ModeOn,
		reader.WithClock(func() time.Time { return f.clock }))
	f.r = r
	// The opening: on's first poll, the mailbox empty.
	f.clock = time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)
	if err := r.Poll(ctx); err != nil {
		t.Fatal(err)
	}

	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(pngBytes)
	}))
	t.Cleanup(imageServer.Close)
	f.imageURL = imageServer.URL + "/pixel.png"
	at := func(hh, mm int) time.Time { return time.Date(2026, 12, 3, hh, mm, 0, 0, time.UTC) }
	dis := graph.EmailAddress{Name: "Dış Firma", Address: "dis@example.com"}
	m1 := fakegraph.Inbound{
		From: dis, To: []graph.EmailAddress{{Name: "Ayşe Yılmaz", Address: ayse}},
		Subject: "Sponsor görüşmesi", InternetMessageID: "<m1@example.com>", ReceivedAt: at(8, 0),
		HTML: `<p onclick="alert(1)">Merhaba <b>Ayşe</b></p><script>alert(1)</script>` +
			`<a href="javascript:alert(1)">tıkla</a><a href="/v1/me/messages/1/trash">göreli</a>` +
			`<img src="cid:logo@x"><img src="` + f.imageURL + `"><img src="http://10.0.0.1/p.gif">` +
			`<div style="background: url(https://evil.example/x.png); color: red">s</div>`,
		Attachments: []graph.Attachment{
			{Name: "logo.png", ContentType: "image/png", IsInline: true, ContentID: "<logo@x>", ContentBytes: pngBytes},
			{Name: "rapor.pdf", ContentType: "application/pdf", ContentBytes: []byte("%PDF-1.7 rapor")},
			{Name: "resim.svg", ContentType: "image/svg+xml", ContentBytes: []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`)},
			{Name: "fatura\u202efdp.exe", ContentType: "application/x-msdownload", ContentBytes: []byte("MZ")},
		},
	}
	f.fake.Deliver(m1)
	dup := m1
	dup.ReceivedAt, dup.Attachments = at(8, 1), nil
	f.fake.Deliver(dup)
	f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: ayse}, To: []graph.EmailAddress{{Address: "dis2@example.com"}},
		Bcc: true, Subject: "Sahte gönderen", ReceivedAt: at(8, 10), HTML: "<p>sahte</p>"})
	seven := 7
	f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: "spam@example.com"}, To: []graph.EmailAddress{{Address: ayse}},
		Subject: "Kazandınız", SCL: &seven, ReceivedAt: at(8, 20), HTML: "<p>ödül</p>"})
	// m1 and the reply are read in one poll, on one page: the reply's sent
	// copy still joins m1's conversation.
	f.clock = at(8, 30)
	reply := map[string]any{"message": map[string]any{
		"subject":       "Re: Sponsor görüşmesi",
		"body":          map[string]string{"contentType": "html", "content": "<p>Teşekkürler, yanıt</p>"},
		"from":          map[string]any{"emailAddress": map[string]string{"address": ayse}},
		"toRecipients":  []any{map[string]any{"emailAddress": map[string]string{"address": "dis@example.com"}}},
		"bccRecipients": []any{map[string]any{"emailAddress": map[string]string{"address": kagan}}},
		"singleValueExtendedProperties": []any{
			map[string]string{"id": graph.InReplyToProperty, "value": "<m1@example.com>"},
		},
	}}
	raw, _ := json.Marshal(reply)
	req, _ := http.NewRequest("POST", fakegraph.BaseURL+"/users/"+addresses.Mailbox+"/sendMail", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer fake")
	resp, err := f.fake.Client().Do(req)
	if err != nil || resp.StatusCode != http.StatusAccepted {
		t.Fatalf("sendMail: %v %v", resp, err)
	}
	resp.Body.Close()
	f.fake.Deliver(fakegraph.Inbound{From: dis, To: []graph.EmailAddress{{Address: kagan}}, Subject: "Yalnız Kağan", ReceivedAt: at(8, 40), HTML: "<p>k</p>"})
	f.fake.Deliver(fakegraph.Inbound{From: dis, To: []graph.EmailAddress{{Address: eskiUye}}, Subject: "Eski üyeye", ReceivedAt: at(8, 50), HTML: "<p>e</p>"})
	f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: "kotu@example.com"}, To: []graph.EmailAddress{{Address: kagan}},
		Subject: "Gizli teklif", References: []string{"<m1@example.com>"}, ReceivedAt: at(9, 0), HTML: "<p>gizliteklif metni</p>"})
	f.clock = at(10, 0)
	if err := r.Poll(ctx); err != nil {
		t.Fatal(err)
	}

	f.m1, f.t1 = f.ids(`subject = 'Sponsor görüşmesi' AND duplicate_of IS NULL`)
	f.m1dup, _ = f.ids(`subject = 'Sponsor görüşmesi' AND duplicate_of IS NOT NULL`)
	f.sentReply, _ = f.ids(`subject = 'Re: Sponsor görüşmesi' AND direction = 'sent'`)
	f.deliveredReply, _ = f.ids(`subject = 'Re: Sponsor görüşmesi' AND direction = 'received'`)
	f.m3, _ = f.ids(`subject = 'Gizli teklif'`)
	f.m4, f.t4 = f.ids(`subject = 'Sahte gönderen'`)
	f.m5, f.t5 = f.ids(`subject = 'Kazandınız'`)
	f.m7, f.t7 = f.ids(`subject = 'Yalnız Kağan'`)
	f.m8, f.t8 = f.ids(`subject = 'Eski üyeye'`)
	// The forged References put Kağan's message in Ayşe's conversation, and
	// the Bcc copy is there too: the index has one thread for all of them.
	for _, id := range []int64{f.sentReply, f.deliveredReply, f.m3} {
		var thread int64
		_ = db.Pool.QueryRow(ctx, `SELECT thread_id FROM messages WHERE id = $1`, id).Scan(&thread)
		if thread != f.t1 {
			t.Fatalf("message %d is in thread %d, not %d", id, thread, f.t1)
		}
	}

	port := netip.MustParseAddrPort(strings.TrimPrefix(imageServer.URL, "http://")).Port()
	images := imageproxy.New(imageproxy.WithAllow(func(ap netip.AddrPort) bool {
		return ap.Addr().IsLoopback() && ap.Port() == port
	}))
	app := newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Addresses:      handlers.NewAddresses(store, func() time.Time { return f.clock }),
		Mail: handlers.NewMail(mail.NewStore(db.Pool), f.fake.Graph(noWait), addresses.Mailbox, images, func() time.Time { return f.clock }).
			WithNames(coreNames),
	})
	f.c = client{t: t, app: app}
	return f
}

func TestMailRoutes(t *testing.T) {
	f := newMailFixture(t)
	me := func(format string, args ...any) string { return "/v1/me" + fmt.Sprintf(format, args...) }
	person := func(sub, format string, args ...any) string {
		return "/v1/people/" + sub + fmt.Sprintf(format, args...)
	}

	t.Run("who may do what", func(t *testing.T) {
		f.t = t
		reads := []string{me("/threads"), me("/threads/%d", f.t1), me("/messages/%d", f.m1), me("/search?q=sponsor"), me("/counts")}
		for _, path := range reads {
			f.status("GET", path, "", "", 401, "")
			// No role and no address: nothing of their own (the address,
			// not a role, opens it; ticket 35).
			f.status("GET", path, subNoRole, "", 403, "mail.no_active_address")
			// DK has no address: no "Benim postalarım" of their own.
			f.status("GET", path, subDK, "", 403, "mail.no_active_address")
			f.json(path, subUse, &json.RawMessage{})
		}
		// "Benim postalarım" is the caller's own: without an address DK has
		// none to change.
		writes := []struct{ path, body string }{
			{me("/messages/%d/read", f.m1), ""},
			{me("/messages/%d/trash", f.m1), ""},
			{me("/messages/batch"), `{"action": "read", "message_ids": [` + fmt.Sprint(f.m1) + `]}`},
			{me("/trash/empty"), ""},
		}
		for _, w := range writes {
			f.status("POST", w.path, subDK, w.body, 403, "mail.no_active_address")
		}
		// Someone else's view is never changed, by DK or anyone.
		for _, sub := range []string{subDK, subYK, subUse} {
			for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
				f.status(m, person(subUse, "/messages/%d/read", f.m1), sub, "", 403, "server.forbidden")
			}
			f.status("POST", person(subUse, "/messages/batch"), sub, `{"action": "read", "message_ids": [1]}`, 403, "server.forbidden")
			f.status("POST", person(subUse, "/trash/empty"), sub, "", 403, "server.forbidden")
		}
		// Only DK reads someone else's view; YK does not.
		for _, path := range []string{"/v1/people", person(subUse, "/threads"), person(subUse, "/messages/%d", f.m1), person(subUse, "/search?q=sponsor")} {
			f.status("GET", path, subYK, "", 403, "server.forbidden")
			f.status("GET", path, subUse, "", 403, "server.forbidden")
			f.json(path, subDK, &json.RawMessage{})
		}
		// No GET changes anything; a state change is a POST.
		if resp, _ := f.fetch("GET", me("/messages/%d/read", f.m1), subUse, ""); resp.StatusCode != 404 && resp.StatusCode != 405 {
			t.Errorf("GET of a change: %d", resp.StatusCode)
		}
	})

	t.Run("each view lists its own conversations", func(t *testing.T) {
		f.t = t
		var inbox mail.ThreadPage
		f.json(me("/threads"), subUse, &inbox)
		// The forged-From copy is received: in the inbox, not in sent.
		if !same(threadIDs(inbox), []int64{f.t1, f.t4}) || inbox.Total != 2 {
			t.Fatalf("Ayşe's inbox %+v", inbox)
		}
		row := inbox.Items[0]
		// Her row of T1 knows only her two messages: not Kağan's m3 (09:00)
		// nor the Bcc copy (08:30:01).
		if row.MessageCount != 2 || row.UnreadCount != 1 || row.LatestMessageID != f.sentReply ||
			!row.LastMessageAt.Equal(time.Date(2026, 12, 3, 8, 30, 0, 0, time.UTC)) || row.From.Address != ayse {
			t.Fatalf("Ayşe's T1 %+v", row)
		}
		var sent mail.ThreadPage
		f.json(me("/threads?view=sent"), subUse, &sent)
		if !same(threadIDs(sent), []int64{f.t1}) {
			t.Fatalf("Ayşe's sent %+v", sent)
		}
		var junk mail.ThreadPage
		f.json(me("/threads?view=junk"), subUse, &junk)
		if !same(threadIDs(junk), []int64{f.t5}) {
			t.Fatalf("Ayşe's junk %+v", junk)
		}
		var drafts mail.ThreadPage
		f.json(me("/threads?view=drafts"), subUse, &drafts)
		if drafts.Total != 0 {
			t.Fatalf("drafts %+v", drafts)
		}
		var kagansInbox mail.ThreadPage
		f.json(me("/threads"), subYK, &kagansInbox)
		if !same(threadIDs(kagansInbox), []int64{f.t1, f.t7}) || kagansInbox.Items[0].MessageCount != 2 ||
			!kagansInbox.Items[0].LastMessageAt.Equal(time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)) {
			t.Fatalf("Kağan's inbox %+v", kagansInbox)
		}
		var counts mail.Counts
		f.json(me("/counts"), subUse, &counts)
		if counts != (mail.Counts{Inbox: 2, Junk: 1}) {
			t.Fatalf("counts %+v", counts)
		}
		var page mail.ThreadPage
		f.json(me("/threads?page=2&page_size=1"), subUse, &page)
		if !same(threadIDs(page), []int64{f.t4}) || page.Total != 2 || page.PageSize != 1 {
			t.Fatalf("page 2 %+v", page)
		}
		f.json(me("/threads?page=9"), subUse, &page)
		if len(page.Items) != 0 || page.Total != 2 {
			t.Fatalf("past the end %+v", page)
		}
		var filtered mail.ThreadPage
		f.json(me("/threads?from=DIS%%20FIRMA&has_attachments=true"), subUse, &filtered)
		if !same(threadIDs(filtered), []int64{f.t1}) {
			t.Fatalf("from + attachments %+v", filtered)
		}
		f.json(me("/threads?to=dis2&after=2026-12-03&before=2026-12-04T00:00:00Z"), subUse, &filtered)
		if !same(threadIDs(filtered), []int64{f.t4}) {
			t.Fatalf("to + dates %+v", filtered)
		}
		f.json(me("/threads?after=2026-12-04"), subUse, &filtered)
		if filtered.Total != 0 {
			t.Fatalf("after %+v", filtered)
		}
		for _, q := range []string{"?view=spam", "?unread=maybe", "?page=0", "?page_size=101", "?after=yesterday", "?from=" + strings.Repeat("a", 201)} {
			f.status("GET", me("/threads%s", q), subUse, "", 400, "mail.bad_query")
		}
	})

	t.Run("a conversation shows only the view's messages", func(t *testing.T) {
		f.t = t
		var hers mail.Thread
		body := f.json(me("/threads/%d", f.t1), subUse, &hers)
		if !same(messageIDs(hers), []int64{f.m1, f.sentReply}) || !hers.Writable {
			t.Fatalf("Ayşe's T1 %s", body)
		}
		reply := hers.Messages[1]
		if !reply.Sent || reply.Via != "from" || len(reply.Bcc) != 1 || reply.Bcc[0].Address != kagan || !reply.State.Read {
			t.Fatalf("her reply %+v", reply)
		}
		if hers.Messages[0].Via != "to" || hers.Messages[0].Sent || hers.Messages[0].State.Read {
			t.Fatalf("m1 %+v", hers.Messages[0])
		}
		if strings.Contains(body, "Gizli teklif") || strings.Contains(body, "kotu@example.com") {
			t.Fatalf("Kağan's message shows in Ayşe's conversation: %s", body)
		}
		var his mail.Thread
		body = f.json(me("/threads/%d", f.t1), subYK, &his)
		if !same(messageIDs(his), []int64{f.deliveredReply, f.m3}) || his.Messages[0].Via != "bcc" {
			t.Fatalf("Kağan's T1 %s", body)
		}
		// Kağan was the Bcc: he is not shown the Bcc list, and nothing of
		// Ayşe's own messages.
		if strings.Contains(body, `"bcc":[`) || strings.Contains(body, "Merhaba") || strings.Contains(body, `"subject":"Sponsor görüşmesi"`) {
			t.Fatalf("Kağan sees more than his own: %s", body)
		}
		// Someone else's or a second copy: as if it did not exist.
		f.status("GET", me("/threads/%d", f.t7), subUse, "", 404, "mail.not_found")
		f.status("GET", me("/threads/99999"), subUse, "", 404, "mail.not_found")
		for _, id := range []int64{f.m7, f.m3, f.deliveredReply, f.m1dup, 99999} {
			f.status("GET", me("/messages/%d", id), subUse, "", 404, "mail.not_found")
			f.status("GET", me("/messages/%d/attachments/fake-attachment-000001", id), subUse, "", 404, "mail.not_found")
			f.status("GET", me("/messages/%d/remote-images/0", id), subUse, "", 404, "mail.not_found")
		}
		f.status("GET", me("/messages/abc"), subUse, "", 404, "mail.not_found")
		var forged handlers.MessageDetail
		f.json(me("/messages/%d", f.m4), subUse, &forged)
		if forged.Sent || forged.Via != "from" || forged.From.Address != ayse {
			t.Fatalf("the forged From %+v", forged.Message)
		}
	})

	t.Run("the body is made safe, attachments listed", func(t *testing.T) {
		f.t = t
		var m handlers.MessageDetail
		body := f.json(me("/messages/%d", f.m1), subUse, &m)
		if m.HTML == nil || !m.Writable {
			t.Fatalf("no html, or not writable in her own view: %s", body)
		}
		html := *m.HTML
		for _, bad := range []string{"<script", "onclick", "javascript:", "/v1/me/messages/1/trash", "url(", "evil.example", "10.0.0.1", strings.TrimPrefix(f.imageURL, "http://")} {
			if strings.Contains(html, bad) {
				t.Errorf("the body kept %q: %s", bad, html)
			}
		}
		byName := map[string]handlers.AttachmentInfo{}
		for _, a := range m.Attachments {
			byName[a.Name] = a
		}
		logo, pdf, svg, exe := byName["logo.png"], byName["rapor.pdf"], byName["resim.svg"], byName["faturafdp.exe"]
		if len(m.Attachments) != 4 || logo.ContentType != "image/png" || !logo.Inline || pdf.ContentType != "application/pdf" ||
			svg.ContentType != "application/octet-stream" || exe.ContentType != "application/octet-stream" {
			t.Fatalf("attachments %+v", m.Attachments)
		}
		base := fmt.Sprintf("/v1/me/messages/%d", f.m1)
		for _, want := range []string{
			`<img src="` + base + `/attachments/` + logo.ID + `?inline=1"/>`,
			`<img data-skymail-remote-src="` + base + `/remote-images/0"/>`,
			`<img data-skymail-remote-src="` + base + `/remote-images/1"/>`,
			`<p>Merhaba <b>Ayşe</b></p>`,
			`<div style="color: red">s</div>`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("want %s in %s", want, html)
			}
		}
		if len(m.RemoteImages) != 2 || m.RemoteImages[0] != base+"/remote-images/0" || m.RemoteImages[1] != base+"/remote-images/1" ||
			logo.URL != base+"/attachments/"+logo.ID {
			t.Fatalf("remote images %q, logo %q", m.RemoteImages, logo.URL)
		}

		check := func(path string, wantType, wantDisposition string, sandbox bool, wantBody []byte) {
			t.Helper()
			resp, got := f.fetch("GET", path, subUse, "")
			h := resp.Header
			if resp.StatusCode != 200 || h.Get("Content-Type") != wantType || !strings.HasPrefix(h.Get("Content-Disposition"), wantDisposition+";") ||
				h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store" ||
				(h.Get("Content-Security-Policy") == "sandbox") != sandbox || got != string(wantBody) {
				t.Errorf("%s: %d %v %q", path, resp.StatusCode, h, got)
			}
		}
		check(logo.URL+"?inline=1", "image/png", "inline", true, pngBytes)
		check(logo.URL, "image/png", "attachment", true, pngBytes)
		// A PDF downloads, inline=1 or not, and is sandboxed like the rest (SPEC §6.6: never previewed).
		check(pdf.URL+"?inline=1", "application/pdf", "attachment", true, []byte("%PDF-1.7 rapor"))
		check(pdf.URL, "application/pdf", "attachment", true, []byte("%PDF-1.7 rapor"))
		check(svg.URL+"?inline=1", "application/octet-stream", "attachment", true, []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`))
		check(exe.URL, "application/octet-stream", "attachment", true, []byte("MZ"))
		resp, _ := f.fetch("GET", exe.URL, subUse, "")
		if d := resp.Header.Get("Content-Disposition"); !strings.Contains(d, "faturafdp.exe") || strings.ContainsRune(d, '\u202e') {
			t.Errorf("bidi name: %q", d)
		}
		f.status("GET", base+"/attachments/fake-attachment-999999", subUse, "", 404, "mail.attachment_not_found")
		// Kağan cannot reach Ayşe's attachment by its id.
		f.status("GET", logo.URL, subYK, "", 404, "mail.not_found")

		// The remote image, through SkyMail.
		resp, got := f.fetch("GET", base+"/remote-images/0", subUse, "")
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || got != string(pngBytes) ||
			resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Content-Security-Policy") != "sandbox" {
			t.Errorf("remote image: %d %v", resp.StatusCode, resp.Header)
		}
		// The proxy reaches nothing inside: 10.0.0.1 is refused.
		f.status("GET", base+"/remote-images/1", subUse, "", 404, "mail.image_unavailable")
		f.status("GET", base+"/remote-images/2", subUse, "", 404, "mail.image_unavailable")
		f.status("GET", base+"/remote-images/x", subUse, "", 404, "mail.image_unavailable")
	})

	t.Run("a message indexed without its body opens without it while Graph still refuses", func(t *testing.T) {
		f.t = t
		ctx := context.Background()
		var graphID, text string
		if err := f.db.Pool.QueryRow(ctx, `SELECT graph_id, body_text FROM messages WHERE id = $1`, f.m7).Scan(&graphID, &text); err != nil {
			t.Fatal(err)
		}
		path := me("/messages/%d", f.m7)
		// Its body was read once: a refusal now is Graph's trouble.
		f.fake.FailNextOn("/"+graphID, 1, 400, "ErrorX", "")
		f.status("GET", path, subYK, "", 503, "")
		set := func(failure *string, text string) {
			t.Helper()
			if _, err := f.db.Pool.Exec(ctx, `UPDATE messages SET body_failure = $2, body_text = $3 WHERE id = $1`, f.m7, failure, text); err != nil {
				t.Fatal(err)
			}
		}
		failure := "graph: 400 ErrorX"
		set(&failure, "")
		defer set(nil, text)
		for _, status := range []int{400, 410, 500} {
			f.fake.FailNextOn("/"+graphID, 1, status, "ErrorX", "")
			var m handlers.MessageDetail
			body := f.json(path, subYK, &m)
			if !m.BodyUnavailable || m.HTML != nil || m.Text == nil || *m.Text != "" {
				t.Fatalf("%d: %s", status, body)
			}
		}
		f.fake.FailNextOn("/"+graphID, 1, 403, "ErrorAccessDenied", "")
		f.status("GET", path, subYK, "", 503, "")
		// Graph gives it again: it is shown.
		var m handlers.MessageDetail
		if body := f.json(path, subYK, &m); m.BodyUnavailable || m.HTML == nil {
			t.Fatalf("readable again: %s", body)
		}
	})

	t.Run("search goes through access", func(t *testing.T) {
		f.t = t
		find := func(sub, q string) []int64 {
			t.Helper()
			var p mail.ThreadPage
			f.json(me("/search?q=%s", q), sub, &p)
			return threadIDs(p)
		}
		if got := find(subUse, "sponsor"); !same(got, []int64{f.t1}) {
			t.Errorf("sponsor: %v", got)
		}
		// Turkish letters folded both ways.
		if got := find(subUse, "gorusmesi"); !same(got, []int64{f.t1}) {
			t.Errorf("gorusmesi: %v", got)
		}
		if got := find(subUse, "TE%C5%9EEKK%C3%9CRLER"); !same(got, []int64{f.t1}) {
			t.Errorf("TEŞEKKÜRLER: %v", got)
		}
		// Kağan's message in her conversation is not found by her; by him it is.
		if got := find(subUse, "gizliteklif"); len(got) != 0 {
			t.Errorf("Ayşe found Kağan's message: %v", got)
		}
		if got := find(subYK, "gizliteklif"); !same(got, []int64{f.t1}) {
			t.Errorf("Kağan's own: %v", got)
		}
		// The Bcc of her reply names Kağan; search does not read Bcc.
		if got := find(subUse, "kivanc"); len(got) != 0 {
			t.Errorf("found by a Bcc: %v", got)
		}
		// An address in its parts; junk only when asked.
		if got := find(subUse, "example"); !same(got, []int64{f.t1, f.t4}) {
			t.Errorf("example: %v", got)
		}
		var p mail.ThreadPage
		f.json(me("/search?q=odul&view=junk"), subUse, &p)
		if !same(threadIDs(p), []int64{f.t5}) {
			t.Errorf("junk: %+v", p)
		}
		f.json(me("/search?q=sponsor&from=nobody"), subUse, &p)
		if p.Total != 0 {
			t.Errorf("filtered out: %+v", p)
		}
		// The folding never leaves I to the locale's lower() (ı in Turkish).
		var folded string
		if err := f.db.Pool.QueryRow(context.Background(), `SELECT skymail_fold('IŞIK İzmir ılık ÇĞÖÜ Âşık')`).Scan(&folded); err != nil || folded != "isik izmir ilik cgou asik" {
			t.Errorf("skymail_fold: %q %v", folded, err)
		}
		f.status("GET", me("/search?q=%%20"), subUse, "", 400, "mail.bad_search")
		f.status("GET", me("/search"), subUse, "", 400, "mail.bad_search")
		f.status("GET", me("/search?q=a&view=spam"), subUse, "", 400, "mail.bad_query")
	})

	t.Run("DK reads every person, changes nothing, is logged", func(t *testing.T) {
		f.t = t
		var people []mail.Person
		body := f.json("/v1/people", subDK, &people)
		if len(people) != 3 || people[0].Address != ayse || people[0].Sub != subUse || people[1].Address != eskiUye || people[2].Sub != subYK {
			t.Fatalf("people %+v", people)
		}
		// Names from core; a person core names not comes without one.
		if people[0].Name != "Ayşe Yılmaz" || people[2].Name != "Kağan Kıvanç" || people[1].Name != "" ||
			strings.Count(body, `"name"`) != 2 {
			t.Fatalf("names: %s", body)
		}
		var inbox mail.ThreadPage
		f.json(person(subUse, "/threads"), subDK, &inbox)
		if !same(threadIDs(inbox), []int64{f.t1, f.t4}) {
			t.Fatalf("Ayşe's inbox for DK %+v", inbox)
		}
		var thread mail.Thread
		body = f.json(person(subUse, "/threads/%d", f.t1), subDK, &thread)
		if !same(messageIDs(thread), []int64{f.m1, f.sentReply}) || strings.Contains(body, `"bcc":[`) || strings.Contains(body, `"via"`) ||
			!strings.Contains(body, `"writable":false`) {
			t.Fatalf("DK's T1: %s", body)
		}
		var m4 handlers.MessageDetail
		body = f.json(person(subUse, "/messages/%d", f.m4), subDK, &m4)
		if m4.HTML == nil || strings.Contains(body, `"via"`) || !strings.Contains(body, `"writable":false`) {
			t.Fatalf("DK's m4: %s", body)
		}
		var reply handlers.MessageDetail
		body = f.json(person(subUse, "/messages/%d", f.sentReply), subDK, &reply)
		if !reply.Sent || strings.Contains(body, `"bcc":[`) || strings.Contains(body, "kagan.kivanc") {
			t.Fatalf("DK was shown the Bcc: %s", body)
		}
		var att handlers.MessageDetail
		f.json(person(subUse, "/messages/%d", f.m1), subDK, &att)
		resp, _ := f.fetch("GET", att.Attachments[1].URL, subDK, "")
		if resp.StatusCode != 200 || !strings.HasPrefix(att.Attachments[1].URL, person(subUse, "/messages/%d/attachments/", f.m1)) {
			t.Fatalf("DK's attachment %q: %d", att.Attachments[1].URL, resp.StatusCode)
		}
		// Reading changed nothing of Ayşe's.
		var hers handlers.MessageDetail
		f.json(me("/messages/%d", f.m4), subUse, &hers)
		if hers.State.Read {
			t.Fatal("DK's reading marked it read")
		}
		// A remote image of hers, through the proxy, for DK.
		if resp, _ := f.fetch("GET", person(subUse, "/messages/%d/remote-images/0", f.m1), subDK, ""); resp.StatusCode != 200 {
			t.Fatalf("DK's remote image: %d", resp.StatusCode)
		}
		var found mail.ThreadPage
		f.json(person(subUse, "/search?q=sponsor&from=dis"), subDK, &found)
		if !same(threadIDs(found), []int64{f.t1}) {
			t.Fatalf("DK's search %+v", found)
		}
		f.json(person(subUse, "/threads?view=sent&page=1&page_size=20"), subDK, &found)
		// Every opening, list and search of DK is in the audit log, with
		// what was searched for.
		view := "person:" + subUse
		for _, line := range []struct {
			what  string
			where string
			args  []any
		}{
			{"message opened", `action = 'mail.message_opened' AND target = $3`, []any{fmt.Sprintf("message:%d", f.m4)}},
			{"thread opened", `action = 'mail.thread_opened' AND target = $3`, []any{fmt.Sprintf("thread:%d", f.t1)}},
			{"attachment opened", `action = 'mail.attachment_opened' AND target = $3 AND details->>'attachment' = $4`,
				[]any{fmt.Sprintf("message:%d", f.m1), att.Attachments[1].ID}},
			{"remote image opened", `action = 'mail.remote_image_opened' AND target = $3 AND details->>'image' = '0'`,
				[]any{fmt.Sprintf("message:%d", f.m1)}},
			{"list", `action = 'mail.threads_listed' AND target = $3 AND details->>'folder' = 'sent' AND details->>'page' = '1' AND details->>'page_size' = '20'`,
				[]any{view}},
			{"search", `action = 'mail.searched' AND target = $3 AND details->>'q' = 'sponsor' AND details->>'from' = 'dis' AND details->>'folder' = 'all'`,
				[]any{view}},
		} {
			var n int
			args := append([]any{subDK, view}, line.args...)
			if err := f.db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE actor_sub = $1 AND details->>'view' = $2 AND `+line.where,
				args...).Scan(&n); err != nil || n != 1 {
				t.Errorf("audit: %s: %d lines %v", line.what, n, err)
			}
		}
		// A person's own reading and searching is not logged.
		var own int
		_ = f.db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE actor_sub IN ($1, $2) AND action LIKE 'mail.%'`, subUse, subYK).Scan(&own)
		if own != 0 {
			t.Fatalf("a person's own reading was logged: %d", own)
		}
		// Kağan's message is not in Ayşe's view for DK either.
		f.status("GET", person(subUse, "/messages/%d", f.m7), subDK, "", 404, "mail.not_found")
		f.status("GET", person("6f1c2b0e-8a52-4a3e-9d0e-1f2a3b4c5d6e", "/threads"), subDK, "", 404, "mail.person_not_found")
		f.status("GET", person("not-a-uuid", "/threads"), subDK, "", 404, "mail.person_not_found")
	})

	t.Run("DK's reading is shown to YK and DK, nothing else of the log", func(t *testing.T) {
		f.t = t
		// A line that is not DK reading (an address given) is never shown.
		const path = "/v1/audit/mail-access"
		f.status("GET", path, "", "", 401, "")
		f.status("GET", path, subUse, "", 403, "server.forbidden")
		f.status("GET", path, subNoRole, "", 403, "server.forbidden")
		f.status("GET", path+"?page_size=101", subYK, "", 400, "mail.bad_query")
		f.status("GET", path+"?page=0", subDK, "", 400, "mail.bad_query")
		var all mail.AccessPage
		for _, sub := range []string{subYK, subDK} {
			f.json(path+"?page_size=100", sub, &all)
			if all.HasMore || len(all.Items) == 0 {
				t.Fatalf("as %s: %+v", sub, all)
			}
		}
		actions := map[string]bool{}
		for i, a := range all.Items {
			actions[a.Action] = true
			if a.ActorSub != subDK || !strings.HasPrefix(a.Action, "mail.") || a.Action == mail.AuditAssigned {
				t.Fatalf("line %d: %+v", i, a)
			}
			if _, ok := a.Details["view"]; ok {
				t.Fatalf("line %d keeps the view in details: %+v", i, a)
			}
			if i > 0 && all.Items[i-1].At.Before(a.At) {
				t.Fatalf("not newest first at %d", i)
			}
		}
		for _, want := range []string{"mail.message_opened", "mail.thread_opened", "mail.attachment_opened", "mail.remote_image_opened", "mail.threads_listed", "mail.searched"} {
			if !actions[want] {
				t.Errorf("no %s line in %+v", want, actions)
			}
		}
		// Who read whose, by name; what was opened, by id.
		var opened *mail.Access
		for i := range all.Items {
			if a := all.Items[i]; a.Action == "mail.message_opened" && a.MessageID != nil && *a.MessageID == f.m4 {
				opened = &all.Items[i]
			}
		}
		if opened == nil || opened.Box != "person" || opened.PersonSub != subUse || opened.PersonName != "Ayşe Yılmaz" || opened.ThreadID != nil {
			t.Fatalf("message opened: %+v", opened)
		}
		var searched *mail.Access
		for i := range all.Items {
			if a := all.Items[i]; a.Action == "mail.searched" {
				searched = &all.Items[i]
			}
		}
		if searched == nil || searched.Details["q"] != "sponsor" || searched.MessageID != nil {
			t.Fatalf("search: %+v", searched)
		}
		// DK's reading of the team box is a line too; YK's is not.
		f.json("/v1/team/threads?view=open", subYK, &json.RawMessage{})
		f.json("/v1/team/threads?view=open", subDK, &json.RawMessage{})
		var first mail.AccessPage
		f.json(path+"?page_size=1", subYK, &first)
		if len(first.Items) != 1 || !first.HasMore || first.Items[0].Box != "team" || first.Items[0].PersonSub != "" ||
			first.Items[0].Action != "mail.threads_listed" || first.Items[0].ActorSub != subDK {
			t.Fatalf("team line: %+v", first)
		}
		var second mail.AccessPage
		f.json(path+"?page_size=1&page=2", subYK, &second)
		if len(second.Items) != 1 || second.Items[0].ID == first.Items[0].ID {
			t.Fatalf("second page: %+v", second)
		}
	})

	t.Run("core not answering: DK's list of people still comes, without names", func(t *testing.T) {
		f.t = t
		env := map[string]string{"CORE_URL": "http://127.0.0.1:1", "KEYCLOAK_SERVICE_CLIENT_SECRET": "x"}
		names, err := core.FromEnv(func(key string) string { return env[key] }, "http://127.0.0.1:1/realms/e-skylab")
		if err != nil || names == nil {
			t.Fatalf("names: %v", err)
		}
		app := newApp(appDeps{
			Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
			Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
			TrustedProxies: []string{"127.0.0.0/8"},
			Mail:           handlers.NewMail(mail.NewStore(f.db.Pool), nil, addresses.Mailbox, imageproxy.New(), time.Now).WithNames(names),
		})
		status, body := client{t: t, app: app}.do(fiber.MethodGet, "/v1/people", subDK, "")
		var people []mail.Person
		if err := json.Unmarshal([]byte(body), &people); status != 200 || err != nil || len(people) != 3 || strings.Contains(body, `"name"`) {
			t.Fatalf("%d %s", status, body)
		}
	})

	t.Run("state is the view's own", func(t *testing.T) {
		f.t = t
		post := func(path, sub, body string) string {
			t.Helper()
			resp, got := f.fetch("POST", path, sub, body)
			if resp.StatusCode != 200 {
				t.Fatalf("POST %s: %d %s", path, resp.StatusCode, got)
			}
			return got
		}
		if got := post(me("/messages/%d/read", f.m1), subUse, ""); !strings.Contains(got, `"read":true`) {
			t.Fatalf("read: %s", got)
		}
		var counts mail.Counts
		f.json(me("/counts"), subUse, &counts)
		if counts.Inbox != 1 {
			t.Fatalf("after reading %+v", counts)
		}
		// Someone else's, or nonsense: nothing changes.
		f.status("POST", me("/messages/%d/read", f.m7), subUse, "", 404, "mail.not_found")
		f.status("POST", me("/messages/%d/bogus", f.m1), subUse, "", 404, "")
		var his handlers.MessageDetail
		f.json(me("/messages/%d", f.m7), subYK, &his)
		if his.State.Read {
			t.Fatal("Ayşe's request marked Kağan's message")
		}
		batch := func(body string) (int, string) {
			resp, got := f.fetch("POST", me("/messages/batch"), subUse, body)
			return resp.StatusCode, got
		}
		if status, got := batch(fmt.Sprintf(`{"action": "star", "message_ids": [%d, %d]}`, f.m1, f.m3)); status != 404 || !strings.Contains(got, "mail.not_found") {
			t.Fatalf("a batch with someone else's: %d %s", status, got)
		}
		var m1 handlers.MessageDetail
		f.json(me("/messages/%d", f.m1), subUse, &m1)
		if m1.State.Starred {
			t.Fatal("the refused batch starred m1")
		}
		if status, got := batch(fmt.Sprintf(`{"action": "star", "thread_ids": [%d]}`, f.t1)); status != 200 || got != `{"changed":2}` {
			t.Fatalf("star T1: %d %s", status, got)
		}
		for _, bad := range []string{`{}`, `{"action": "star"}`, `{"action": "fly", "message_ids": [1]}`, `not json`} {
			if status, got := batch(bad); status != 400 || !strings.Contains(got, "mail.bad_batch") {
				t.Errorf("%s: %d %s", bad, status, got)
			}
		}
		var starred mail.ThreadPage
		f.json(me("/threads?view=starred"), subUse, &starred)
		if !same(threadIDs(starred), []int64{f.t1}) || !starred.Items[0].Starred {
			t.Fatalf("starred %+v", starred)
		}
		var hisThread mail.Thread
		f.json(me("/threads/%d", f.t1), subYK, &hisThread)
		for _, m := range hisThread.Messages {
			if m.State.Starred {
				t.Fatal("Ayşe's star shows in Kağan's view")
			}
		}
		post(me("/messages/%d/archive", f.m4), subUse, "")
		var archive, inbox mail.ThreadPage
		f.json(me("/threads?view=archive"), subUse, &archive)
		f.json(me("/threads"), subUse, &inbox)
		if !same(threadIDs(archive), []int64{f.t4}) || !same(threadIDs(inbox), []int64{f.t1}) {
			t.Fatalf("archive %v inbox %v", threadIDs(archive), threadIDs(inbox))
		}
		post(me("/messages/%d/trash", f.m5), subUse, "")
		var trash, junk mail.ThreadPage
		f.json(me("/threads?view=trash"), subUse, &trash)
		f.json(me("/threads?view=junk"), subUse, &junk)
		if !same(threadIDs(trash), []int64{f.t5}) || junk.Total != 0 {
			t.Fatalf("trash %v junk %v", threadIDs(trash), threadIDs(junk))
		}
		if got := post(me("/trash/empty"), subUse, ""); got != `{"hidden":1}` {
			t.Fatalf("empty: %s", got)
		}
		f.status("GET", me("/messages/%d", f.m5), subUse, "", 404, "mail.not_found")
		f.status("POST", me("/messages/%d/restore", f.m5), subUse, "", 404, "mail.not_found")
		f.json(me("/threads?view=trash"), subUse, &trash)
		if trash.Total != 0 {
			t.Fatalf("trash after emptying %+v", trash)
		}
		// DK still sees it, in her trash, marked hidden.
		var hidden handlers.MessageDetail
		f.json(person(subUse, "/messages/%d", f.m5), subDK, &hidden)
		if !hidden.State.Hidden || !hidden.State.Trashed {
			t.Fatalf("DK's view of the hidden message %+v", hidden.State)
		}
		f.json(person(subUse, "/threads?view=trash"), subDK, &trash)
		if !same(threadIDs(trash), []int64{f.t5}) {
			t.Fatalf("DK's trash %+v", trash)
		}
	})

	t.Run("a released address closes the mailbox at once", func(t *testing.T) {
		f.t = t
		var mine mail.ThreadPage
		f.json(me("/threads"), subMember, &mine)
		if !same(threadIDs(mine), []int64{f.t8}) {
			t.Fatalf("before %+v", mine)
		}
		f.clock = f.clock.Add(30 * time.Minute)
		if _, err := addresses.NewStore(f.db.Pool).Release(context.Background(), subYK, eskiUye, f.clock); err != nil {
			t.Fatal(err)
		}
		f.status("GET", me("/threads"), subMember, "", 403, "mail.no_active_address")
		f.status("GET", me("/messages/%d", f.m8), subMember, "", 403, "mail.no_active_address")
		// DK still reads what came while it was theirs.
		f.json(person(subMember, "/threads"), subDK, &mine)
		if !same(threadIDs(mine), []int64{f.t8}) {
			t.Fatalf("DK after the release %+v", mine)
		}
		var people []mail.Person
		f.json("/v1/people", subDK, &people)
		for _, p := range people {
			if p.Sub == subMember {
				t.Fatalf("a released address is listed: %+v", people)
			}
		}
		// include=former lists them after the active ones, with the address
		// they had and when it stopped being theirs: the way to their mail.
		var all []mail.Person
		body := f.json("/v1/people?include=former", subDK, &all)
		if len(all) != len(people)+1 || !reflect.DeepEqual(all[:len(people)], people) {
			t.Fatalf("include=former: %s", body)
		}
		last := all[len(all)-1]
		if last.Sub != subMember || last.Address != eskiUye || !last.Former || last.ActiveUntil == nil || !last.ActiveUntil.Equal(f.clock) ||
			strings.Count(body, `"former":true`) != 1 {
			t.Fatalf("the former owner: %s", body)
		}
		f.status("GET", "/v1/people?include=everyone", subDK, "", 400, "mail.bad_query")
		for _, sub := range []string{subYK, subUse} {
			f.status("GET", "/v1/people?include=former", sub, "", 403, "server.forbidden")
		}
	})

	t.Run("a DK member with an address keeps their own mailbox", func(t *testing.T) {
		f.t = t
		const deniz = "deniz.kurul@yildizskylab.com"
		ctx := context.Background()
		store := addresses.NewStore(f.db.Pool)
		if _, err := store.AssignMember(ctx, subYK, deniz, subDK, ykMember, f.clock); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmMember(ctx, subYK, deniz, subDK, ykMember, f.clock); err != nil {
			t.Fatal(err)
		}
		f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: "dis@example.com"}, To: []graph.EmailAddress{{Address: deniz}},
			Subject: "Denetim toplantısı", ReceivedAt: f.clock.Add(10 * time.Minute), HTML: "<p>d</p>"})
		f.clock = f.clock.Add(15 * time.Minute)
		if err := f.r.Poll(ctx); err != nil {
			t.Fatal(err)
		}
		own, thread := f.ids(`subject = 'Denetim toplantısı'`)
		var inbox mail.ThreadPage
		f.json(me("/threads"), subDK, &inbox)
		if !same(threadIDs(inbox), []int64{thread}) || inbox.Items[0].UnreadCount != 1 {
			t.Fatalf("DK's own inbox %+v", inbox)
		}
		for _, action := range []string{"read", "star", "archive", "trash"} {
			if resp, got := f.fetch("POST", me("/messages/%d/%s", own, action), subDK, ""); resp.StatusCode != 200 {
				t.Fatalf("%s: %d %s", action, resp.StatusCode, got)
			}
		}
		if resp, got := f.fetch("POST", me("/messages/batch"), subDK, fmt.Sprintf(`{"action": "unstar", "thread_ids": [%d]}`, thread)); resp.StatusCode != 200 || got != `{"changed":1}` {
			t.Fatalf("batch: %d %s", resp.StatusCode, got)
		}
		if resp, got := f.fetch("POST", me("/trash/empty"), subDK, ""); resp.StatusCode != 200 || got != `{"hidden":1}` {
			t.Fatalf("empty: %d %s", resp.StatusCode, got)
		}
		f.status("GET", me("/messages/%d", own), subDK, "", 404, "mail.not_found")
		// Their own only: Ayşe's message is not theirs to change, through
		// either door.
		f.status("POST", me("/messages/%d/read", f.m4), subDK, "", 404, "mail.not_found")
		f.status("POST", person(subUse, "/messages/%d/read", f.m4), subDK, "", 403, "server.forbidden")
		var hers handlers.MessageDetail
		f.json(me("/messages/%d", f.m4), subUse, &hers)
		if hers.State.Read {
			t.Fatal("DK changed Ayşe's state")
		}
	})

	t.Run("the API document lists the routes", func(t *testing.T) {
		f.t = t
		_, body := f.fetch("GET", "/docs/openapi.json", "", "")
		for _, path := range []string{`"/v1/me/threads"`, `"/v1/me/threads/{id}"`, `"/v1/me/messages/{id}"`, `"/v1/me/messages/{id}/attachments/{aid}"`,
			`"/v1/me/messages/{id}/remote-images/{n}"`, `"/v1/me/messages/{id}/{action}"`, `"/v1/me/messages/batch"`, `"/v1/me/trash/empty"`,
			`"/v1/me/search"`, `"/v1/me/counts"`, `"/v1/people"`, `"/v1/people/{sub}/threads"`, `"/v1/people/{sub}/messages/{id}"`,
			`"/v1/people/{sub}/messages/{id}/attachments/{aid}"`, `"/v1/people/{sub}/search"`} {
			if !strings.Contains(body, path) {
				t.Errorf("missing %s", path)
			}
		}
	})
}
