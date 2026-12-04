package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
)

// The team's drafts (ticket 41): every YK member's, DK reads them.
func TestTeamDrafts(t *testing.T) {
	f := newTeamFixture(t)
	run := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			f.t = t
			fn(t)
		})
	}
	path := func(id int64, rest ...string) string {
		return fmt.Sprintf("/v1/team/drafts/%d", id) + strings.Join(rest, "")
	}
	saved := func(a answer) send.Draft {
		f.t.Helper()
		var d send.Draft
		if err := json.Unmarshal([]byte(a.body), &d); err != nil {
			f.t.Fatalf("%v: %s", err, a.body)
		}
		return d
	}
	list := func(sub string) send.DraftPage {
		f.t.Helper()
		var page send.DraftPage
		f.get("/v1/team/drafts", sub, &page)
		return page
	}
	var first send.DraftDetail

	run("a new one: from info@ without a person's name, every YK member's", func(t *testing.T) {
		// subTeamOnly has no address: the team's drafts are theirs all the same.
		a := f.jsonRequest("POST", "/v1/team/drafts", subTeamOnly, map[string]any{
			"to": []map[string]string{{"address": sponsor}}, "bcc": []map[string]string{{"address": "gizli.alici@example.com"}},
			"subject": "Ekip taslağı", "body": map[string]string{"content": "<p>ilk</p>"}})
		f.want(a, 201, "")
		first = a.draft(t)
		if first.From != addresses.Mailbox || first.Revision != 1 || first.UpdatedBy != subTeamOnly || len(first.Bcc) != 1 {
			t.Fatalf("%s", a.body)
		}
		m, ok := f.graphDraft(first.ID)
		if !ok || !m.Draft() || m.From == nil || m.From.EmailAddress.Address != addresses.Mailbox || m.From.EmailAddress.Name != "" {
			t.Fatalf("in info@: %+v", m)
		}
		if f.count(`SELECT count(*) FROM drafts WHERE id = $1 AND team AND owner_sub IS NULL`, first.ID) != 1 {
			t.Fatal("not recorded as the team's")
		}
		// Every YK member lists and opens it, Bcc included.
		if page := list(subYK); len(page.Items) != 1 || page.Items[0].ID != first.ID || len(page.Items[0].Bcc) != 1 || page.Items[0].UpdatedBy != subTeamOnly {
			t.Fatalf("%+v", page)
		}
		a = f.request("GET", path(first.ID), subYK, nil, nil)
		f.want(a, 200, "")
		if d := a.draft(t); d.Body == nil || d.Body.Content != "<p>ilk</p>" || len(d.Bcc) != 1 {
			t.Fatalf("%s", a.body)
		}
		// Another address than info@ or the caller's own is refused.
		f.want(f.jsonRequest("POST", "/v1/team/drafts", subYK, map[string]any{"from": ayse}), 403, "mail.from_not_allowed")
		f.want(f.jsonRequest("POST", "/v1/team/drafts", subTeamOnly, map[string]any{"from": kagan}), 403, "mail.from_not_allowed")
		f.want(f.jsonRequest("POST", "/v1/team/drafts", subYK, map[string]any{"revision": 1}), 400, "mail.bad_message")
	})

	run("who may do what", func(t *testing.T) {
		writes := []struct{ method, path string }{
			{"POST", "/v1/team/drafts"}, {"PATCH", path(first.ID)}, {"DELETE", path(first.ID)},
			{"POST", path(first.ID, "/send")}, {"POST", path(first.ID, "/attachments")}, {"DELETE", path(first.ID, "/attachments/x")},
		}
		for _, w := range writes {
			f.want(f.jsonRequest(w.method, w.path, "", map[string]any{"revision": 1}), 401, "")
			for _, sub := range []string{subDK, subUse, subNoRole} {
				f.want(f.jsonRequest(w.method, w.path, sub, map[string]any{"revision": 1}, "Idempotency-Key", f.key()), 403, "server.forbidden")
			}
		}
		for _, p := range []string{"/v1/team/drafts", path(first.ID)} {
			for _, sub := range []string{subUse, subNoRole} {
				f.want(f.request("GET", p, sub, nil, nil), 403, "server.forbidden")
			}
			f.get(p, subDK, nil)
		}
		// The team's draft is nobody's own, and a person's is not the team's.
		f.want(f.request("GET", "/v1/me/drafts/"+fmt.Sprint(first.ID), subYK, nil, nil), 404, "mail.draft_not_found")
		var mine send.DraftPage
		_ = json.Unmarshal([]byte(f.request("GET", "/v1/me/drafts", subYK, nil, nil).body), &mine)
		if len(mine.Items) != 0 {
			t.Fatalf("a person's list shows the team's: %+v", mine)
		}
		a := f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"subject": "Kişisel"})
		f.want(a, 201, "")
		own := a.draft(t)
		f.want(f.request("GET", path(own.ID), subYK, nil, nil), 404, "mail.draft_not_found")
		f.want(f.request("DELETE", path(own.ID), subTeamOnly, nil, nil), 404, "mail.draft_not_found")
		if page := list(subYK); len(page.Items) != 1 {
			t.Fatalf("the team's list shows a person's: %+v", page)
		}
	})

	run("DK reads them without Bcc, each list and opening in the audit log", func(t *testing.T) {
		listed, opened := len(f.audits(send.AuditDraftsListed)), len(f.audits(send.AuditDraftOpened))
		page := list(subDK)
		if len(page.Items) != 1 || len(page.Items[0].Bcc) != 0 || page.Items[0].Subject != "Ekip taslağı" {
			t.Fatalf("%+v", page)
		}
		a := f.request("GET", path(first.ID), subDK, nil, nil)
		f.want(a, 200, "")
		if d := a.draft(t); len(d.Bcc) != 0 || strings.Contains(a.body, "gizli.alici") || d.Body == nil {
			t.Fatalf("%s", a.body)
		}
		lines := f.audits(send.AuditDraftOpened)
		if len(f.audits(send.AuditDraftsListed)) != listed+1 || len(lines) != opened+1 ||
			!strings.HasPrefix(lines[len(lines)-1], subDK+" draft:"+fmt.Sprint(first.ID)) {
			t.Fatalf("%v", lines)
		}
		// YK's reading is not logged.
		list(subYK)
		f.get(path(first.ID), subYK, nil)
		if len(f.audits(send.AuditDraftsListed)) != listed+1 || len(f.audits(send.AuditDraftOpened)) != opened+1 {
			t.Fatal("YK's reading logged")
		}
	})

	run("two YK members save the same draft: the older revision is 409; the last one is kept", func(t *testing.T) {
		a := f.jsonRequest("PATCH", path(first.ID), subYK, map[string]any{"revision": 1, "subject": "Kağan'ın konusu"})
		f.want(a, 200, "")
		if d := saved(a); d.Revision != 2 || d.UpdatedBy != subYK {
			t.Fatalf("%s", a.body)
		}
		a = f.jsonRequest("PATCH", path(first.ID), subTeamOnly, map[string]any{"revision": 1, "subject": "Eski pencere"})
		f.want(a, 409, "mail.draft_changed")
		if !strings.Contains(a.body, `"revision":2`) {
			t.Fatal(a.body)
		}
		// A save of the team's names its revision.
		f.want(f.jsonRequest("PATCH", path(first.ID), subTeamOnly, map[string]any{"subject": "Revizyonsuz"}), 400, "mail.revision_required")
		// Its from is set when it is made.
		f.want(f.jsonRequest("PATCH", path(first.ID), subYK, map[string]any{"revision": 2, "from": kagan}), 400, "mail.bad_message")
		a = f.jsonRequest("PATCH", path(first.ID), subTeamOnly, map[string]any{"revision": 2, "subject": "Ekip taslağı 2"})
		f.want(a, 200, "")
		m, _ := f.graphDraft(first.ID)
		if d := saved(a); d.Revision != 3 || d.UpdatedBy != subTeamOnly || *m.Subject != "Ekip taslağı 2" {
			t.Fatalf("%s", a.body)
		}
	})

	run("what a save uploads counts against whoever saved it", func(t *testing.T) {
		uploads := func(sub string) int {
			return f.count(`SELECT count(*) FROM send_attempts WHERE sender_sub = $1 AND NOT message`, sub)
		}
		yk, teamOnly := uploads(subYK), uploads(subTeamOnly)
		f.want(f.jsonRequest("PATCH", path(first.ID), subYK, map[string]any{"revision": 3, "body": map[string]string{"content": "<p>ikinci</p>"}}), 200, "")
		if uploads(subYK) != yk+1 || uploads(subTeamOnly) != teamOnly {
			t.Fatal("the body not counted against its saver")
		}
		// The same body again: not written, not counted.
		f.want(f.jsonRequest("PATCH", path(first.ID), subTeamOnly, map[string]any{"revision": 4, "body": map[string]string{"content": "<p>ikinci</p>"}}), 200, "")
		if uploads(subTeamOnly) != teamOnly {
			t.Fatal("the same body counted")
		}
		var b bytes.Buffer
		ct := attachmentsForm(&b, upload{"rapor.pdf", "application/pdf", []byte("%PDF rapor")})
		a := f.request("POST", path(first.ID, "/attachments"), subTeamOnly, map[string]string{"Content-Type": ct}, b.Bytes())
		f.want(a, 200, "")
		if d := a.draft(t); len(d.Attachments) != 1 || d.Revision != 5 || d.UpdatedBy != subTeamOnly {
			t.Fatalf("%s", a.body)
		}
		if uploads(subTeamOnly) != teamOnly+1 {
			t.Fatal("the attachment not counted against its saver")
		}
	})

	run("sent as info@ by another member: the team's send, in the audit log; then no longer a draft", func(t *testing.T) {
		f.later()
		marked := -1
		restore := f.with(f.hooked(func(r *http.Request) error {
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/send") {
				marked = f.count(`SELECT count(*) FROM drafts WHERE id = $1 AND send_id IS NOT NULL`, first.ID)
			}
			return nil
		}))
		key := f.key()
		a := f.request("POST", path(first.ID, "/send"), subYK, map[string]string{"Idempotency-Key": key}, nil)
		restore()
		f.want(a, 202, "")
		s := a.send(t)
		if s.State != send.StateSent || s.From != addresses.Mailbox || s.Attachments != 1 || marked != 1 {
			t.Fatalf("%+v marked %d", s, marked)
		}
		copies := f.sentCopies("Ekip taslağı 2")
		if len(copies) != 1 || copies[0].From.EmailAddress.Address != addresses.Mailbox || copies[0].Property(graph.SendIDProperty) != s.ID.String() {
			t.Fatalf("%+v", copies)
		}
		lines := f.audits(send.AuditTeamSent)
		if len(lines) == 0 || !strings.HasPrefix(lines[len(lines)-1], subYK+" send:"+s.ID.String()) ||
			!strings.Contains(lines[len(lines)-1], `"kind": "new"`) || !strings.Contains(lines[len(lines)-1], fmt.Sprintf(`"draft_id": %d`, first.ID)) {
			t.Fatalf("%v", lines)
		}
		f.noContent("Ekip taslağı 2", "gizli.alici", sponsor)
		// The sender's record, polled from the team's mailbox.
		f.get("/v1/team/sends/"+s.ID.String(), subYK, nil)
		// No longer a draft: not listed, not opened, never deleted.
		f.want(f.request("GET", path(first.ID), subTeamOnly, nil, nil), 404, "mail.draft_not_found")
		f.want(f.request("DELETE", path(first.ID), subTeamOnly, nil, nil), 404, "mail.draft_not_found")
		f.want(f.jsonRequest("PATCH", path(first.ID), subTeamOnly, map[string]any{"revision": 5, "subject": "x"}), 404, "mail.draft_not_found")
		if len(f.sentCopies("Ekip taslağı 2")) != 1 {
			t.Fatal("the sent copy was deleted")
		}
		if page := list(subYK); len(page.Items) != 0 {
			t.Fatalf("still listed: %+v", page)
		}
		// The same key again answers the send.
		again := f.request("POST", path(first.ID, "/send"), subYK, map[string]string{"Idempotency-Key": key}, nil)
		if again.status != 202 || again.send(t).ID != s.ID || len(f.sentCopies("Ekip taslağı 2")) != 1 {
			t.Fatalf("%d %s", again.status, again.body)
		}
	})

	run("from a member's own address: saved by others, sent only by them, not in the audit log", func(t *testing.T) {
		f.later()
		a := f.jsonRequest("POST", "/v1/team/drafts", subYK, map[string]any{"from": kagan, "to": []map[string]string{{"address": sponsor}}, "subject": "Kağan'dan"})
		f.want(a, 201, "")
		d := a.draft(t)
		if d.From != kagan {
			t.Fatalf("%s", a.body)
		}
		f.want(f.jsonRequest("PATCH", path(d.ID), subTeamOnly, map[string]any{"revision": 1, "subject": "Kağan'dan, düzeltildi"}), 200, "")
		f.want(f.request("POST", path(d.ID, "/send"), subTeamOnly, map[string]string{"Idempotency-Key": f.key()}, nil), 403, "mail.from_not_allowed")
		sent := len(f.audits(send.AuditTeamSent))
		a = f.request("POST", path(d.ID, "/send"), subYK, map[string]string{"Idempotency-Key": f.key()}, nil)
		f.want(a, 202, "")
		if s := a.send(t); s.From != kagan || len(f.audits(send.AuditTeamSent)) != sent {
			t.Fatalf("%+v", s)
		}
	})

	run("a reply's draft: from the address the message came to", func(t *testing.T) {
		f.later()
		a := f.jsonRequest("POST", "/v1/team/drafts", subYK, map[string]any{"answers": map[string]any{"message_id": f.mInfo, "mode": "reply"}})
		f.want(a, 201, "")
		if d := a.draft(t); d.From != addresses.Mailbox || d.Kind != send.KindReply || d.OriginalID == nil || *d.OriginalID != f.mInfo || d.Subject != "RE: Bilgi isteği" {
			t.Fatalf("%s", a.body)
		}
		// To info@ and Ayşe, Cc Kağan: Kağan's reply is from his address.
		a = f.jsonRequest("POST", "/v1/team/drafts", subYK, map[string]any{"answers": map[string]any{"message_id": f.mShared, "mode": "reply-all"}})
		f.want(a, 201, "")
		d := a.draft(t)
		if d.From != kagan {
			t.Fatalf("%s", a.body)
		}
		for _, r := range append(d.To, d.Cc...) {
			if r.Address == addresses.Mailbox || r.Address == kagan {
				t.Fatalf("%s", a.body)
			}
		}
		// Not the team's message: none.
		f.want(f.jsonRequest("POST", "/v1/team/drafts", subYK, map[string]any{"answers": map[string]any{"message_id": f.mAyse, "mode": "reply"}}), 404, "mail.not_found")
		// The info@ reply, sent: its kind and message in the audit log.
		var page send.DraftPage
		f.get("/v1/team/drafts", subYK, &page)
		var reply send.Draft
		for _, it := range page.Items {
			if it.Kind == send.KindReply {
				reply = it
			}
		}
		f.want(f.jsonRequest("PATCH", path(reply.ID), subYK, map[string]any{"revision": reply.Revision, "body": map[string]string{"content": "<p>Yanıt</p>"}}), 200, "")
		a = f.request("POST", path(reply.ID, "/send"), subTeamOnly, map[string]string{"Idempotency-Key": f.key()}, nil)
		f.want(a, 202, "")
		lines := f.audits(send.AuditTeamSent)
		last := lines[len(lines)-1]
		if !strings.HasPrefix(last, subTeamOnly+" send:"+a.send(t).ID.String()) || !strings.Contains(last, `"kind": "reply"`) ||
			!strings.Contains(last, fmt.Sprintf(`"message_id": %d`, f.mInfo)) || !strings.Contains(last, fmt.Sprintf(`"draft_id": %d`, reply.ID)) {
			t.Fatal(last)
		}
	})

	run("deleted by any member: gone from info@, in the audit log", func(t *testing.T) {
		a := f.jsonRequest("POST", "/v1/team/drafts", subYK, map[string]any{"subject": "Silinecek"})
		f.want(a, 201, "")
		d := a.draft(t)
		m, _ := f.graphDraft(d.ID)
		f.want(f.request("DELETE", path(d.ID), subTeamOnly, nil, nil), 204, "")
		if _, ok := f.fake.Message(m.ID); ok || f.count(`SELECT count(*) FROM drafts WHERE id = $1`, d.ID) != 0 {
			t.Fatal("still in info@ or the record")
		}
		lines := f.audits(send.AuditTeamDraftDeleted)
		if len(lines) != 1 || !strings.HasPrefix(lines[0], subTeamOnly+" draft:"+fmt.Sprint(d.ID)) || strings.Contains(lines[0], "Silinecek") {
			t.Fatalf("%v", lines)
		}
		// A person's draft deleted is not in the audit log.
		a = f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"subject": "Kişisel silinecek"})
		f.want(a, 201, "")
		f.want(f.request("DELETE", "/v1/me/drafts/"+fmt.Sprint(a.draft(t).ID), subYK, nil, nil), 204, "")
		if len(f.audits(send.AuditTeamDraftDeleted)) != 1 {
			t.Fatal("a person's draft logged")
		}
	})
}
