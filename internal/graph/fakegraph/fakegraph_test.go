package fakegraph_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
)

const (
	info  = "info@yildizskylab.com"
	kagan = "kagan.kivanc@yildizskylab.com"
	ayse  = "ayse.yilmaz@yildizskylab.com"
	dis   = "sponsor@example.com"
	sid   = "6f0e5c9a-1b2c-4d3e-8f90-a1b2c3d4e5f6"
)

var t0 = time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

type api struct {
	t    *testing.T
	fake *fakegraph.Server
	http *http.Client
}

func newAPI(t *testing.T, opts ...fakegraph.Option) *api {
	opts = append([]fakegraph.Option{fakegraph.WithClock(func() time.Time { return t0 })}, opts...)
	fake := fakegraph.New(info, opts...)
	return &api{t: t, fake: fake, http: fake.Client()}
}

// do sends a request to the mailbox's path; auth false leaves the token out.
func (a *api) do(method, path string, body any, auth bool, header ...string) (int, map[string]any) {
	a.t.Helper()
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		reader = bytes.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			a.t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	url := path
	if !strings.HasPrefix(path, "https://") {
		url = fakegraph.BaseURL + "/users/" + info + path
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		a.t.Fatal(err)
	}
	if auth {
		req.Header.Set("Authorization", "Bearer fake")
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := a.http.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func code(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func to(addresses ...string) []map[string]any {
	var out []map[string]any
	for _, a := range addresses {
		out = append(out, map[string]any{"emailAddress": map[string]string{"address": a}})
	}
	return out
}

func copies(fake *fakegraph.Server, folder string) []graph.Message {
	var out []graph.Message
	for _, m := range fake.Messages() {
		if m.ParentFolderID == fakegraph.FolderID(folder) {
			out = append(out, m)
		}
	}
	return out
}

// D1 + D3: from an alias, the sent copy keeps SkyMail's send UUID and the
// Bcc list; the copy delivered back names the alias in no header when it
// was a Bcc, only P2-Type, and has no send UUID.
func TestSendMailFromAnAliasWithABcc(t *testing.T) {
	a := newAPI(t)
	status, out := a.do("POST", "/sendMail", map[string]any{
		"message": map[string]any{
			"subject":       "Sponsorluk",
			"body":          map[string]string{"contentType": "html", "content": "<p>Merhaba</p>"},
			"from":          map[string]any{"emailAddress": map[string]string{"address": kagan}},
			"toRecipients":  to(dis),
			"bccRecipients": to(ayse),
			"singleValueExtendedProperties": []map[string]string{
				{"id": graph.SendIDProperty, "value": sid},
			},
		},
	}, true)
	if status != http.StatusAccepted {
		t.Fatalf("%d %v", status, out)
	}
	sent, inbox := copies(a.fake, graph.FolderSentItems), copies(a.fake, graph.FolderInbox)
	if len(sent) != 1 || len(inbox) != 1 {
		t.Fatalf("sent %d, inbox %d", len(sent), len(inbox))
	}
	s, in := sent[0], inbox[0]
	if s.From.EmailAddress.Address != kagan || s.Property(graph.SendIDProperty) != sid || len(s.BccRecipients) != 1 {
		t.Fatalf("sent copy: %+v", s)
	}
	if in.InternetMessageID != s.InternetMessageID || in.Property(graph.SendIDProperty) != "" || len(in.BccRecipients) != 0 {
		t.Fatalf("delivered copy: %+v", in)
	}
	raw, _ := json.Marshal(in.InternetMessageHeaders)
	if strings.Contains(string(raw), ayse) || in.Header(graph.HeaderP2Type) != "Bcc" {
		t.Fatalf("a Bcc left a trace: %s", raw)
	}
	if in.From.EmailAddress.Address != kagan {
		t.Fatalf("delivered from %v", in.From)
	}
}

func TestSendAsDenied(t *testing.T) {
	a := newAPI(t, fakegraph.WithAliases(kagan))
	for _, from := range []string{ayse, "x@example.com"} {
		status, out := a.do("POST", "/sendMail", map[string]any{"message": map[string]any{
			"from": map[string]any{"emailAddress": map[string]string{"address": from}}, "toRecipients": to(dis),
		}}, true)
		if status != http.StatusForbidden || code(out) != "ErrorSendAsDenied" {
			t.Fatalf("from %s: %d %v", from, status, out)
		}
	}
	if len(a.fake.Messages()) != 0 {
		t.Fatal("a refused send left a copy")
	}
}

// D2: a reply created without a from goes out from info@; with one, from
// the alias. The reply has In-Reply-To and a conversationId of its own.
func TestRepliesAndForwards(t *testing.T) {
	a := newAPI(t)
	orig := a.fake.Deliver(fakegraph.Inbound{
		From: graph.EmailAddress{Address: dis}, To: []graph.EmailAddress{{Address: kagan}, {Address: "diger@example.com"}},
		Cc: []graph.EmailAddress{{Address: info}}, Subject: "Teklif", HTML: "<p>Teklif ektedir</p>",
		InternetMessageID: "<teklif@example.com>", References: []string{"<onceki@example.com>"},
		Attachments: []graph.Attachment{{Name: "teklif.pdf", ContentType: "application/pdf", ContentBytes: []byte("%PDF")}},
	})
	original, _ := a.fake.Message(orig)

	status, out := a.do("POST", "/messages/"+orig+"/createReply", map[string]any{"comment": "Teşekkürler"}, true)
	if status != http.StatusCreated {
		t.Fatalf("%d %v", status, out)
	}
	reply, _ := a.fake.Message(out["id"].(string))
	if reply.From.EmailAddress.Address != info || !reply.Draft() || *reply.Subject != "RE: Teklif" {
		t.Fatalf("reply without a from: %+v", reply)
	}
	if reply.Property(graph.InReplyToProperty) != "<teklif@example.com>" ||
		reply.Property(graph.ReferencesProperty) != "<onceki@example.com> <teklif@example.com>" ||
		reply.ConversationID == original.ConversationID {
		t.Fatalf("reply headers: %+v", reply)
	}
	if len(reply.ToRecipients) != 1 || reply.ToRecipients[0].EmailAddress.Address != dis {
		t.Fatalf("reply to %+v", reply.ToRecipients)
	}

	status, out = a.do("POST", "/messages/"+orig+"/createReplyAll", map[string]any{
		"message": map[string]any{"from": map[string]any{"emailAddress": map[string]string{"address": kagan}}},
	}, true)
	all, _ := a.fake.Message(out["id"].(string))
	if status != http.StatusCreated || all.From.EmailAddress.Address != kagan {
		t.Fatalf("reply all with a from: %d %+v", status, all)
	}
	if got := graph.Addresses(all.ToRecipients); strings.Join(got, ",") != dis+",diger@example.com" || len(all.CcRecipients) != 0 {
		t.Fatalf("reply all: to %v cc %v", got, all.CcRecipients)
	}

	status, out = a.do("POST", "/messages/"+orig+"/createForward", map[string]any{"toRecipients": to(ayse)}, true)
	fwd, _ := a.fake.Message(out["id"].(string))
	if status != http.StatusCreated || *fwd.Subject != "FW: Teklif" || len(fwd.Attachments) != 1 || fwd.From.EmailAddress.Address != info {
		t.Fatalf("forward: %d %+v", status, fwd)
	}

	// Sending the reply: the draft goes, the sent copy carries In-Reply-To.
	if status, out := a.do("POST", "/messages/"+reply.ID+"/send", nil, true); status != http.StatusAccepted {
		t.Fatalf("send: %d %v", status, out)
	}
	if _, ok := a.fake.Message(reply.ID); ok {
		t.Fatal("the sent draft is still there")
	}
	sent := copies(a.fake, graph.FolderSentItems)
	if len(sent) != 1 || sent[0].Property(graph.InReplyToProperty) != "<teklif@example.com>" || sent[0].From.EmailAddress.Address != info {
		t.Fatalf("sent: %+v", sent)
	}
}

func TestDraftsAttachmentsAndUploadSessions(t *testing.T) {
	a := newAPI(t)
	status, out := a.do("POST", "/messages", map[string]any{
		"subject": "Taslak", "from": map[string]any{"emailAddress": map[string]string{"address": kagan}},
	}, true)
	if status != http.StatusCreated || out["isDraft"] != true {
		t.Fatalf("%d %v", status, out)
	}
	id := out["id"].(string)
	if status, out := a.do("PATCH", "/messages/"+id, map[string]any{"toRecipients": to(dis), "subject": "Son hali"}, true); status != 200 || out["subject"] != "Son hali" {
		t.Fatalf("patch: %d %v", status, out)
	}
	small := map[string]any{"@odata.type": graph.FileAttachmentType, "name": "a.txt", "contentType": "text/plain", "contentBytes": []byte("merhaba")}
	if status, out := a.do("POST", "/messages/"+id+"/attachments", small, true); status != http.StatusCreated {
		t.Fatalf("attachment: %d %v", status, out)
	}
	big := map[string]any{"@odata.type": graph.FileAttachmentType, "name": "b.bin", "contentBytes": make([]byte, fakegraph.MaxDirectAttachment+1)}
	if status, _ := a.do("POST", "/messages/"+id+"/attachments", big, true); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("a 3 MB+ attachment in one request: %d", status)
	}

	// An upload session: 3 MB or more, in pieces, without a token.
	if status, out := a.do("POST", "/messages/"+id+"/attachments/createUploadSession",
		map[string]any{"AttachmentItem": map[string]any{"attachmentType": "file", "name": "k.bin", "size": 10}}, true); status != 400 || code(out) != "ErrorAttachmentSizeShouldNotBeLessThanMinimumSize" {
		t.Fatalf("a small upload session: %d %v", status, out)
	}
	size := fakegraph.MaxDirectAttachment + 100
	status, out = a.do("POST", "/messages/"+id+"/attachments/createUploadSession",
		map[string]any{"AttachmentItem": map[string]any{"attachmentType": "file", "name": "buyuk.bin", "size": size, "contentType": "application/octet-stream"}}, true)
	if status != http.StatusCreated {
		t.Fatalf("upload session: %d %v", status, out)
	}
	uploadURL := out["uploadUrl"].(string)
	data := bytes.Repeat([]byte("x"), size)
	half := size / 2
	rng := func(a, b int) string { return fmt.Sprintf("bytes %d-%d/%d", a, b, size) }
	if status, _ := a.do("PUT", uploadURL, data[:half], true, "Content-Range", rng(0, half-1)); status != http.StatusUnauthorized {
		t.Fatalf("a piece with a token: %d", status)
	}
	if status, out := a.do("PUT", uploadURL, data[:half], false, "Content-Range", rng(0, half-1)); status != 200 {
		t.Fatalf("first piece: %d %v", status, out)
	}
	if status, _ := a.do("PUT", uploadURL, data[half:], false, "Content-Range", rng(half, size-1)); status != http.StatusCreated {
		t.Fatalf("last piece: %d", status)
	}
	draft, _ := a.fake.Message(id)
	if len(draft.Attachments) != 2 || draft.Attachments[1].Size != int64(size) {
		t.Fatalf("attachments: %d", len(draft.Attachments))
	}
	status, list := a.do("GET", "/messages/"+id+"/attachments", nil, true)
	if status != 200 || len(list["value"].([]any)) != 2 || list["value"].([]any)[0].(map[string]any)["contentBytes"] != nil {
		t.Fatalf("list: %d %v", status, list)
	}

	if status, out := a.do("POST", "/messages/"+id+"/send", nil, true); status != http.StatusAccepted {
		t.Fatalf("send: %d %v", status, out)
	}
	sent := copies(a.fake, graph.FolderSentItems)
	if len(sent) != 1 || *sent[0].Subject != "Son hali" || len(sent[0].Attachments) != 2 || sent[0].ID == id {
		t.Fatalf("sent: %+v", sent)
	}

	// 25 MB is the most a message carries.
	status, out = a.do("POST", "/messages", map[string]any{"subject": "Çok büyük", "toRecipients": to(dis)}, true)
	id = out["id"].(string)
	for i := range 9 {
		s := 3 << 20
		_, o := a.do("POST", "/messages/"+id+"/attachments/createUploadSession",
			map[string]any{"AttachmentItem": map[string]any{"attachmentType": "file", "name": fmt.Sprint(i), "size": s}}, true)
		if st, _ := a.do("PUT", o["uploadUrl"].(string), make([]byte, s), false, "Content-Range", fmt.Sprintf("bytes 0-%d/%d", s-1, s)); st != http.StatusCreated {
			t.Fatalf("piece %d: %d", i, st)
		}
	}
	if status, out := a.do("POST", "/messages/"+id+"/send", nil, true); status != http.StatusRequestEntityTooLarge || code(out) != "ErrorMessageSizeExceeded" {
		t.Fatalf("27 MB sent: %d %v", status, out)
	}

	if status, _ := a.do("DELETE", "/messages/"+id, nil, true); status != http.StatusNoContent {
		t.Fatalf("delete: %d", status)
	}
}

func TestScopeAuthAndQueries(t *testing.T) {
	a := newAPI(t)
	id := a.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: dis}, To: []graph.EmailAddress{{Address: info}}, Subject: "s", HTML: "<b>x</b>"})
	if status, out := a.do("GET", "/messages", nil, false); status != 401 || code(out) != "InvalidAuthenticationToken" {
		t.Fatalf("no token: %d %v", status, out)
	}
	if status, out := a.do("GET", fakegraph.BaseURL+"/users/hesap@yildizskylab.com/messages", nil, true); status != 403 || code(out) != "ErrorAccessDenied" {
		t.Fatalf("another mailbox: %d %v", status, out)
	}
	if status, out := a.do("GET", "/messages?$filter=isRead%20eq%20false", nil, true); status != 400 {
		t.Fatalf("a filter the fake does not read: %d %v", status, out)
	}
	_, out := a.do("GET", "/messages/"+id, nil, true)
	if _, ok := out["internetMessageHeaders"]; ok {
		t.Fatal("headers without $select")
	}
	if _, ok := out["singleValueExtendedProperties"]; ok {
		t.Fatal("extended properties without $expand")
	}
	_, out = a.do("GET", "/messages/"+id+"?$select=subject,internetMessageHeaders", nil, true)
	if _, ok := out["internetMessageHeaders"]; !ok || out["from"] != nil || out["subject"] != "s" {
		t.Fatalf("$select: %v", out)
	}
	if _, ok := a.fake.Message(id); !ok || !a.fake.Move(id, graph.FolderDeleted) {
		t.Fatal("move")
	}
	if m, _ := a.fake.Message(id); m.ID != id || m.ParentFolderID != fakegraph.FolderID(graph.FolderDeleted) {
		t.Fatalf("moved: %+v", m)
	}
	if _, err := (&http.Client{Transport: a.http.Transport}).Get("https://graph.microsoft.com/v1.0/me"); err == nil {
		t.Fatal("the fake's client reached another host")
	}
}
