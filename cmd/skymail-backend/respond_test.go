package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
)

// messageID is the id of the received message subject in sub's view.
func (f *sendFixture) messageID(sub, subject string) int64 {
	f.t.Helper()
	var id int64
	if err := f.db.Pool.QueryRow(context.Background(), `SELECT m.id FROM messages m JOIN access a ON a.message_id = m.id
		WHERE m.subject = $1 AND a.view = 'person:' || $2 AND m.direction = 'received'`, subject, sub).Scan(&id); err != nil {
		f.t.Fatalf("%s in %s's view: %v", subject, sub, err)
	}
	return id
}

// respond posts m as sub's reply (kind reply, reply-all or forward) to the
// message id under key.
func (f *sendFixture) respond(sub, key, kind string, id int64, m any) answer {
	f.t.Helper()
	raw, _ := json.Marshal(m)
	return f.request("POST", "/v1/me/messages/"+strconv.FormatInt(id, 10)+"/"+kind, sub,
		map[string]string{"Content-Type": "application/json", "Idempotency-Key": key}, raw)
}

// lastBody is the body of the last request of method whose path ends with
// suffix.
func (f *sendFixture) lastBody(method, suffix string) []byte {
	var out []byte
	for _, r := range f.fake.Requests() {
		if r.Method == method && strings.HasSuffix(r.Path, suffix) {
			out = r.Body
		}
	}
	return out
}

func TestRespondingToMessages(t *testing.T) {
	f := newSendFixture(t)
	ctx := context.Background()
	run := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			f.t = t
			fn(t)
		})
	}
	addr := func(list ...string) []graph.EmailAddress {
		var out []graph.EmailAddress
		for _, a := range list {
			out = append(out, graph.EmailAddress{Address: a})
		}
		return out
	}
	pdf := []byte("%PDF-1.7 teklif")
	f.clock = f.clock.Add(time.Minute)
	f.fake.Deliver(fakegraph.Inbound{
		From: graph.EmailAddress{Name: "Sponsor", Address: sponsor}, ReplyTo: addr("yanit@example.com"),
		To: addr(kagan, addresses.Mailbox), Cc: addr(ayse), Subject: "Teklif", InternetMessageID: "<teklif@example.com>",
		HTML: `<p onclick="x()">Asıl metin <img src="cid:logo"></p><script>alert(1)</script>`,
		Attachments: []graph.Attachment{
			{Name: "logo.png", ContentType: "image/png", IsInline: true, ContentID: "logo", ContentBytes: []byte("png")},
			{Name: "teklif.pdf", ContentType: "application/pdf", ContentBytes: pdf},
		},
	})
	f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: sponsor}, To: addr(ayse), Subject: "Yalnız Ayşe", HTML: "<p>a</p>"})
	f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: sponsor}, To: addr(kagan), Subject: "Kurulum", HTML: "<p>k</p>",
		Attachments: []graph.Attachment{{Name: "kurulum.exe", ContentType: "application/octet-stream", ContentBytes: []byte("x")}}})
	f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: sponsor}, To: addr(kagan), Subject: "Fatura", HTML: "<p>f</p>",
		Attachments: []graph.Attachment{{Name: "fatura.pdf", ContentType: "application/pdf", ContentBytes: []byte("MZ\x90\x00program")}}})
	f.clock = f.clock.Add(2 * time.Minute)
	f.poll()
	teklif, yalnizAyse := f.messageID(subYK, "Teklif"), f.messageID(subUse, "Yalnız Ayşe")
	path := "/v1/me/messages/" + strconv.FormatInt(teklif, 10)

	run("compose: the defaults of a reply, a reply to all and a forward", func(t *testing.T) {
		for mode, want := range map[string]send.Compose{
			"reply":     {From: kagan, To: []send.Recipient{{Address: "yanit@example.com"}}, Cc: []send.Recipient{}, Subject: "RE: Teklif", Attachments: []send.CarriedAttachment{}},
			"reply-all": {From: kagan, To: []send.Recipient{{Address: "yanit@example.com"}}, Cc: []send.Recipient{{Address: ayse}}, Subject: "RE: Teklif", Attachments: []send.CarriedAttachment{}},
			"forward":   {From: kagan, To: []send.Recipient{}, Cc: []send.Recipient{}, Subject: "FW: Teklif"},
		} {
			a := f.request("GET", path+"/compose?mode="+mode, subYK, nil, nil)
			f.want(a, 200, "")
			var got send.Compose
			_ = json.Unmarshal([]byte(a.body), &got)
			if mode == "forward" {
				if len(got.Attachments) != 1 || got.Attachments[0].Name != "teklif.pdf" || got.Attachments[0].ContentType != "application/pdf" {
					t.Fatalf("forward: %s", a.body)
				}
				got.Attachments = nil
			}
			gotRaw, _ := json.Marshal(got)
			wantRaw, _ := json.Marshal(want)
			if string(gotRaw) != string(wantRaw) || a.header.Get("Cache-Control") != "no-store" {
				t.Errorf("%s: %s, want %s", mode, gotRaw, wantRaw)
			}
		}
		f.want(f.request("GET", path+"/compose?mode=bogus", subYK, nil, nil), 400, "mail.bad_query")
		f.want(f.request("GET", "/v1/me/messages/"+strconv.FormatInt(yalnizAyse, 10)+"/compose?mode=reply", subYK, nil, nil), 404, "mail.not_found")
	})

	run("a reply: from written out, Graph's quote made safe, only the caller's attachments, in the conversation", func(t *testing.T) {
		f.later()
		key := f.key()
		a := f.respond(subYK, key, "reply", teklif, map[string]any{"body": map[string]string{"content_type": "html", "content": "<p>Teşekkürler</p>"}})
		f.want(a, 202, "")
		s := a.send(t)
		if s.State != send.StateSent || s.From != kagan || s.Recipients != 1 || s.Attachments != 0 {
			t.Fatalf("%+v", s)
		}
		var asked struct {
			Message struct{ From graph.Recipient } `json:"message"`
		}
		if err := json.Unmarshal(f.lastBody("POST", "/createReply"), &asked); err != nil || asked.Message.From.EmailAddress.Address != kagan {
			t.Fatalf("from is written out in createReply: %s", f.lastBody("POST", "/createReply"))
		}
		// SkyMail sets the UUID; In-Reply-To and References are Exchange's.
		patch := string(f.lastBody("PATCH", ""))
		if !strings.Contains(patch, s.ID.String()) || strings.Contains(patch, "0x1042") || strings.Contains(patch, "0x1039") {
			t.Fatalf("the draft's change: %s", patch)
		}
		copies := f.sentCopies("RE: Teklif")
		if len(copies) != 1 {
			t.Fatalf("%d sent", len(copies))
		}
		c := copies[0]
		body := c.Body.Content
		if c.From.EmailAddress.Address != kagan || len(c.ToRecipients) != 1 || c.ToRecipients[0].EmailAddress.Address != "yanit@example.com" ||
			len(c.CcRecipients) != 0 || len(c.Attachments) != 0 || c.Property(graph.InReplyToProperty) != "<teklif@example.com>" ||
			!strings.HasPrefix(body, "<p>Teşekkürler</p>") || !strings.Contains(body, "Asıl metin") ||
			strings.Contains(body, "script") || strings.Contains(body, "onclick") || strings.Contains(body, "cid:") {
			t.Fatalf("the sent reply: %+v\n%s", c, body)
		}
		// The reader confirms it, in the original's conversation.
		f.clock = f.clock.Add(2 * time.Minute)
		f.poll()
		a = f.request("GET", "/v1/me/sends/"+s.ID.String(), subYK, nil, nil)
		got := a.send(t)
		if got.State != send.StateConfirmed || got.MessageID == nil {
			t.Fatalf("after the reader: %s", a.body)
		}
		if n := f.count(`SELECT count(DISTINCT thread_id) FROM messages WHERE id IN ($1, $2)`, teklif, *got.MessageID); n != 1 {
			t.Fatal("the reply is not in the original's conversation")
		}
		// The same request again sends nothing.
		again := f.respond(subYK, key, "reply", teklif, map[string]any{"body": map[string]string{"content_type": "html", "content": "<p>Teşekkürler</p>"}})
		if again.status != 202 || again.header.Get("Idempotent-Replayed") != "true" || len(f.sentCopies("RE: Teklif")) != 1 {
			t.Fatalf("replayed: %d %v", again.status, again.header)
		}
		// The same text to all is another request.
		f.want(f.respond(subYK, key, "reply-all", teklif, map[string]any{"body": map[string]string{"content_type": "html", "content": "<p>Teşekkürler</p>"}}),
			422, "mail.idempotency_key_reused")
		f.noContent("Teşekkürler", "Asıl metin", "yanit@example.com")
	})

	run("reply to all without the quote; lists given are used as they are", func(t *testing.T) {
		f.later()
		a := f.respond(subYK, f.key(), "reply-all", teklif, map[string]any{"subject": "Hepsine", "quote": false,
			"body": map[string]string{"content_type": "text", "content": "Satır <1>"}})
		f.want(a, 202, "")
		c := f.sentCopies("Hepsine")
		if len(c) != 1 || len(c[0].ToRecipients) != 1 || len(c[0].CcRecipients) != 1 || c[0].CcRecipients[0].EmailAddress.Address != ayse ||
			strings.Contains(c[0].Body.Content, "Asıl metin") || !strings.Contains(c[0].Body.Content, "Satır &lt;1&gt;") {
			t.Fatalf("%+v", c)
		}
		f.clock = f.clock.Add(time.Minute)
		a = f.respond(subYK, f.key(), "reply-all", teklif, map[string]any{"subject": "Yalnız X", "to": []map[string]string{{"address": "x@example.com"}},
			"cc": []map[string]string{}, "body": map[string]string{"content": "<p>x</p>"}})
		f.want(a, 202, "")
		c = f.sentCopies("Yalnız X")
		if len(c) != 1 || len(c[0].ToRecipients) != 1 || c[0].ToRecipients[0].EmailAddress.Address != "x@example.com" || len(c[0].CcRecipients) != 0 {
			t.Fatalf("%+v", c)
		}
		// Ayşe, in Cc, gets her copy.
		f.clock = f.clock.Add(2 * time.Minute)
		f.poll()
		f.messageID(subUse, "Hepsine")
	})

	run("only a message one sees, only from one's own address; DK answers nothing", func(t *testing.T) {
		f.later()
		before, sends := len(f.fake.Requests()), f.count(`SELECT count(*) FROM sends`)
		body := map[string]any{"body": map[string]string{"content": "<p>x</p>"}}
		for _, kind := range []string{"reply", "reply-all", "forward"} {
			f.want(f.respond(subYK, f.key(), kind, yalnizAyse, body), 404, "mail.not_found")
		}
		f.want(f.respond(subYK, f.key(), "reply", 987654, body), 404, "mail.not_found")
		f.want(f.respond(subYK, f.key(), "reply", teklif, map[string]any{"from": ayse, "body": map[string]string{"content": "x"}}), 403, "mail.from_not_allowed")
		f.want(f.respond(subYK, f.key(), "reply", teklif, map[string]any{"from": addresses.Mailbox, "body": map[string]string{"content": "x"}}), 403, "mail.from_not_allowed")
		f.want(f.respond(subYK, f.key(), "reply", teklif, map[string]any{"original_attachments": []string{}, "body": map[string]string{"content": "x"}}), 400, "mail.bad_message")
		f.want(f.respond(subYK, f.key(), "reply", teklif, map[string]any{"reply_to": "kotu@example.com", "body": map[string]string{"content": "x"}}), 400, "mail.bad_message")
		raw, _ := json.Marshal(body)
		f.want(f.request("POST", "/v1/people/"+subYK+"/messages/"+strconv.FormatInt(teklif, 10)+"/reply", subDK,
			map[string]string{"Content-Type": "application/json", "Idempotency-Key": f.key()}, raw), 403, "")
		// DK has no compose: no such route (405 as any GET there).
		f.want(f.request("GET", "/v1/people/"+subYK+"/messages/"+strconv.FormatInt(teklif, 10)+"/compose?mode=reply", subDK, nil, nil), 405, "")
		for _, r := range f.fake.Requests()[before:] {
			if r.Method != "GET" {
				t.Fatalf("Graph was asked to %s %s", r.Method, r.Path)
			}
		}
		if f.count(`SELECT count(*) FROM sends`) != sends {
			t.Fatal("a refused answer was recorded")
		}
	})

	run("a forward: the original's attachments read again and checked as new ones; Graph's copies never go", func(t *testing.T) {
		f.later()
		m := map[string]any{"subject": "İletilen", "to": []map[string]string{{"address": "x@example.com"}}, "body": map[string]string{"content": "<p>Bakar mısın?</p>"}}
		a := f.postResponseForm(subYK, f.key(), "forward", teklif, m, upload{"not.txt", "text/plain", []byte("not")})
		f.want(a, 202, "")
		c := f.sentCopies("İletilen")
		if len(c) != 1 || len(c[0].Attachments) != 2 || c[0].Attachments[0].Name != "not.txt" || c[0].Attachments[1].Name != "teklif.pdf" ||
			!bytes.Equal(c[0].Attachments[1].ContentBytes, pdf) || !strings.Contains(c[0].Body.Content, "Asıl metin") {
			t.Fatalf("%+v", c)
		}
		if s := a.send(t); s.Attachments != 2 {
			t.Fatalf("%+v", s)
		}
		f.clock = f.clock.Add(time.Minute)
		m["subject"], m["original_attachments"] = "Eksiz", []string{}
		f.want(f.respond(subYK, f.key(), "forward", teklif, m), 202, "")
		if c := f.sentCopies("Eksiz"); len(c) != 1 || len(c[0].Attachments) != 0 {
			t.Fatalf("%+v", c)
		}
		f.want(f.respond(subYK, f.key(), "forward", teklif, map[string]any{"body": map[string]string{"content": "x"}}), 400, "mail.no_recipients")
		m["original_attachments"] = []string{"yok"}
		a = f.respond(subYK, f.key(), "forward", teklif, m)
		f.want(a, 400, "mail.bad_attachment")
		if !strings.Contains(a.body, `"attachment_id":"yok"`) {
			t.Fatal(a.body)
		}

		// A program by its name: refused before anything is recorded.
		delete(m, "original_attachments")
		forwards, sends := f.requests("POST", "/createForward"), f.count(`SELECT count(*) FROM sends`)
		a = f.respond(subYK, f.key(), "forward", f.messageID(subYK, "Kurulum"), m)
		f.want(a, 400, "mail.attachment_blocked")
		if !strings.Contains(a.body, `"attachment_id":"`) || f.requests("POST", "/createForward") != forwards || f.count(`SELECT count(*) FROM sends`) != sends {
			t.Fatalf("%s", a.body)
		}
		// A program by its content: found when it is read again; nothing
		// goes, the draft is deleted.
		f.clock = f.clock.Add(time.Minute)
		m["subject"] = "Fatura iletisi"
		a = f.respond(subYK, f.key(), "forward", f.messageID(subYK, "Fatura"), m)
		f.want(a, 400, "mail.attachment_blocked")
		var state, failure, draft string
		if err := f.db.Pool.QueryRow(ctx, `SELECT state, coalesce(error, ''), coalesce(draft_id, '') FROM sends WHERE id = $1`,
			strings.Split(strings.Split(a.body, `"send_id":"`)[1], `"`)[0]).Scan(&state, &failure, &draft); err != nil {
			t.Fatal(err)
		}
		if state != send.StateFailed || failure != "attachment_blocked" || draft == "" || len(f.sentCopies("Fatura iletisi")) != 0 || strings.Contains(a.body, `"retryable":true`) {
			t.Fatalf("%s %s: %s", state, failure, a.body)
		}
		if _, ok := f.fake.Message(draft); ok {
			t.Fatal("the draft was left")
		}
		f.noContent("Bakar mısın", "teklif.pdf", "fatura.pdf", "x@example.com")
	})

	run("a step after the draft fails: nothing goes, the draft is deleted", func(t *testing.T) {
		f.later()
		restore := f.with(f.hooked(func(r *http.Request) error {
			if r.Method == "PATCH" {
				return errors.New("bağlantı koptu")
			}
			return nil
		}))
		a := f.respond(subYK, f.key(), "reply", teklif, map[string]any{"subject": "Kopan", "body": map[string]string{"content": "x"}})
		restore()
		f.want(a, 502, "mail.send_failed")
		var draft string
		if err := f.db.Pool.QueryRow(ctx, `SELECT draft_id FROM sends WHERE state = 'failed' AND sender_sub = $1 ORDER BY created_at DESC LIMIT 1`, subYK).Scan(&draft); err != nil {
			t.Fatal(err)
		}
		if _, ok := f.fake.Message(draft); ok || draft == "" || len(f.sentCopies("Kopan")) != 0 {
			t.Fatal("the draft was left, or the reply went")
		}
	})

	run("a reply to one's own message sent with Bcc: the quote is SkyMail's, its Bcc never in it", func(t *testing.T) {
		f.later()
		m := msg(kagan, "Gizli alıcılı", "x@example.com")
		m["bcc"] = []map[string]string{{"address": "gizli@example.com"}}
		f.want(f.post(subYK, f.key(), m), 202, "")
		f.clock = f.clock.Add(2 * time.Minute)
		f.poll()
		sent := f.sentCopies("Gizli alıcılı")
		if len(sent) != 1 || len(sent[0].BccRecipients) != 1 {
			t.Fatalf("%+v", sent)
		}
		// Exchange's own quote of the sender's copy shows its Bcc (the fake
		// writes it so).
		probe, err := f.fake.Graph().CreateResponse(ctx, addresses.Mailbox, sent[0].ID, graph.ReplyAll,
			graph.Recipient{EmailAddress: graph.EmailAddress{Address: kagan}})
		if err != nil {
			t.Fatal(err)
		}
		if d, ok := f.fake.Message(probe); !ok || !strings.Contains(d.Body.Content, "gizli@example.com") {
			t.Fatalf("the fake's quote: %+v", d.Body)
		}
		if err := f.fake.Graph().DeleteMessage(ctx, addresses.Mailbox, probe); err != nil {
			t.Fatal(err)
		}
		var own int64
		if err := f.db.Pool.QueryRow(ctx, `SELECT m.id FROM messages m JOIN access a ON a.message_id = m.id
			WHERE m.subject = 'Gizli alıcılı' AND a.view = 'person:' || $1 AND m.direction = 'sent'`, subYK).Scan(&own); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"reply-all", "forward"} {
			f.clock = f.clock.Add(time.Minute)
			subject := "Gizli " + kind
			body := map[string]any{"subject": subject, "to": []map[string]string{{"address": "x@example.com"}}, "body": map[string]string{"content": "<p>Ek bilgi</p>"}}
			f.want(f.respond(subYK, f.key(), kind, own, body), 202, "")
			c := f.sentCopies(subject)
			if len(c) != 1 || strings.Contains(c[0].Body.Content, "gizli@") || strings.Contains(c[0].Body.Content, "Bcc") ||
				!strings.Contains(c[0].Body.Content, "<b>Kimden:</b>") || !strings.Contains(c[0].Body.Content, "<b>Kime:</b> x@example.com") ||
				!strings.Contains(c[0].Body.Content, "Gizli alıcılı") || len(c[0].BccRecipients) != 0 {
				t.Fatalf("%s: %+v\n%s", kind, c, c[0].Body.Content)
			}
		}
	})

	run("a forward whose draft's attachments come in pages: every one Graph put on it is taken off", func(t *testing.T) {
		f.later()
		f.fake.PageAttachments(1)
		defer f.fake.PageAttachments(0)
		m := map[string]any{"subject": "Sayfalı", "to": []map[string]string{{"address": "x@example.com"}}, "body": map[string]string{"content": "<p>x</p>"}}
		f.want(f.respond(subYK, f.key(), "forward", teklif, m), 202, "")
		c := f.sentCopies("Sayfalı")
		if len(c) != 1 || len(c[0].Attachments) != 1 || c[0].Attachments[0].Name != "teklif.pdf" {
			t.Fatalf("%+v", c)
		}
	})

	run("an attachment SkyMail did not put on the draft: nothing goes, the draft is deleted", func(t *testing.T) {
		f.later()
		// Graph answers one taking-off as done but keeps the attachment.
		restore := f.with(f.hooked(func(r *http.Request) error {
			if r.Method == "DELETE" && strings.Contains(r.URL.Path, "/attachments/") {
				f.fake.FailNext(1, 404, "ErrorItemNotFound", "")
			}
			return nil
		}))
		m := map[string]any{"subject": "Fazla ekli", "to": []map[string]string{{"address": "x@example.com"}}, "body": map[string]string{"content": "<p>x</p>"}}
		a := f.respond(subYK, f.key(), "forward", teklif, m)
		restore()
		f.want(a, 502, "mail.send_failed")
		var failure, draft string
		if err := f.db.Pool.QueryRow(ctx, `SELECT coalesce(error, ''), coalesce(draft_id, '') FROM sends WHERE state = 'failed' AND sender_sub = $1
			ORDER BY created_at DESC LIMIT 1`, subYK).Scan(&failure, &draft); err != nil {
			t.Fatal(err)
		}
		if _, ok := f.fake.Message(draft); ok || failure != "unexpected_attachment" || len(f.sentCopies("Fazla ekli")) != 0 || strings.Contains(a.body, `"retryable":true`) {
			t.Fatalf("%s %s: %s", failure, draft, a.body)
		}
	})

	run("a quote counts in the person's bytes", func(t *testing.T) {
		f.later()
		before := f.count(`SELECT coalesce(sum(size_bytes), 0)::int FROM sends WHERE sender_sub = $1`, subYK)
		a := f.respond(subYK, f.key(), "reply", teklif, map[string]any{"subject": "Boyut", "body": map[string]string{"content": "x"}})
		f.want(a, 202, "")
		size := f.count(`SELECT coalesce(sum(size_bytes), 0)::int FROM sends WHERE sender_sub = $1`, subYK) - before
		if c := f.sentCopies("Boyut"); len(c) != 1 || size < len(c[0].Body.Content)-100 {
			t.Fatalf("%d bytes recorded for a body of %d", size, len(c[0].Body.Content))
		}
	})
}

// postResponseForm posts m with files as sub's reply (kind) to the message
// id, as multipart/form-data.
func (f *sendFixture) postResponseForm(sub, key, kind string, id int64, m any, files ...upload) answer {
	f.t.Helper()
	var buf bytes.Buffer
	w := newForm(&buf, m, files...)
	return f.request("POST", "/v1/me/messages/"+strconv.FormatInt(id, 10)+"/"+kind, sub,
		map[string]string{"Content-Type": w, "Idempotency-Key": key}, buf.Bytes())
}
