package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
	"github.com/skylab-kulubu/skymail-backend/internal/signature"
)

func (f *sendFixture) jsonRequest(method, path, sub string, body any, header ...string) answer {
	f.t.Helper()
	raw, _ := json.Marshal(body)
	h := map[string]string{"Content-Type": "application/json"}
	for i := 0; i+1 < len(header); i += 2 {
		h[header[i]] = header[i+1]
	}
	return f.request(method, path, sub, h, raw)
}

func (a answer) draft(t *testing.T) send.DraftDetail {
	t.Helper()
	var d send.DraftDetail
	if err := json.Unmarshal([]byte(a.body), &d); err != nil {
		t.Fatalf("%v: %s", err, a.body)
	}
	return d
}

// graphDraft is the draft in the fake's info@ by its id in the drafts table.
func (f *sendFixture) graphDraft(id int64) (graph.Message, bool) {
	f.t.Helper()
	var graphID string
	if err := f.db.Pool.QueryRow(context.Background(), `SELECT graph_id FROM drafts WHERE id = $1`, id).Scan(&graphID); err != nil {
		f.t.Fatal(err)
	}
	return f.fake.Message(graphID)
}

func TestDrafts(t *testing.T) {
	f := newSendFixture(t)
	ctx := context.Background()
	run := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			f.t = t
			fn(t)
		})
	}
	draftPath := func(id int64, rest ...string) string {
		return "/v1/me/drafts/" + strconv.FormatInt(id, 10) + strings.Join(rest, "")
	}
	var first send.DraftDetail

	run("a new draft: in info@'s Drafts from my address, made safe, mine alone", func(t *testing.T) {
		a := f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{
			"to": []map[string]string{{"address": sponsor}}, "subject": "Taslak",
			"body": map[string]string{"content_type": "html", "content": `<p onclick="x()">ilk</p><script>alert(1)</script>`}})
		f.want(a, 201, "")
		first = a.draft(t)
		if first.From != kagan || first.Kind != send.KindNew || first.Revision != 1 || first.Subject != "Taslak" || len(first.To) != 1 ||
			first.Body == nil || first.Body.Content != "<p>ilk</p>" || len(first.Attachments) != 0 {
			t.Fatalf("%s", a.body)
		}
		m, ok := f.graphDraft(first.ID)
		if !ok || !m.Draft() || m.From.EmailAddress.Address != kagan || m.Body.Content != "<p>ilk</p>" || m.Property(graph.SendIDProperty) != "" {
			t.Fatalf("in info@: %+v", m)
		}
		// Empty: allowed while it is being written.
		f.want(f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{}), 201, "")
		f.want(f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"from": ayse}), 403, "mail.from_not_allowed")
		f.want(f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"from": addresses.Mailbox}), 403, "mail.from_not_allowed")
		f.want(f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"revision": 1}), 400, "mail.bad_message")
		f.want(f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"reply_to": "x@example.com"}), 400, "mail.bad_message")
		f.want(f.request("POST", "/v1/me/drafts", subYK, map[string]string{"Content-Type": "text/plain"}, []byte("x")), 415, "mail.unsupported_media_type")

		// The list: mine, the latest saved first; nobody else's.
		var page send.DraftPage
		a = f.request("GET", "/v1/me/drafts", subYK, nil, nil)
		f.want(a, 200, "")
		_ = json.Unmarshal([]byte(a.body), &page)
		if len(page.Items) != 2 || page.Items[1].ID != first.ID {
			t.Fatalf("%s", a.body)
		}
		a = f.request("GET", "/v1/me/drafts", subUse, nil, nil)
		_ = json.Unmarshal([]byte(a.body), &page)
		if len(page.Items) != 0 {
			t.Fatalf("ayse sees %s", a.body)
		}
		for _, r := range []struct{ method, path string }{
			{"GET", draftPath(first.ID)}, {"PATCH", draftPath(first.ID)}, {"DELETE", draftPath(first.ID)},
			{"POST", draftPath(first.ID, "/send")}, {"DELETE", draftPath(first.ID, "/attachments/x")},
		} {
			a := f.jsonRequest(r.method, r.path, subUse, map[string]any{"subject": "el"}, "Idempotency-Key", f.key())
			f.want(a, 404, "mail.draft_not_found")
		}
		f.want(f.request("GET", "/v1/people/"+subYK+"/drafts", subDK, nil, nil), 405, "")
		// Opened: its body and attachments from info@.
		a = f.request("GET", draftPath(first.ID), subYK, nil, nil)
		f.want(a, 200, "")
		if d := a.draft(t); d.Body == nil || d.Body.Content != "<p>ilk</p>" || d.Attachments == nil {
			t.Fatalf("%s", a.body)
		}
	})

	run("saving: what changes, one revision on; another window's revision is refused", func(t *testing.T) {
		a := f.jsonRequest("PATCH", draftPath(first.ID), subYK, map[string]any{"revision": 1, "subject": "Taslak 2",
			"body": map[string]string{"content": "<p>ikinci<img src=x onerror=y()></p>"}})
		f.want(a, 200, "")
		var d send.Draft
		_ = json.Unmarshal([]byte(a.body), &d)
		m, _ := f.graphDraft(first.ID)
		if d.Revision != 2 || d.Subject != "Taslak 2" || len(d.To) != 1 || *m.Subject != "Taslak 2" || strings.Contains(m.Body.Content, "onerror") || !strings.Contains(m.Body.Content, "ikinci") {
			t.Fatalf("%s / %+v", a.body, m.Body)
		}
		a = f.jsonRequest("PATCH", draftPath(first.ID), subYK, map[string]any{"revision": 1, "subject": "Eski pencere"})
		f.want(a, 409, "mail.draft_changed")
		if !strings.Contains(a.body, `"revision":2`) {
			t.Fatal(a.body)
		}
		// Without a body the body stays; without a revision the save wins.
		a = f.jsonRequest("PATCH", draftPath(first.ID), subYK, map[string]any{"cc": []map[string]string{{"address": "cc@example.com"}}})
		f.want(a, 200, "")
		m, _ = f.graphDraft(first.ID)
		if !strings.Contains(m.Body.Content, "ikinci") || len(m.CcRecipients) != 1 || len(m.ToRecipients) != 1 {
			t.Fatalf("%+v", m)
		}
		f.want(f.jsonRequest("PATCH", draftPath(first.ID), subYK, map[string]any{"to": []map[string]string{{"address": "kotu\r\nBcc: x@example.com"}}}), 400, "mail.bad_recipient")
		f.want(f.jsonRequest("PATCH", draftPath(first.ID), subYK, map[string]any{"from": ayse}), 403, "mail.from_not_allowed")
		f.want(f.jsonRequest("PATCH", draftPath(first.ID), subYK, map[string]any{"answers": map[string]any{"message_id": 1, "mode": "reply"}}), 400, "mail.bad_message")
	})

	run("attachments: checked as a new message's, counted against the bytes, taken off", func(t *testing.T) {
		attach := func(files ...upload) answer {
			var b bytes.Buffer
			ct := attachmentsForm(&b, files...)
			return f.request("POST", draftPath(first.ID, "/attachments"), subYK, map[string]string{"Content-Type": ct}, b.Bytes())
		}
		big := bytes.Repeat([]byte("s"), 3<<20+10)
		a := attach(upload{"rapor.pdf", "application/pdf", []byte("%PDF rapor")}, upload{"sunum.pdf", "application/pdf", big})
		f.want(a, 200, "")
		d := a.draft(t)
		if len(d.Attachments) != 2 || d.AttachmentCount != 2 || d.Revision != 4 || d.Body != nil {
			t.Fatalf("%s", a.body)
		}
		f.want(attach(upload{"kurulum.exe", "application/octet-stream", []byte("x")}), 400, "mail.attachment_blocked")
		f.want(attach(upload{"rapor.pdf", "application/pdf", []byte("MZ\x90\x00")}), 400, "mail.attachment_blocked")
		// A message part is not an attachment.
		var b bytes.Buffer
		ct := newForm(&b, map[string]any{"subject": "x"})
		f.want(f.request("POST", draftPath(first.ID, "/attachments"), subYK, map[string]string{"Content-Type": ct}, b.Bytes()), 400, "mail.bad_message")
		// Uploads count against the bytes of 5 minutes.
		if n := f.count(`SELECT count(*) FROM send_attempts WHERE sender_sub = $1 AND NOT message AND bytes >= $2`, subYK, len(big)); n != 1 {
			t.Fatalf("%d uploads counted", n)
		}
		a = f.request("DELETE", draftPath(first.ID, "/attachments/"+d.Attachments[1].ID), subYK, nil, nil)
		f.want(a, 200, "")
		if d := a.draft(t); len(d.Attachments) != 1 || d.Attachments[0].Name != "rapor.pdf" || d.SizeBytes > 1000 {
			t.Fatalf("%s", a.body)
		}
		f.want(f.request("DELETE", draftPath(first.ID, "/attachments/yok"), subYK, nil, nil), 400, "mail.bad_attachment")
		m, _ := f.graphDraft(first.ID)
		if len(m.Attachments) != 1 {
			t.Fatalf("in info@: %d attachments", len(m.Attachments))
		}
	})

	run("sending: a send as any other; the draft is then no longer one, never deleted", func(t *testing.T) {
		f.later()
		key := f.key()
		a := f.request("POST", draftPath(first.ID, "/send"), subYK, map[string]string{"Idempotency-Key": key}, nil)
		f.want(a, 202, "")
		s := a.send(t)
		if s.State != send.StateSent || s.Recipients != 2 || s.Attachments != 1 || s.From != kagan {
			t.Fatalf("%+v", s)
		}
		copies := f.sentCopies("Taslak 2")
		if len(copies) != 1 || copies[0].Property(graph.SendIDProperty) != s.ID.String() || len(copies[0].Attachments) != 1 || !strings.Contains(copies[0].Body.Content, "ikinci") {
			t.Fatalf("%+v", copies)
		}
		f.clock = f.clock.Add(2 * time.Minute)
		f.poll()
		if got := f.request("GET", "/v1/me/sends/"+s.ID.String(), subYK, nil, nil).send(t); got.State != send.StateConfirmed {
			t.Fatalf("%+v", got)
		}
		// No longer a draft: not listed, not opened, never deleted.
		f.want(f.request("GET", draftPath(first.ID), subYK, nil, nil), 404, "mail.draft_not_found")
		f.want(f.request("DELETE", draftPath(first.ID), subYK, nil, nil), 404, "mail.draft_not_found")
		if len(f.sentCopies("Taslak 2")) != 1 {
			t.Fatal("the sent copy was deleted")
		}
		var page send.DraftPage
		_ = json.Unmarshal([]byte(f.request("GET", "/v1/me/drafts", subYK, nil, nil).body), &page)
		for _, d := range page.Items {
			if d.ID == first.ID {
				t.Fatal("still listed")
			}
		}
		// The same key again answers the send; another key is a draft
		// that is no longer one.
		again := f.request("POST", draftPath(first.ID, "/send"), subYK, map[string]string{"Idempotency-Key": key}, nil)
		if again.status != 202 || again.header.Get("Idempotent-Replayed") != "true" || again.send(t).ID != s.ID || len(f.sentCopies("Taslak 2")) != 1 {
			t.Fatalf("%d %s", again.status, again.body)
		}
		f.want(f.request("POST", draftPath(first.ID, "/send"), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 404, "mail.draft_not_found")
		// Another send's key is not this draft's send.
		other := f.key()
		f.want(f.post(subYK, other, msg(kagan, "Başka gönderim", sponsor)), 202, "")
		f.want(f.request("POST", draftPath(first.ID, "/send"), subYK, map[string]string{"Idempotency-Key": other}, nil), 404, "mail.draft_not_found")
	})

	run("a send that fails leaves the draft; one without recipients is refused; deleting removes it from info@", func(t *testing.T) {
		f.later()
		a := f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"subject": "Alıcısız"})
		f.want(a, 201, "")
		d := a.draft(t)
		f.want(f.request("POST", draftPath(d.ID, "/send"), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 400, "mail.no_recipients")
		f.want(f.jsonRequest("PATCH", draftPath(d.ID), subYK, map[string]any{"to": []map[string]string{{"address": sponsor}}}), 200, "")
		f.fake.FailNextOn("/send", 1, 400, "ErrorInvalidRecipients", "")
		a = f.request("POST", draftPath(d.ID, "/send"), subYK, map[string]string{"Idempotency-Key": f.key()}, nil)
		f.want(a, 502, "mail.send_failed")
		if _, ok := f.graphDraft(d.ID); !ok {
			t.Fatal("the draft of a failed send was deleted")
		}
		a = f.request("GET", draftPath(d.ID), subYK, nil, nil)
		f.want(a, 200, "")
		if got := a.draft(t); got.LastSendID == nil {
			t.Fatalf("%s", a.body)
		}
		m, _ := f.graphDraft(d.ID)
		f.want(f.request("DELETE", draftPath(d.ID), subYK, nil, nil), 204, "")
		if _, ok := f.fake.Message(m.ID); ok || f.count(`SELECT count(*) FROM drafts WHERE id = $1`, d.ID) != 0 {
			t.Fatal("the deleted draft is in info@ or the record")
		}
		f.want(f.request("GET", draftPath(d.ID), subYK, nil, nil), 404, "mail.draft_not_found")
	})

	run("a reply's and a forward's draft: Graph's, the text alone (the quote goes with the send), a forward's attachments checked again", func(t *testing.T) {
		f.later()
		f.fake.Deliver(fakegraph.Inbound{
			From: graph.EmailAddress{Address: sponsor}, To: []graph.EmailAddress{{Address: kagan}}, Cc: []graph.EmailAddress{{Address: ayse}},
			Subject: "Asıl", InternetMessageID: "<asil@example.com>", HTML: `<p>Asıl gövde<script>x()</script><img src="cid:i"></p>`,
			Attachments: []graph.Attachment{
				{Name: "i.png", ContentType: "image/png", IsInline: true, ContentID: "i", ContentBytes: []byte("png")},
				{Name: "ek.pdf", ContentType: "application/pdf", ContentBytes: []byte("%PDF ek")},
			},
		})
		f.clock = f.clock.Add(2 * time.Minute)
		f.poll()
		orig := f.messageID(subYK, "Asıl")
		a := f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"answers": map[string]any{"message_id": orig, "mode": "reply-all"},
			"body": map[string]string{"content": "<p>Yanıtım</p>"}})
		f.want(a, 201, "")
		d := a.draft(t)
		if d.Kind != send.KindReplyAll || d.OriginalID == nil || *d.OriginalID != orig || d.Subject != "RE: Asıl" || len(d.To) != 1 || len(d.Cc) != 1 ||
			d.Body.Content != "<p>Yanıtım</p>" || d.Quote != send.QuoteReply || len(d.Attachments) != 0 {
			t.Fatalf("%s", a.body)
		}
		m, _ := f.graphDraft(d.ID)
		if m.Property(graph.InReplyToProperty) != "<asil@example.com>" || len(m.Attachments) != 0 || m.From.EmailAddress.Address != kagan ||
			m.Body.Content != "<p>Yanıtım</p>" {
			t.Fatalf("in info@: %+v", m)
		}
		a = f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"answers": map[string]any{"message_id": orig, "mode": "forward"}})
		f.want(a, 201, "")
		if d := a.draft(t); d.Kind != send.KindForward || d.Quote != send.QuoteForward || len(d.Attachments) != 1 || d.Attachments[0].Name != "ek.pdf" ||
			len(d.To) != 0 || d.Subject != "FW: Asıl" {
			t.Fatalf("%s", a.body)
		}
		a = f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"answers": map[string]any{"message_id": orig, "mode": "reply", "quote": false}})
		f.want(a, 201, "")
		if d := a.draft(t); d.Kind != send.KindReply || d.Quote != send.QuoteNone {
			t.Fatalf("%s", a.body)
		}
		// Kağan's message, answered by Ayşe (who is in its Cc, but this copy
		// is Kağan's view's): only by her own copy's id.
		var notHers int64
		if err := f.db.Pool.QueryRow(ctx, `SELECT id FROM messages WHERE subject = 'Asıl' AND id NOT IN (SELECT message_id FROM access WHERE view = 'person:' || $1)`, subUse).Scan(&notHers); err == nil {
			f.want(f.jsonRequest("POST", "/v1/me/drafts", subUse, map[string]any{"answers": map[string]any{"message_id": notHers, "mode": "reply"}}), 404, "mail.not_found")
		}
		f.want(f.jsonRequest("POST", "/v1/me/drafts", subUse, map[string]any{"answers": map[string]any{"message_id": 987654, "mode": "reply"}}), 404, "mail.not_found")
		f.want(f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"answers": map[string]any{"message_id": orig, "mode": "bogus"}}), 400, "mail.bad_message")
	})

	run("signatures: limited HTML made safe; one's own, the team's for YK", func(t *testing.T) {
		a := f.request("GET", "/v1/me/signature", subYK, nil, nil)
		f.want(a, 200, "")
		if a.body != `{"html":""}` {
			t.Fatal(a.body)
		}
		a = f.jsonRequest("PUT", "/v1/me/signature", subYK, map[string]string{"html": `<p style="color:red"><b>Kağan</b><script>x()</script><img src="https://example.com/x.png"><br><a href="https://yildizskylab.com" onclick="y()">site</a></p>`})
		f.want(a, 200, "")
		var s signature.Signature
		_ = json.Unmarshal([]byte(a.body), &s)
		want := `<p><b>Kağan</b><br/><a href="https://yildizskylab.com" target="_blank" rel="noopener noreferrer nofollow">site</a></p>`
		if s.HTML != want || s.UpdatedAt == nil {
			t.Fatalf("%s", a.body)
		}
		_ = json.Unmarshal([]byte(f.request("GET", "/v1/me/signature", subYK, nil, nil).body), &s)
		if s.HTML != want {
			t.Fatal(s.HTML)
		}
		if got := f.request("GET", "/v1/me/signature", subUse, nil, nil).body; got != `{"html":""}` {
			t.Fatalf("ayse's: %s", got)
		}
		f.want(f.jsonRequest("PUT", "/v1/me/signature", subYK, map[string]string{"html": strings.Repeat("ş", signature.MaxLength+1)}), 400, "signature.too_long")
		f.want(f.jsonRequest("PUT", "/v1/me/signature", subYK, map[string]any{"html": "x", "extra": 1}), 400, "signature.bad_request")
		// The team's: every YK member edits, DK reads, a YK member without
		// skymail:manage does not edit.
		f.want(f.jsonRequest("PUT", "/v1/team/signature", subYK, map[string]string{"html": "<p><i>SKY LAB</i></p>"}), 200, "")
		f.want(f.jsonRequest("PUT", "/v1/team/signature", subUse, map[string]string{"html": "<p>x</p>"}), 403, "")
		f.want(f.jsonRequest("PUT", "/v1/team/signature", subDK, map[string]string{"html": "<p>x</p>"}), 403, "")
		a = f.request("GET", "/v1/team/signature", subDK, nil, nil)
		f.want(a, 200, "")
		_ = json.Unmarshal([]byte(a.body), &s)
		if s.HTML != "<p><i>SKY LAB</i></p>" {
			t.Fatalf("%s", a.body)
		}
		f.want(f.request("GET", "/v1/team/signature", subUse, nil, nil), 403, "")
		f.want(f.request("GET", "/v1/me/signature", subNoRole, nil, nil), 403, "")
	})
}

// attachmentsForm writes files as a multipart form of attachments parts
// only and answers its content type.
func attachmentsForm(buf *bytes.Buffer, files ...upload) string {
	w := multipart.NewWriter(buf)
	for _, u := range files {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="attachments"; filename="`+u.name+`"`)
		h.Set("Content-Type", u.contentType)
		p, _ := w.CreatePart(h)
		_, _ = p.Write(u.data)
	}
	_ = w.Close()
	return w.FormDataContentType()
}

// The review's fixes (ticket 17): the draft is the send's before Graph is
// asked; deleted only while info@ says it is a draft; sent as info@ has
// it; opened made safe; a body the same as the last one not written again;
// a long quote saved; a forward's carried attachments counted once and
// refused as a new message's are.
func TestDraftsAsInfoHasThem(t *testing.T) {
	f := newSendFixture(t)
	ctx := context.Background()
	run := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			f.t = t
			fn(t)
		})
	}
	draftPath := func(id int64, rest ...string) string {
		return "/v1/me/drafts/" + strconv.FormatInt(id, 10) + strings.Join(rest, "")
	}
	newDraft := func(subject string) send.DraftDetail {
		a := f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"to": []map[string]string{{"address": sponsor}}, "subject": subject,
			"body": map[string]string{"content": "<p>" + subject + "</p>"}})
		f.want(a, 201, "")
		return a.draft(f.t)
	}
	graphID := func(id int64) string {
		var g string
		if err := f.db.Pool.QueryRow(ctx, `SELECT graph_id FROM drafts WHERE id = $1`, id).Scan(&g); err != nil {
			f.t.Fatal(err)
		}
		return g
	}

	run("the draft is the send's before Graph is asked to send it", func(t *testing.T) {
		f.later()
		d := newDraft("Önce işaret")
		marked := -1
		restore := f.with(f.hooked(func(r *http.Request) error {
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/send") {
				marked = f.count(`SELECT count(*) FROM drafts WHERE id = $1 AND send_id IS NOT NULL`, d.ID)
			}
			return nil
		}))
		a := f.request("POST", draftPath(d.ID, "/send"), subYK, map[string]string{"Idempotency-Key": f.key()}, nil)
		restore()
		f.want(a, 202, "")
		if marked != 1 {
			t.Fatalf("send_id when Graph was asked to send: %d", marked)
		}
		// The send's record is not deleted while the draft names it.
		if _, err := f.db.Pool.Exec(ctx, `DELETE FROM sends WHERE id = $1`, a.send(t).ID); err == nil {
			t.Fatal("a draft's send deleted")
		}
	})

	run("a draft that is not one in info@ any more: forgotten, never deleted, never sent", func(t *testing.T) {
		f.later()
		d := newDraft("Artık taslak değil")
		g := graphID(d.ID)
		f.fake.Change(g, func(m *graph.Message) { m.IsDraft = ptrTo(false) })
		f.want(f.request("POST", draftPath(d.ID, "/send"), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 404, "mail.draft_not_found")
		if f.requests("POST", "/"+g+"/send") != 0 {
			t.Fatal("sent")
		}
		f.want(f.request("DELETE", draftPath(d.ID), subYK, nil, nil), 204, "")
		if _, ok := f.fake.Message(g); !ok || f.count(`SELECT count(*) FROM drafts WHERE id = $1`, d.ID) != 0 {
			t.Fatal("deleted from info@, or still recorded")
		}
	})

	run("a draft is sent as info@ has it, checked again", func(t *testing.T) {
		f.later()
		d := newDraft("Outlook'ta değişen")
		f.fake.Change(graphID(d.ID), func(m *graph.Message) {
			m.From = &graph.Recipient{EmailAddress: graph.EmailAddress{Address: ayse}}
		})
		f.want(f.request("POST", draftPath(d.ID, "/send"), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 403, "mail.from_not_allowed")
		f.fake.Change(graphID(d.ID), func(m *graph.Message) {
			m.From = &graph.Recipient{EmailAddress: graph.EmailAddress{Address: kagan}}
			m.BccRecipients = []graph.Recipient{{EmailAddress: graph.EmailAddress{Address: "kotu adres"}}}
		})
		f.want(f.request("POST", draftPath(d.ID, "/send"), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 400, "mail.bad_recipient")
		if len(f.sentCopies("Outlook'ta değişen")) != 0 {
			t.Fatal("sent")
		}
	})

	run("opened: its body made safe", func(t *testing.T) {
		d := newDraft("Güvenli açılış")
		f.fake.Change(graphID(d.ID), func(m *graph.Message) {
			m.Body = &graph.ItemBody{ContentType: "html", Content: `<p onclick="x()">metin<script>alert(1)</script></p>`}
		})
		a := f.request("GET", draftPath(d.ID), subYK, nil, nil)
		f.want(a, 200, "")
		if b := a.draft(t).Body; b == nil || strings.Contains(b.Content, "script") || strings.Contains(b.Content, "onclick") || !strings.Contains(b.Content, "metin") {
			t.Fatalf("%s", a.body)
		}
	})

	run("a save with the same body: not written, not counted; one that changes nothing does not go to Graph", func(t *testing.T) {
		f.later()
		d := newDraft("Aynı gövde")
		body := map[string]string{"content": "<p>Aynı gövde</p>"}
		patches, uploads := f.requests("PATCH", "/"+graphID(d.ID)), f.count(`SELECT count(*) FROM send_attempts WHERE NOT message`)
		a := f.jsonRequest("PATCH", draftPath(d.ID), subYK, map[string]any{"body": body})
		f.want(a, 200, "")
		var got send.Draft
		_ = json.Unmarshal([]byte(a.body), &got)
		if got.Revision != d.Revision || f.requests("PATCH", "/"+graphID(d.ID)) != patches || f.count(`SELECT count(*) FROM send_attempts WHERE NOT message`) != uploads {
			t.Fatalf("%s", a.body)
		}
		a = f.jsonRequest("PATCH", draftPath(d.ID), subYK, map[string]any{"body": body, "subject": "Aynı gövde, yeni konu"})
		f.want(a, 200, "")
		var patch map[string]json.RawMessage
		_ = json.Unmarshal(f.lastBody("PATCH", "/"+graphID(d.ID)), &patch)
		if _, ok := patch["body"]; ok || f.count(`SELECT count(*) FROM send_attempts WHERE NOT message`) != uploads {
			t.Fatalf("the body written again: %v", patch)
		}
		f.want(f.jsonRequest("PATCH", draftPath(d.ID), subYK, map[string]any{"body": map[string]string{"content": "<p>yeni</p>"}}), 200, "")
		if f.count(`SELECT count(*) FROM send_attempts WHERE NOT message`) != uploads+1 {
			t.Fatal("a new body not counted")
		}
	})

	run("a reply to a long message: the draft is the text alone (1 MB), its long quote goes with the send; one made before keeps its quote", func(t *testing.T) {
		f.later()
		f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: sponsor}, To: []graph.EmailAddress{{Address: kagan}},
			Subject: "Uzun", HTML: "<p>" + strings.Repeat("uzun metin ", 150_000) + "</p>"})
		f.clock = f.clock.Add(2 * time.Minute)
		f.poll()
		a := f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"answers": map[string]any{"message_id": f.messageID(subYK, "Uzun"), "mode": "reply"},
			"body": map[string]string{"content": "<p>Kısa yanıt</p>"}})
		f.want(a, 201, "")
		d := a.draft(t)
		if d.Body.Content != "<p>Kısa yanıt</p>" || d.Quote != send.QuoteReply || d.SizeBytes > 1000 {
			t.Fatalf("%d bytes: %.200s", len(a.body), a.body)
		}
		// The text of a draft with a quote to come is a new message's at most.
		long := "<p>" + strings.Repeat("y", send.MaxBody) + "</p>"
		f.want(f.jsonRequest("PATCH", draftPath(d.ID), subYK, map[string]any{"body": map[string]string{"content": long}}), 413, "mail.body_too_large")
		f.clock = f.clock.Add(5 * time.Minute)
		f.want(f.jsonRequest("PATCH", draftPath(d.ID), subYK, map[string]any{"body": map[string]string{"content": "<p>Biraz daha uzun yanıt</p>"}}), 200, "")
		t0 := f.clock
		a = f.request("POST", draftPath(d.ID, "/send"), subYK, map[string]string{"Idempotency-Key": f.key()}, nil)
		f.want(a, 202, "")
		copies := f.sentCopies("RE: Uzun")
		if len(copies) != 1 || len(copies[0].Body.Content) <= send.MaxBody || strings.Count(copies[0].Body.Content, "<b>Konu:</b>") != 1 ||
			!strings.HasPrefix(copies[0].Body.Content, "<p>Biraz daha uzun yanıt</p>") || !strings.Contains(copies[0].Body.Content, "uzun metin") {
			t.Fatalf("%d copies", len(copies))
		}
		// The size and the bytes are the message's with its quote.
		if s := a.send(t); s.SizeBytes < int64(len(copies[0].Body.Content)) ||
			f.count(`SELECT coalesce(sum(bytes), 0) FROM send_attempts WHERE sender_sub = $1 AND message AND at >= $2`, subYK, t0) != len(copies[0].Body.Content) {
			t.Fatalf("%+v", s)
		}
		// A reply's draft made before ticket 24 (quote none, its quote in its
		// body) still takes its long body.
		f.later()
		a = f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"answers": map[string]any{"message_id": f.messageID(subYK, "Uzun"), "mode": "reply"}})
		f.want(a, 201, "")
		old := a.draft(t)
		if _, err := f.db.Pool.Exec(ctx, `UPDATE drafts SET quote = 'none' WHERE id = $1`, old.ID); err != nil {
			t.Fatal(err)
		}
		f.want(f.jsonRequest("PATCH", draftPath(old.ID), subYK, map[string]any{"body": map[string]string{"content": long}}), 200, "")
	})

	run("a forward's draft: a large carried attachment counted once; one refused by its content is 400", func(t *testing.T) {
		f.later()
		big := append([]byte("%PDF "), bytes.Repeat([]byte("b"), 13<<20)...)
		f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: sponsor}, To: []graph.EmailAddress{{Address: kagan}},
			Subject: "Büyük ek", HTML: "<p>b</p>", Attachments: []graph.Attachment{{Name: "buyuk.pdf", ContentType: "application/pdf", ContentBytes: big}}})
		f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: sponsor}, To: []graph.EmailAddress{{Address: kagan}},
			Subject: "Program ekli", HTML: "<p>p</p>", Attachments: []graph.Attachment{{Name: "fatura.pdf", ContentType: "application/pdf", ContentBytes: []byte("MZ\x90\x00program")}}})
		f.clock = f.clock.Add(2 * time.Minute)
		f.poll()
		a := f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"answers": map[string]any{"message_id": f.messageID(subYK, "Büyük ek"), "mode": "forward"}})
		f.want(a, 201, "")
		if d := a.draft(t); len(d.Attachments) != 1 || d.Attachments[0].Size != int64(len(big)) {
			t.Fatalf("%s", a.body)
		}
		f.clock = f.clock.Add(5 * time.Minute)
		a = f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"answers": map[string]any{"message_id": f.messageID(subYK, "Program ekli"), "mode": "forward"}})
		f.want(a, 400, "mail.attachment_blocked")
	})
}

func ptrTo[T any](v T) *T { return &v }

// An upload of several files that fails half way: what it put on the draft
// is taken off again, or the draft moves on, so a file the window says did
// not upload is never sent without the person seeing it.
func TestDraftAttachmentsHalfDone(t *testing.T) {
	f := newSendFixture(t)
	a := f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{
		"to": []map[string]string{{"address": sponsor}}, "subject": "Yarım ek", "body": map[string]string{"content_type": "html", "content": "<p>Metin</p>"}})
	f.want(a, 201, "")
	id := a.draft(t).ID
	path := "/v1/me/drafts/" + strconv.FormatInt(id, 10)
	attach := func(names ...string) answer {
		var files []upload
		for _, name := range names {
			files = append(files, upload{name, "application/pdf", []byte("%PDF " + name)})
		}
		var b bytes.Buffer
		ct := attachmentsForm(&b, files...)
		return f.request("POST", path+"/attachments", subYK, map[string]string{"Content-Type": ct}, b.Bytes())
	}
	names := func(d send.DraftDetail) string {
		var out []string
		for _, a := range d.Attachments {
			out = append(out, a.Name)
		}
		return strings.Join(out, ",")
	}
	read := func() send.DraftDetail {
		t.Helper()
		a := f.request("GET", path, subYK, nil, nil)
		f.want(a, 200, "")
		return a.draft(t)
	}
	// failing serves requests while the second file of an upload fails:
	// refused by Graph, or (lost) put on the draft with its answer lost.
	// Meanwhile broken says which other requests do not reach Graph.
	failing := func(lost bool, broken func(*http.Request) bool) func() {
		posts := 0
		return f.with(f.hooked(func(r *http.Request) error {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/attachments") {
				if posts++; posts != 2 {
					return nil
				}
				if !lost {
					f.fake.FailNext(1, http.StatusServiceUnavailable, "ServiceUnavailable", "")
					return nil
				}
				if resp, err := f.fake.Client().Transport.RoundTrip(r); err != nil || resp.StatusCode/100 != 2 {
					t.Fatalf("the lost attachment: %v %v", resp, err)
				}
				return errors.New("connection reset")
			}
			if posts >= 2 && broken != nil && broken(r) {
				return errors.New("connection reset")
			}
			return nil
		}))
	}

	f.want(attach("onceki.pdf"), 200, "")
	before := read()
	if names(before) != "onceki.pdf" {
		t.Fatalf("before: %+v", before.Attachments)
	}

	for _, lost := range []bool{false, true} {
		restore := failing(lost, nil)
		f.want(attach("gizli-a.pdf", "gizli-b.pdf"), 502, "mail.draft_failed")
		restore()
		if d := read(); names(d) != "onceki.pdf" || d.Revision != before.Revision || d.AttachmentCount != 1 || d.SizeBytes != before.SizeBytes {
			t.Fatalf("taken back (lost answer %v): %s, %+v", lost, names(d), d.Draft)
		}
	}

	// Graph takes nothing off either, or does not even list them.
	revision := before.Revision
	for what, broken := range map[string]func(*http.Request) bool{
		"not deleted": func(r *http.Request) bool { return r.Method == http.MethodDelete },
		"not listed": func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/attachments")
		},
	} {
		restore := failing(false, broken)
		f.want(attach("gizli-a.pdf", "gizli-b.pdf"), 502, "mail.draft_failed")
		restore()
		// The window still has the old revision: nothing goes.
		f.want(f.request("POST", path+"/send?revision="+strconv.Itoa(revision), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 409, "mail.draft_changed")
		if n := len(f.sentCopies("Yarım ek")); n != 0 {
			t.Fatalf("%s: %d sent", what, n)
		}
		d := read()
		if names(d) != "onceki.pdf,gizli-a.pdf" || d.Revision != revision+1 || d.AttachmentCount < 2 {
			t.Fatalf("%s: %s, %+v", what, names(d), d.Draft)
		}
		// Read again, the person takes it off.
		a := f.request("DELETE", path+"/attachments/"+d.Attachments[1].ID, subYK, nil, nil)
		f.want(a, 200, "")
		if d = a.draft(t); names(d) != "onceki.pdf" || d.AttachmentCount != 1 {
			t.Fatalf("%s, taken off: %+v", what, d)
		}
		revision = d.Revision
	}

	// Tried again, each file is there once.
	f.want(attach("gizli-a.pdf", "gizli-b.pdf"), 200, "")
	if d := read(); names(d) != "onceki.pdf,gizli-a.pdf,gizli-b.pdf" {
		t.Fatalf("again: %s", names(d))
	}
	if logs := f.logs.String(); strings.Contains(logs, "gizli") || strings.Contains(logs, sponsor) || !strings.Contains(logs, "draft_attachments_left") {
		t.Fatalf("the log: %s", logs)
	}
}
