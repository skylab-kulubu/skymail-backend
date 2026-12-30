package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
)

// subTeamOnly is a YK member with skymail:manage alone: no skymail:use and
// no club address. The team's mailbox is theirs all the same.
const subTeamOnly = "66666666-6666-4666-8666-666666666666"

func init() { rolesOf[subTeamOnly] = []string{middlewares.RoleManage} }

// teamFixture is the send fixture with the mail of the team's mailbox: a
// message to info@ (with an attachment), a Bcc to info@, a message to Ayşe
// alone, one to yeni.uye@ (subMember's), and one to info@ and Ayşe, Cc
// Kağan.
type teamFixture struct {
	*sendFixture
	mInfo, mBcc, mAyse, mYeni, mShared int64
	tInfo, tBcc, tShared               int64
}

func newTeamFixture(t *testing.T) *teamFixture {
	f := &teamFixture{sendFixture: newSendFixture(t)}
	at := func(mm int) time.Time { return time.Date(2026, 12, 3, 7, mm, 0, 0, time.UTC) }
	dis := graph.EmailAddress{Name: "Dış Firma", Address: "dis@example.com"}
	f.fake.Deliver(fakegraph.Inbound{From: dis, To: []graph.EmailAddress{{Address: addresses.Mailbox}},
		Subject: "Bilgi isteği", InternetMessageID: "<info@example.com>", ReceivedAt: at(10), HTML: "<p>bilgi</p>",
		Attachments: []graph.Attachment{{Name: "rapor.pdf", ContentType: "application/pdf", ContentBytes: []byte("%PDF-1.7 r")}}})
	f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: "gizli@example.com"}, To: []graph.EmailAddress{{Address: "baska@example.com"}},
		Bcc: true, Subject: "Gizli kopya", ReceivedAt: at(11), HTML: "<p>bcc</p>"})
	f.fake.Deliver(fakegraph.Inbound{From: dis, To: []graph.EmailAddress{{Address: ayse}}, Subject: "Yalnız Ayşe", ReceivedAt: at(12), HTML: "<p>a</p>"})
	f.fake.Deliver(fakegraph.Inbound{From: dis, To: []graph.EmailAddress{{Address: yeniUye}}, Subject: "Yeni üyeye",
		InternetMessageID: "<yeni@example.com>", ReceivedAt: at(13), HTML: "<p>y</p>"})
	f.fake.Deliver(fakegraph.Inbound{From: dis, To: []graph.EmailAddress{{Address: addresses.Mailbox}, {Address: ayse}},
		Cc: []graph.EmailAddress{{Address: kagan}}, Subject: "Ortak ileti", ReceivedAt: at(14), HTML: "<p>o</p>"})
	f.clock = time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	f.poll()
	id := func(subject string) (int64, int64) {
		var id, thread int64
		if err := f.db.Pool.QueryRow(context.Background(),
			`SELECT id, thread_id FROM messages WHERE subject = $1 AND duplicate_of IS NULL`, subject).Scan(&id, &thread); err != nil {
			t.Fatalf("%s: %v", subject, err)
		}
		return id, thread
	}
	f.mInfo, f.tInfo = id("Bilgi isteği")
	f.mBcc, f.tBcc = id("Gizli kopya")
	f.mAyse, _ = id("Yalnız Ayşe")
	f.mYeni, _ = id("Yeni üyeye")
	f.mShared, f.tShared = id("Ortak ileti")
	return f
}

// deliver puts in a message from outside a second before now, has the
// reader read it a minute on, and answers its id.
func (f *teamFixture) deliver(in fakegraph.Inbound) int64 {
	f.t.Helper()
	in.ReceivedAt = f.clock.Add(-time.Second)
	if in.From.Address == "" {
		in.From = graph.EmailAddress{Address: "dis@example.com"}
	}
	if in.HTML == "" {
		in.HTML = "<p>" + in.Subject + "</p>"
	}
	f.fake.Deliver(in)
	f.clock = f.clock.Add(time.Minute)
	f.poll()
	var id int64
	if err := f.db.Pool.QueryRow(context.Background(),
		`SELECT id FROM messages WHERE subject = $1 AND duplicate_of IS NULL ORDER BY id DESC LIMIT 1`, in.Subject).Scan(&id); err != nil {
		f.t.Fatalf("%s: %v", in.Subject, err)
	}
	return id
}

// sees says whether sub's own "Benim postalarım" opens message id.
func (f *teamFixture) sees(sub string, id int64) bool {
	f.t.Helper()
	a := f.request("GET", fmt.Sprintf("/v1/me/messages/%d", id), sub, nil, nil)
	if a.status != 200 && a.status != 404 {
		f.t.Fatalf("GET message %d as %s: %d %s", id, sub, a.status, a.body)
	}
	return a.status == 200
}

func (f *teamFixture) get(path, sub string, v any) answer {
	f.t.Helper()
	a := f.request("GET", path, sub, nil, nil)
	if a.status != 200 {
		f.t.Fatalf("GET %s as %s: %d %s", path, sub, a.status, a.body)
	}
	if v != nil {
		if err := json.Unmarshal([]byte(a.body), v); err != nil {
			f.t.Fatalf("GET %s: %v %s", path, err, a.body)
		}
	}
	return a
}

func (f *teamFixture) postJSON(path, sub, body string) answer {
	f.t.Helper()
	return f.request("POST", path, sub, map[string]string{"Content-Type": "application/json"}, []byte(body))
}

func (f *teamFixture) audits(action string) []string {
	f.t.Helper()
	rows, err := f.db.Pool.Query(context.Background(),
		`SELECT coalesce(actor_sub, '') || ' ' || target || ' ' || details::text FROM audit_log WHERE action = $1 ORDER BY id`, action)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, line)
	}
	return out
}

func teamPath(format string, args ...any) string { return "/v1/team" + fmt.Sprintf(format, args...) }

func TestTeamMailbox(t *testing.T) {
	f := newTeamFixture(t)

	t.Run("who may do what", func(t *testing.T) {
		f.t = t
		reads := []string{teamPath("/threads"), teamPath("/threads/%d", f.tInfo), teamPath("/messages/%d", f.mInfo),
			teamPath("/search?q=bilgi"), teamPath("/counts")}
		for _, path := range reads {
			f.want(f.request("GET", path, "", nil, nil), 401, "")
			f.want(f.request("GET", path, subNoRole, nil, nil), 403, "server.forbidden")
			// skymail:use without skymail:manage: no team mailbox; nor for
			// ADMIN, whose skymail:addresses reads no mail.
			f.want(f.request("GET", path, subUse, nil, nil), 403, "server.forbidden")
			f.want(f.request("GET", path, subAdmin, nil, nil), 403, "server.forbidden")
			// skymail:manage without skymail:use (and no address), YK, DK.
			for _, sub := range []string{subTeamOnly, subYK, subDK} {
				f.get(path, sub, nil)
			}
		}
		// DK reads, never writes; nor does someone without skymail:manage.
		writes := []struct{ path, body string }{
			{teamPath("/messages/%d/read", f.mInfo), ""},
			{teamPath("/messages/%d/trash", f.mInfo), ""},
			{teamPath("/messages/batch"), fmt.Sprintf(`{"action": "read", "message_ids": [%d]}`, f.mInfo)},
			{teamPath("/trash/empty"), ""},
			{teamPath("/messages/%d/assign", f.mInfo), `{"addresses": ["` + ayse + `"]}`},
			{teamPath("/messages/%d/unassign", f.mInfo), `{"addresses": ["` + ayse + `"]}`},
			{teamPath("/reassign"), `{"from_sub": "` + subMember + `", "to_sub": "` + subUse + `"}`},
			{teamPath("/messages"), `{}`},
			{teamPath("/messages/%d/reply", f.mInfo), `{}`},
		}
		for _, w := range writes {
			for _, sub := range []string{subDK, subUse} {
				f.want(f.postJSON(w.path, sub, w.body), 403, "server.forbidden")
			}
			// ADMIN gives a leaver's mail to a successor (the Adresler
			// screen's), nothing else of the team's.
			if w.path != teamPath("/reassign") {
				f.want(f.postJSON(w.path, subAdmin, w.body), 403, "server.forbidden")
			}
		}
		// Nor anyone's mail, the team's signature or DK's reading log.
		for _, path := range []string{"/v1/people", fmt.Sprintf("/v1/people/%s/threads", subMember), "/v1/team/signature", "/v1/audit/mail-access",
			teamPath("/drafts"), teamPath("/sends")} {
			f.want(f.request("GET", path, subAdmin, nil, nil), 403, "server.forbidden")
		}
		f.get(teamPath("/reassignments?state=open"), subAdmin, nil)
		f.want(f.request("GET", teamPath("/messages/%d/compose?mode=reply", f.mInfo), subDK, nil, nil), 403, "server.forbidden")
		// A person's message is not the team's.
		f.want(f.request("GET", teamPath("/messages/%d", f.mAyse), subYK, nil, nil), 404, "mail.not_found")
		f.want(f.request("POST", teamPath("/messages/%d/read", f.mAyse), subYK, nil, nil), 404, "mail.not_found")
	})

	t.Run("views, sources and hints", func(t *testing.T) {
		f.t = t
		var open mail.ThreadPage
		f.get(teamPath("/threads"), subTeamOnly, &open)
		if !same(threadIDs(open), []int64{f.tShared, f.tBcc, f.tInfo}) {
			t.Fatalf("open %+v", open)
		}
		f.get(teamPath("/threads?source=info"), subTeamOnly, &open)
		if !same(threadIDs(open), []int64{f.tShared, f.tInfo}) {
			t.Fatalf("source=info %+v", open)
		}
		f.get(teamPath("/threads?source=unowned"), subTeamOnly, &open)
		if !same(threadIDs(open), []int64{f.tBcc}) {
			t.Fatalf("source=unowned %+v", open)
		}
		f.want(f.request("GET", teamPath("/threads?view=inbox"), subYK, nil, nil), 400, "mail.bad_query")
		f.want(f.request("GET", teamPath("/threads?source=hepsi"), subYK, nil, nil), 400, "mail.bad_query")
		f.want(f.request("GET", "/v1/me/threads?view=open", subYK, nil, nil), 400, "mail.bad_query")
		var m handlers.MessageDetail
		f.get(teamPath("/messages/%d", f.mInfo), subYK, &m)
		if m.Hint != "info" || m.Via != "" || !m.Writable || len(m.Attachments) != 1 ||
			!strings.HasPrefix(m.Attachments[0].URL, teamPath("/messages/%d/attachments/", f.mInfo)) {
			t.Fatalf("info message %+v", m)
		}
		f.get(teamPath("/messages/%d", f.mBcc), subYK, &m)
		if m.Hint != "bcc" {
			t.Fatalf("bcc message hint %q", m.Hint)
		}
		// info@ among the recipients, people too: it came to info@.
		var shared mail.Message
		f.get(teamPath("/messages/%d", f.mShared), subYK, &shared)
		if shared.Hint != "info" {
			t.Fatalf("shared message hint %q", shared.Hint)
		}
		f.get(teamPath("/messages/%d", f.mBcc), subDK, &m)
		if m.Writable {
			t.Fatal("DK's team view is writable")
		}
		f.get(teamPath("/messages/%d", f.mInfo), subDK, &m)
		if a := f.request("GET", m.Attachments[0].URL, subDK, nil, nil); a.status != 200 {
			t.Fatalf("DK's attachment %d", a.status)
		}
		var found mail.ThreadPage
		f.get(teamPath("/search?q=bilgi"), subYK, &found)
		if !same(threadIDs(found), []int64{f.tInfo}) {
			t.Fatalf("search %+v", found)
		}
		// Ayşe's message is not the team's to find.
		f.get(teamPath("/search?q=yalniz"), subYK, &found)
		if len(found.Items) != 0 {
			t.Fatalf("search found a person's message: %+v", found)
		}
	})

	t.Run("the team's state is one for all of YK", func(t *testing.T) {
		f.t = t
		f.want(f.request("POST", teamPath("/messages/%d/read", f.mInfo), subYK, nil, nil), 200, "")
		var m mail.Message
		f.get(teamPath("/messages/%d", f.mInfo), subTeamOnly, &m)
		if !m.State.Read {
			t.Fatal("YK's read is not the team's")
		}
		if n := f.count(`SELECT count(*) FROM message_states WHERE view = 'team' AND message_id = $1 AND updated_by = $2`, f.mInfo, subYK); n != 1 {
			t.Fatal("who changed it is not kept")
		}
		var counts mail.TeamCounts
		f.get(teamPath("/counts"), subDK, &counts)
		if counts.Open != 2 {
			t.Fatalf("counts %+v", counts)
		}
		// YK reading the team's mail is not logged; DK's is.
		before := len(f.audits(mail.AuditMessageOpened))
		f.get(teamPath("/messages/%d", f.mInfo), subYK, nil)
		if len(f.audits(mail.AuditMessageOpened)) != before {
			t.Fatal("YK's reading was logged")
		}
		f.get(teamPath("/messages/%d", f.mInfo), subDK, nil)
		f.get(teamPath("/threads?source=info"), subDK, nil)
		lines := f.audits(mail.AuditMessageOpened)
		if len(lines) != before+1 || !strings.HasPrefix(lines[len(lines)-1], subDK+" message:"+fmt.Sprint(f.mInfo)) ||
			!strings.Contains(lines[len(lines)-1], `"view": "team"`) {
			t.Fatalf("DK's opening: %v", lines)
		}
		if lines := f.audits(mail.AuditThreadsListed); len(lines) == 0 || !strings.Contains(lines[len(lines)-1], `"source": "info"`) {
			t.Fatalf("DK's list: %v", lines)
		}
		// DK's reading changes nothing.
		f.get(teamPath("/messages/%d", f.mBcc), subDK, &m)
		if m.State.Read {
			t.Fatal("DK's reading marked it read")
		}
	})

	t.Run("trash and its audit", func(t *testing.T) {
		f.t = t
		f.want(f.request("POST", teamPath("/messages/%d/trash", f.mBcc), subTeamOnly, nil, nil), 200, "")
		if lines := f.audits(mail.AuditTeamTrashed); len(lines) != 1 || !strings.HasPrefix(lines[0], subTeamOnly+" message:"+fmt.Sprint(f.mBcc)) {
			t.Fatalf("trash audit %v", lines)
		}
		var trash mail.ThreadPage
		f.get(teamPath("/threads?view=trash"), subYK, &trash)
		if !same(threadIDs(trash), []int64{f.tBcc}) {
			t.Fatalf("trash %+v", trash)
		}
		var emptied handlers.EmptyTrashResponse
		a := f.request("POST", teamPath("/trash/empty"), subYK, nil, nil)
		f.want(a, 200, "")
		_ = json.Unmarshal([]byte(a.body), &emptied)
		if emptied.Hidden != 1 {
			t.Fatalf("emptied %+v", emptied)
		}
		if lines := f.audits(mail.AuditTeamTrashEmptied); len(lines) != 1 || !strings.Contains(lines[0], fmt.Sprint(f.mBcc)) {
			t.Fatalf("empty audit %v", lines)
		}
		// Gone for YK; DK still sees it, hidden.
		f.get(teamPath("/threads?view=trash"), subYK, &trash)
		if len(trash.Items) != 0 {
			t.Fatalf("YK's trash %+v", trash)
		}
		f.want(f.request("GET", teamPath("/messages/%d", f.mBcc), subYK, nil, nil), 404, "mail.not_found")
		var m mail.Message
		f.get(teamPath("/messages/%d", f.mBcc), subDK, &m)
		if !m.State.Hidden {
			t.Fatal("DK does not see the hidden message")
		}
	})

	t.Run("assign and unassign", func(t *testing.T) {
		f.t = t
		f.want(f.postJSON(teamPath("/messages/%d/assign", f.mInfo), subTeamOnly, `{"addresses": ["eski@yildizskylab.com"]}`), 409, "mail.assignee_not_active")
		f.want(f.postJSON(teamPath("/messages/%d/assign", f.mInfo), subTeamOnly, `{"addresses": []}`), 400, "mail.bad_assignment")
		f.want(f.postJSON(teamPath("/messages/%d/assign", f.mAyse), subTeamOnly, `{"addresses": ["`+kagan+`"]}`), 404, "mail.not_found")
		a := f.postJSON(teamPath("/messages/%d/assign", f.mInfo), subTeamOnly, `{"addresses": ["`+strings.ToUpper(ayse)+`", "`+kagan+`"]}`)
		f.want(a, 200, "")
		var got handlers.AssignmentResponse
		_ = json.Unmarshal([]byte(a.body), &got)
		if len(got.AssignedTo) != 2 {
			t.Fatalf("assigned %+v", got)
		}
		// Again: nothing new.
		f.want(f.postJSON(teamPath("/messages/%d/assign", f.mInfo), subYK, `{"addresses": ["`+ayse+`"]}`), 200, "")
		if lines := f.audits(mail.AuditAssigned); len(lines) != 2 || !strings.Contains(lines[0], subUse) {
			t.Fatalf("assign audit %v", lines)
		}
		// Ayşe has it in her own mailbox, assigned.
		var mine mail.Message
		f.get(fmt.Sprintf("/v1/me/messages/%d", f.mInfo), subUse, &mine)
		if mine.Via != "assigned" || len(mine.AssignedTo) != 0 {
			t.Fatalf("Ayşe's %+v", mine)
		}
		// The team: assigned, no longer open.
		var page mail.ThreadPage
		f.get(teamPath("/threads"), subYK, &page)
		if slices.Contains(threadIDs(page), f.tInfo) {
			t.Fatalf("an assigned message is still open: %+v", page)
		}
		f.get(teamPath("/threads?view=assigned"), subYK, &page)
		if !same(threadIDs(page), []int64{f.tInfo}) || len(page.Items[0].AssignedTo) != 2 {
			t.Fatalf("assigned %+v", page)
		}
		var m mail.Message
		f.get(teamPath("/messages/%d", f.mInfo), subDK, &m)
		if len(m.AssignedTo) != 2 {
			t.Fatalf("DK sees %+v", m.AssignedTo)
		}
		// Ayşe's state is her own, not the team's.
		f.want(f.request("POST", fmt.Sprintf("/v1/me/messages/%d/star", f.mInfo), subUse, nil, nil), 200, "")
		f.get(teamPath("/messages/%d", f.mInfo), subYK, &m)
		if m.State.Starred {
			t.Fatal("Ayşe's star is the team's")
		}

		a = f.postJSON(teamPath("/messages/%d/unassign", f.mInfo), subYK, `{"addresses": ["`+ayse+`", "yok@yildizskylab.com"]}`)
		f.want(a, 200, "")
		_ = json.Unmarshal([]byte(a.body), &got)
		if len(got.AssignedTo) != 1 || got.AssignedTo[0].Address != kagan {
			t.Fatalf("after unassign %+v", got)
		}
		f.want(f.request("GET", fmt.Sprintf("/v1/me/messages/%d", f.mInfo), subUse, nil, nil), 404, "mail.not_found")
		if n := f.count(`SELECT count(*) FROM message_states WHERE view = $1`, "person:"+subUse); n != 0 {
			t.Fatal("Ayşe's state of it stayed")
		}
		if lines := f.audits(mail.AuditUnassigned); len(lines) != 1 {
			t.Fatalf("unassign audit %v", lines)
		}

		// Given to someone who had trashed (and hidden) it: they see it again.
		f.want(f.request("POST", fmt.Sprintf("/v1/me/messages/%d/trash", f.mShared), subUse, nil, nil), 200, "")
		f.want(f.request("POST", "/v1/me/trash/empty", subUse, nil, nil), 200, "")
		f.want(f.request("GET", fmt.Sprintf("/v1/me/messages/%d", f.mShared), subUse, nil, nil), 404, "mail.not_found")
		f.want(f.postJSON(teamPath("/messages/%d/assign", f.mShared), subYK, `{"addresses": ["`+ayse+`"]}`), 200, "")
		var again mail.Message
		f.get(fmt.Sprintf("/v1/me/messages/%d", f.mShared), subUse, &again)
		if again.State.Trashed || again.State.Hidden || again.Via != "to" {
			t.Fatalf("Ayşe's after the assignment %+v", again)
		}
	})

	t.Run("a leaver's mail to a successor", func(t *testing.T) {
		f.t = t
		body := `{"from_sub": "` + subMember + `", "to_sub": "` + subUse + `"}`
		// A message to yeni.uye@ and info@: the team's too.
		mBoth := f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: yeniUye}, {Address: addresses.Mailbox}}, Subject: "Yeniye ve ekibe"})
		f.want(f.postJSON(teamPath("/reassign"), subYK, body), 409, "mail.person_still_active")
		if _, err := addresses.NewStore(f.db.Pool).Release(context.Background(), subYK, yeniUye, f.clock); err != nil {
			t.Fatal(err)
		}
		f.want(f.postJSON(teamPath("/reassign"), subYK, `{"from_sub": "`+subNoRole+`", "to_sub": "`+subUse+`"}`), 404, "mail.person_not_found")
		f.want(f.postJSON(teamPath("/reassign"), subYK, `{"from_sub": "`+subMember+`", "to_sub": "`+subTeamOnly+`"}`), 409, "mail.assignee_not_active")
		f.want(f.postJSON(teamPath("/reassign"), subYK, `{"from_sub": "`+subMember+`", "to_sub": "`+subMember+`"}`), 400, "mail.bad_reassignment")
		// A pending address is still theirs too.
		store := addresses.NewStore(f.db.Pool)
		if _, err := store.AssignMember(context.Background(), subYK, "yeni.adres@yildizskylab.com", subMember, ykMember, f.clock); err != nil {
			t.Fatal(err)
		}
		f.want(f.postJSON(teamPath("/reassign"), subYK, body), 409, "mail.person_still_active")
		if err := store.Cancel(context.Background(), subYK, "yeni.adres@yildizskylab.com"); err != nil {
			t.Fatal(err)
		}
		// ADMIN reads no mail: never to themselves (YK keeps it as before).
		f.want(f.postJSON(teamPath("/reassign"), subAdmin, `{"from_sub": "`+subMember+`", "to_sub": "`+subAdmin+`"}`), 403, "mail.reassign_to_self")
		f.want(f.postJSON(teamPath("/reassign"), subYK, `{"from_sub": "`+subNoRole+`", "to_sub": "`+subYK+`"}`), 404, "mail.person_not_found")
		// ADMIN (skymail:addresses) gives it, as YK does: the audit log
		// names ADMIN.
		a := f.postJSON(teamPath("/reassign"), subAdmin, body)
		f.want(a, 200, "")
		var got mail.Reassignment
		_ = json.Unmarshal([]byte(a.body), &got)
		if got.Assigned != 2 || got.ID < 1 {
			t.Fatalf("reassigned %+v", got)
		}
		var m mail.Message
		f.get(fmt.Sprintf("/v1/me/messages/%d", f.mYeni), subUse, &m)
		if m.Via != "assigned" {
			t.Fatalf("successor's %+v", m)
		}
		// The leaver's view stays for DK.
		f.get(fmt.Sprintf("/v1/people/%s/messages/%d", subMember, f.mYeni), subDK, nil)
		if lines := f.audits(mail.AuditReassigned); len(lines) != 1 || !strings.HasPrefix(lines[0], subAdmin+" ") || !strings.Contains(lines[0], subUse) ||
			!strings.Contains(lines[0], fmt.Sprintf(`"messages": [%d, %d]`, f.mYeni, mBoth)) || !strings.Contains(lines[0], fmt.Sprintf("reassignment:%d", got.ID)) {
			t.Fatalf("reassign audit %v", lines)
		}
		// A reply to the leaver's message, to the leaver's address, reaches
		// the successor through the reassignment.
		r1 := f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: yeniUye}}, Subject: "Re: Yeni üyeye",
			InternetMessageID: "<yeni-r1@example.com>", InReplyTo: "<yeni@example.com>"})
		if !f.sees(subUse, r1) {
			t.Fatal("the successor does not see the reply")
		}
		// The team gives the team's message to her as well: a new assignment
		// of its own (counted, logged), which the revoke leaves.
		before := len(f.audits(mail.AuditAssigned))
		a = f.postJSON(teamPath("/messages/%d/assign", mBoth), subYK, `{"addresses": ["`+ayse+`"]}`)
		f.want(a, 200, "")
		if len(f.audits(mail.AuditAssigned)) != before+1 {
			t.Fatal("the assignment over the reassignment's was not counted")
		}
		// The leaver gets the address back: mail to them alone, as a reply,
		// is theirs again, not the successor's.
		back, err := store.AssignMember(context.Background(), subYK, yeniUye, subMember, ykMember, f.clock)
		if err != nil {
			t.Fatal(err)
		}
		if back.State != addresses.StateActive {
			if _, err := store.ConfirmMember(context.Background(), subYK, yeniUye, subMember, ykMember, f.clock); err != nil {
				t.Fatal(err)
			}
		}
		f.clock = f.clock.Add(time.Minute)
		rBack := f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: yeniUye}}, Subject: "Re: Yeni üyeye (döndü)",
			InReplyTo: "<yeni@example.com>"})
		if f.sees(subUse, rBack) || !f.sees(subMember, rBack) {
			t.Fatal("mail to the leaver, back with the address, reached the successor")
		}
		// Not a message of the team's: only the revoke takes it back.
		f.want(f.postJSON(teamPath("/messages/%d/unassign", f.mYeni), subYK, `{"addresses": ["`+ayse+`"]}`), 404, "mail.not_found")
		f.want(f.request("POST", teamPath("/reassign/%d/revoke", got.ID), subDK, nil, nil), 403, "server.forbidden")
		f.want(f.request("POST", teamPath("/reassign/%d/revoke", got.ID+100), subYK, nil, nil), 404, "mail.reassignment_not_found")
		f.want(f.request("POST", teamPath("/reassign/%d/revoke", got.ID), subAdmin, nil, nil), 204, "")
		f.want(f.request("GET", fmt.Sprintf("/v1/me/messages/%d", f.mYeni), subUse, nil, nil), 404, "mail.not_found")
		if f.sees(subUse, r1) {
			t.Fatal("the revoke left the inherited reply")
		}
		if !f.sees(subUse, mBoth) {
			t.Fatal("the revoke took the team's own assignment")
		}
		f.want(f.request("POST", teamPath("/reassign/%d/revoke", got.ID), subYK, nil, nil), 404, "mail.reassignment_not_found")
		if lines := f.audits(mail.AuditReassignmentRevoked); len(lines) != 1 || !strings.HasPrefix(lines[0], subAdmin+" ") || !strings.Contains(lines[0], fmt.Sprintf(`"messages": [%d, %d]`, f.mYeni, r1)) {
			t.Fatalf("revoke audit %v", lines)
		}
		// A later reply no longer reaches her.
		r2 := f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: yeniUye}}, Subject: "Re: Re: Yeni üyeye",
			InReplyTo: "<yeni-r1@example.com>"})
		if f.sees(subUse, r2) {
			t.Fatal("a reply after the revoke reached the former successor")
		}
		// Ayşe's own mail stays hers.
		f.get(fmt.Sprintf("/v1/me/messages/%d", f.mAyse), subUse, nil)
	})

	t.Run("sending as info@", func(t *testing.T) {
		f.t = t
		post := func(sub, path string, m any) answer {
			raw, _ := json.Marshal(m)
			return f.request("POST", path, sub, map[string]string{"Content-Type": "application/json", "Idempotency-Key": f.key()}, raw)
		}
		// Not another's address, not a plus tag; one's own when one has one.
		f.want(post(subTeamOnly, teamPath("/messages"), msg(kagan, "Başkası adına", sponsor)), 403, "mail.from_not_allowed")
		f.want(post(subYK, teamPath("/messages"), msg(ayse, "Başkası adına", sponsor)), 403, "mail.from_not_allowed")
		f.want(post(subYK, teamPath("/messages"), msg("info+x@yildizskylab.com", "Artı", sponsor)), 403, "mail.from_not_allowed")
		// From info@ in a person's own mailbox: never.
		f.want(f.post(subYK, f.key(), msg(addresses.Mailbox, "Kişiden info", sponsor)), 403, "mail.from_not_allowed")

		m := msg("", "Ekipten duyuru", sponsor)
		m["bcc"] = []map[string]string{{"address": "gizli.alici@example.com"}}
		a := post(subTeamOnly, teamPath("/messages"), m)
		f.want(a, 202, "")
		rec := a.send(t)
		if rec.From != addresses.Mailbox {
			t.Fatalf("from %q", rec.From)
		}
		copies := f.sentCopies("Ekipten duyuru")
		if len(copies) != 1 || copies[0].From == nil || copies[0].From.EmailAddress.Address != addresses.Mailbox || copies[0].From.EmailAddress.Name != "" {
			t.Fatalf("sent copy %+v", copies)
		}
		lines := f.audits(send.AuditTeamSent)
		if len(lines) != 1 || !strings.HasPrefix(lines[0], subTeamOnly+" send:"+rec.ID.String()) || !strings.Contains(lines[0], `"kind": "new"`) {
			t.Fatalf("send audit %v", lines)
		}
		// The caller polls it without an address of their own.
		f.get(teamPath("/sends/%s", rec.ID), subTeamOnly, nil)

		// One's own address from the team's mailbox: theirs, not logged.
		f.want(post(subYK, teamPath("/messages"), msg(kagan, "Kendi adresimden", sponsor)), 202, "")
		if len(f.audits(send.AuditTeamSent)) != 1 {
			t.Fatal("a send from one's own address was logged as info@'s")
		}

		f.clock = f.clock.Add(time.Minute)
		f.poll()
		var sent mail.ThreadPage
		f.get(teamPath("/threads?view=sent"), subYK, &sent)
		if len(sent.Items) != 1 || sent.Items[0].Subject != "Ekipten duyuru" {
			t.Fatalf("team's sent %+v", sent)
		}
		var thread mail.Thread
		f.get(teamPath("/threads/%d", sent.Items[0].ID), subTeamOnly, &thread)
		if len(thread.Messages) != 1 || len(thread.Messages[0].Bcc) != 1 || !thread.Messages[0].Sent {
			t.Fatalf("the sender's view of it %+v", thread)
		}
		// Bcc only to its sender.
		for _, sub := range []string{subYK, subDK} {
			var other mail.Thread
			f.get(teamPath("/threads/%d", sent.Items[0].ID), sub, &other)
			if len(other.Messages) != 1 || len(other.Messages[0].Bcc) != 0 {
				t.Fatalf("%s sees the Bcc", sub)
			}
		}
		var got send.Send
		f.get(teamPath("/sends/%s", rec.ID), subTeamOnly, &got)
		if got.State != send.StateConfirmed {
			t.Fatalf("the send %+v", got)
		}
		f.noContent("Ekipten duyuru", "gizli.alici", sponsor)
	})

	t.Run("replying as info@", func(t *testing.T) {
		f.t = t
		var c send.Compose
		f.get(teamPath("/messages/%d/compose?mode=reply", f.mInfo), subYK, &c)
		if c.From != addresses.Mailbox || len(c.To) != 1 || c.To[0].Address != "dis@example.com" {
			t.Fatalf("compose %+v", c)
		}
		raw, _ := json.Marshal(map[string]any{"body": map[string]string{"content_type": "text", "content": "Teşekkürler"}})
		a := f.request("POST", teamPath("/messages/%d/reply", f.mInfo), subYK,
			map[string]string{"Content-Type": "application/json", "Idempotency-Key": f.key()}, raw)
		f.want(a, 202, "")
		if rec := a.send(t); rec.From != addresses.Mailbox {
			t.Fatalf("reply from %q", rec.From)
		}
		lines := f.audits(send.AuditTeamSent)
		if last := lines[len(lines)-1]; !strings.HasPrefix(last, subYK) || !strings.Contains(last, `"kind": "reply"`) ||
			!strings.Contains(last, fmt.Sprintf(`"message_id": %d`, f.mInfo)) {
			t.Fatalf("reply audit %v", lines)
		}
		f.clock = f.clock.Add(time.Minute)
		f.poll()
		// The reply joins the conversation, in the team's view; Kağan, to
		// whom the message was given, sees it in his own.
		var thread mail.Thread
		f.get(teamPath("/threads/%d", f.tInfo), subYK, &thread)
		if len(thread.Messages) != 2 || !thread.Messages[1].Sent {
			t.Fatalf("team's conversation %+v", thread)
		}
		// Replying to a person's message from the team's mailbox: none.
		f.want(f.request("POST", teamPath("/messages/%d/reply", f.mAyse), subYK,
			map[string]string{"Content-Type": "application/json", "Idempotency-Key": f.key()}, raw), 404, "mail.not_found")

		// It came to Kağan's address too: his reply is from it by default;
		// someone else's from info@.
		f.get(teamPath("/messages/%d/compose?mode=reply-all", f.mShared), subYK, &c)
		if c.From != kagan || slices.ContainsFunc(c.Cc, func(r send.Recipient) bool { return r.Address == kagan }) {
			t.Fatalf("Kağan's compose %+v", c)
		}
		f.get(teamPath("/messages/%d/compose?mode=reply", f.mShared), subTeamOnly, &c)
		if c.From != addresses.Mailbox {
			t.Fatalf("compose without an address %+v", c)
		}
	})

	t.Run("an assigned conversation's new message stays assigned", func(t *testing.T) {
		f.t = t
		f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: "dis@example.com"}, To: []graph.EmailAddress{{Address: addresses.Mailbox}},
			Subject: "Re: Bilgi isteği", InReplyTo: "<info@example.com>", ReceivedAt: f.clock.Add(-time.Second), HTML: "<p>ek soru</p>"})
		f.clock = f.clock.Add(time.Minute)
		f.poll()
		var reply int64
		if err := f.db.Pool.QueryRow(context.Background(), `SELECT id FROM messages WHERE subject = 'Re: Bilgi isteği' AND direction = 'received'`).Scan(&reply); err != nil {
			t.Fatal(err)
		}
		var page mail.ThreadPage
		f.get(teamPath("/threads"), subYK, &page)
		if slices.Contains(threadIDs(page), f.tInfo) {
			t.Fatalf("the reply opened the conversation again: %+v", page)
		}
		f.get(teamPath("/threads?view=assigned"), subYK, &page)
		if !slices.Contains(threadIDs(page), f.tInfo) {
			t.Fatalf("assigned %+v", page)
		}
		var m mail.Message
		f.get(teamPath("/messages/%d", reply), subYK, &m)
		if len(m.AssignedTo) != 1 || m.AssignedTo[0].Address != kagan {
			t.Fatalf("the reply's assignees %+v", m.AssignedTo)
		}
		f.get(fmt.Sprintf("/v1/me/messages/%d", reply), subYK, nil)
		if lines := f.audits(mail.AuditAssigned); !strings.Contains(lines[len(lines)-1], `"inherited": true`) ||
			!strings.HasPrefix(lines[len(lines)-1], " message:") {
			t.Fatalf("inherited audit %v", lines)
		}
	})

	t.Run("taking an assignment back takes its conversation", func(t *testing.T) {
		f.t = t
		q := f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: addresses.Mailbox}}, Subject: "Soru", InternetMessageID: "<soru@example.com>"})
		f.want(f.postJSON(teamPath("/messages/%d/assign", q), subYK, `{"addresses": ["`+kagan+`"]}`), 200, "")
		r1 := f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: addresses.Mailbox}}, Subject: "Re: Soru",
			InternetMessageID: "<soru-r1@example.com>", InReplyTo: "<soru@example.com>"})
		if !f.sees(subYK, q) || !f.sees(subYK, r1) {
			t.Fatal("Kağan does not see the assigned conversation")
		}
		f.want(f.postJSON(teamPath("/messages/%d/unassign", q), subYK, `{"addresses": ["`+kagan+`"]}`), 200, "")
		if f.sees(subYK, q) || f.sees(subYK, r1) {
			t.Fatal("the unassign left part of the conversation")
		}
		if lines := f.audits(mail.AuditUnassigned); !strings.Contains(lines[len(lines)-1], fmt.Sprintf(`"inherited_messages": [%d]`, r1)) {
			t.Fatalf("unassign audit %v", lines)
		}
		r2 := f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: addresses.Mailbox}}, Subject: "Re: Re: Soru",
			InReplyTo: "<soru-r1@example.com>"})
		if f.sees(subYK, r2) {
			t.Fatal("a reply after the unassign reached the former assignee")
		}
		var m mail.Message
		f.get(teamPath("/messages/%d", r2), subYK, &m)
		if len(m.AssignedTo) != 0 {
			t.Fatalf("the reply is assigned %+v", m.AssignedTo)
		}

		// Taken back from a reply that took it over: up to its origin.
		f.want(f.postJSON(teamPath("/messages/%d/assign", q), subYK, `{"addresses": ["`+kagan+`"]}`), 200, "")
		r3 := f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: addresses.Mailbox}}, Subject: "Re: Soru 3",
			InReplyTo: "<soru@example.com>"})
		if !f.sees(subYK, r3) {
			t.Fatal("the reply did not take the assignment over")
		}
		f.want(f.postJSON(teamPath("/messages/%d/unassign", r3), subYK, `{"addresses": ["`+kagan+`"]}`), 200, "")
		if f.sees(subYK, q) || f.sees(subYK, r3) {
			t.Fatal("unassigning the reply left its origin")
		}
		lines := f.audits(mail.AuditUnassigned)
		if last := lines[len(lines)-1]; !strings.Contains(last, fmt.Sprintf(`"origin_message": %d`, q)) || strings.Contains(last, "inherited_messages") {
			t.Fatalf("unassign audit %v", last)
		}
	})

	t.Run("a person's side conversation does not flow to the assignee", func(t *testing.T) {
		f.t = t
		q := f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: addresses.Mailbox}, {Address: ayse}},
			Subject: "Ortak soru", InternetMessageID: "<ortak-soru@example.com>"})
		f.want(f.postJSON(teamPath("/messages/%d/assign", q), subYK, `{"addresses": ["`+kagan+`"]}`), 200, "")
		if !f.sees(subYK, q) {
			t.Fatal("Kağan does not see the message given to him")
		}
		// Ayşe answers from her own address, without info@ (Outlook).
		reply := map[string]any{"message": map[string]any{
			"subject":      "Re: Ortak soru (Ayşe)",
			"body":         map[string]string{"contentType": "html", "content": "<p>kendi yanıtım</p>"},
			"from":         map[string]any{"emailAddress": map[string]string{"address": ayse}},
			"toRecipients": []any{map[string]any{"emailAddress": map[string]string{"address": "dis@example.com"}}},
			"singleValueExtendedProperties": []any{
				map[string]string{"id": graph.InReplyToProperty, "value": "<ortak-soru@example.com>"},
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
		// Someone outside writes to Ayşe alone, as a reply to it.
		outside := f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: ayse}}, Subject: "Re: Ortak soru (yalnız Ayşe)",
			InReplyTo: "<ortak-soru@example.com>"})
		var own int64
		if err := f.db.Pool.QueryRow(context.Background(),
			`SELECT id FROM messages WHERE subject = 'Re: Ortak soru (Ayşe)' AND direction = 'sent'`).Scan(&own); err != nil {
			t.Fatal(err)
		}
		for _, id := range []int64{own, outside} {
			if !f.sees(subUse, id) {
				t.Fatalf("Ayşe does not see her own conversation's %d", id)
			}
			if f.sees(subYK, id) {
				t.Fatalf("the assignee sees Ayşe's side conversation (%d)", id)
			}
			if n := f.count(`SELECT count(*) FROM assignments WHERE message_id = $1`, id); n != 0 {
				t.Fatalf("message %d took the assignment over", id)
			}
		}
		// The team's own reply still takes it over.
		teamReply := f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: addresses.Mailbox}}, Subject: "Re: Ortak soru (info@)",
			InReplyTo: "<ortak-soru@example.com>"})
		if !f.sees(subYK, teamReply) {
			t.Fatal("a reply the team sees did not reach the assignee")
		}
	})

	t.Run("a released assignee's message is open again", func(t *testing.T) {
		f.t = t
		if _, err := addresses.NewStore(f.db.Pool).Release(context.Background(), subYK, kagan, f.clock); err != nil {
			t.Fatal(err)
		}
		var page mail.ThreadPage
		f.get(teamPath("/threads"), subYK, &page)
		if !slices.Contains(threadIDs(page), f.tInfo) {
			t.Fatalf("not open again: %+v", page)
		}
		f.get(teamPath("/threads?view=assigned"), subYK, &page)
		if slices.Contains(threadIDs(page), f.tInfo) {
			t.Fatalf("still assigned: %+v", page)
		}
		var m mail.Message
		f.get(teamPath("/messages/%d", f.mInfo), subYK, &m)
		if len(m.AssignedTo) != 0 {
			t.Fatalf("assigned_to %+v", m.AssignedTo)
		}
		// It may be given to someone else.
		f.want(f.postJSON(teamPath("/messages/%d/assign", f.mInfo), subYK, `{"addresses": ["`+ayse+`"]}`), 200, "")

		// Kağan gets his address back: the dropped assignment stays dropped
		// (no access by surprise); only a new one counts.
		f.clock = f.clock.Add(time.Hour)
		store := addresses.NewStore(f.db.Pool)
		back, err := store.AssignMember(context.Background(), subYK, kagan, subYK, ykMember, f.clock)
		if err != nil {
			t.Fatal(err)
		}
		// Released, still an alias in Exchange: active again at once, or
		// pending until confirmed.
		if back.State != addresses.StateActive {
			if _, err := store.ConfirmMember(context.Background(), subYK, kagan, subYK, ykMember, f.clock); err != nil {
				t.Fatal(err)
			}
		}
		// His own mailbox does not open what was given to him before.
		if f.sees(subYK, f.mInfo) {
			t.Fatal("Kağan's dropped assignment opens his mailbox again")
		}
		var after mail.Message
		f.get(teamPath("/messages/%d", f.mInfo), subYK, &after)
		if len(after.AssignedTo) != 1 || after.AssignedTo[0].Address != ayse {
			t.Fatalf("assigned_to after Kağan's address came back %+v", after.AssignedTo)
		}
		var page2 mail.ThreadPage
		f.get(teamPath("/threads?view=assigned"), subYK, &page2)
		for _, th := range page2.Items {
			if slices.Contains(th.AssignedTo, kagan) {
				t.Fatalf("Kağan's dropped assignment counts again: %+v", th)
			}
		}
		f.clock = f.clock.Add(time.Minute)
		a := f.postJSON(teamPath("/messages/%d/assign", f.mInfo), subYK, `{"addresses": ["`+kagan+`"]}`)
		f.want(a, 200, "")
		var got handlers.AssignmentResponse
		_ = json.Unmarshal([]byte(a.body), &got)
		if len(got.AssignedTo) != 2 || !f.sees(subYK, f.mInfo) {
			t.Fatalf("a new assignment %+v", got)
		}
	})
}

// YK writes to a member as info@; the member's answer goes to info@, where
// the team sees it.
func TestAPersonsReplyToInfo(t *testing.T) {
	f := newTeamFixture(t)
	raw, _ := json.Marshal(map[string]any{"to": []map[string]string{{"address": ayse}}, "cc": []map[string]string{{"address": sponsor}},
		"subject": "Ekipten soru", "body": map[string]string{"content_type": "text", "content": "Gelir misin?"}})
	f.want(f.request("POST", teamPath("/messages"), subTeamOnly,
		map[string]string{"Content-Type": "application/json", "Idempotency-Key": f.key()}, raw), 202, "")
	f.clock = f.clock.Add(time.Minute)
	f.poll()
	id := f.messageID(subUse, "Ekipten soru")
	for mode, cc := range map[string]int{"reply": 0, "reply-all": 1} {
		var c send.Compose
		f.get(fmt.Sprintf("/v1/me/messages/%d/compose?mode=%s", id, mode), subUse, &c)
		if c.From != ayse || len(c.To) != 1 || c.To[0].Address != addresses.Mailbox || len(c.Cc) != cc {
			t.Fatalf("%s: %+v", mode, c)
		}
	}
	f.want(f.respond(subUse, f.key(), "reply", id, map[string]any{"body": map[string]string{"content_type": "text", "content": "Gelirim"}}), 202, "")
	f.clock = f.clock.Add(time.Minute)
	f.poll()
	if n := f.count(`SELECT count(*) FROM messages m JOIN access a ON a.message_id = m.id
		WHERE a.view = 'team' AND m.direction = 'received' AND m.subject = 'RE: Ekipten soru' AND m.from_address = $1`, ayse); n != 1 {
		t.Fatalf("the team sees %d answers", n)
	}
}
