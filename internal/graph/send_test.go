package graph_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
)

const alias = "kagan.kivanc@yildizskylab.com"

func newDraft(uuid string) graph.Message {
	subject := "Sponsorluk"
	return graph.Message{
		From:         &graph.Recipient{EmailAddress: graph.EmailAddress{Name: "Kağan Kıvanç", Address: alias}},
		ToRecipients: []graph.Recipient{{EmailAddress: graph.EmailAddress{Address: "sponsor@example.com"}}},
		Subject:      &subject,
		Body:         &graph.ItemBody{ContentType: "html", Content: "<p>Merhaba</p>"},
		Importance:   "normal",
		SingleValueExtendedProperties: []graph.ExtendedProperty{
			{ID: graph.SendIDProperty, Value: uuid},
		},
	}
}

// count is how many requests the fake served whose method is method and
// whose path ends with suffix.
func count(fake *fakegraph.Server, method, suffix string) int {
	n := 0
	for _, r := range fake.Requests() {
		if r.Method == method && strings.HasSuffix(r.Path, suffix) {
			n++
		}
	}
	return n
}

func TestADraftItsAttachmentsAndItsSend(t *testing.T) {
	fake := fakegraph.New(mailbox, fakegraph.WithClock(func() time.Time { return t0 }))
	c := fake.Graph()
	ctx := context.Background()
	const uuid = "6f0e5c9a-1b2c-4d3e-8f90-a1b2c3d4e5f6"
	id, err := c.CreateDraft(ctx, mailbox, newDraft(uuid))
	if err != nil || id == "" {
		t.Fatalf("draft: %q %v", id, err)
	}
	small := []byte("%PDF-1.7 küçük")
	if err := c.AddAttachment(ctx, mailbox, id, graph.Attachment{Name: "rapor.pdf", ContentType: "application/pdf", ContentBytes: small}); err != nil {
		t.Fatal(err)
	}
	// From 3 MB on, an upload session, in pieces, with no token.
	large := bytes.Repeat([]byte("ab"), graph.DirectAttachmentLimit/2+graph.UploadChunk)
	if err := c.UploadAttachment(ctx, mailbox, id, graph.Attachment{Name: "sunum.pptx", ContentType: "application/octet-stream", ContentBytes: large}); err != nil {
		t.Fatal(err)
	}
	if err := c.AddAttachment(ctx, mailbox, id, graph.Attachment{Name: "x", ContentBytes: large}); !errors.Is(err, graph.ErrTooLarge) {
		t.Fatalf("a large attachment in one request: %v", err)
	}
	if err := c.SendDraft(ctx, mailbox, id); err != nil {
		t.Fatal(err)
	}
	pieces := 0
	for _, r := range fake.Requests() {
		if strings.HasPrefix(r.Path, "/_upload/") {
			pieces++
			if r.HasAuth {
				t.Fatal("the token went to the upload URL")
			}
		}
	}
	if want := (len(large) + graph.UploadChunk - 1) / graph.UploadChunk; pieces != want {
		t.Fatalf("%d pieces, want %d", pieces, want)
	}
	msgs := fake.Messages()
	if len(msgs) != 1 || msgs[0].Draft() || msgs[0].ParentFolderID != fakegraph.FolderID(graph.FolderSentItems) {
		t.Fatalf("the sent copy: %+v", msgs)
	}
	sent := msgs[0]
	if sent.From.EmailAddress.Address != alias || sent.Property(graph.SendIDProperty) != uuid || len(sent.Attachments) != 2 ||
		!bytes.Equal(sent.Attachments[1].ContentBytes, large) || sent.Attachments[0].Name != "rapor.pdf" {
		t.Fatalf("sent copy: from %v, uuid %q, %d attachments", sent.From, sent.Property(graph.SendIDProperty), len(sent.Attachments))
	}
	// The draft's JSON: from written out, no Reply-To or Sender.
	var body map[string]any
	for _, r := range fake.Requests() {
		if r.Method == "POST" && strings.HasSuffix(r.Path, "/messages") {
			if err := json.Unmarshal(r.Body, &body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, ok := body["replyTo"]; ok {
		t.Fatal("replyTo in the draft")
	}
	if _, ok := body["sender"]; ok {
		t.Fatal("sender in the draft")
	}
	if from, _ := body["from"].(map[string]any); from == nil {
		t.Fatalf("no from: %v", body)
	}
	for _, r := range fake.Requests() {
		if r.Method == "POST" && strings.HasSuffix(r.Path, "/messages") && !bytes.Contains(r.Body, []byte("<p>Merhaba</p>")) {
			t.Fatalf("the HTML body was escaped: %s", r.Body)
		}
	}
}

func TestOnlyAThrottleRetriesAPost(t *testing.T) {
	ctx := context.Background()
	t.Run("a 5xx or a lost answer on the draft is not tried again", func(t *testing.T) {
		for _, status := range []int{500, 502, 503, 504} {
			fake := fakegraph.New(mailbox)
			s := &sleeps{}
			fake.FailNextOn("/messages", 1, status, "ServiceUnavailable", "1")
			_, err := fake.Graph(graph.WithSleep(s.sleep)).CreateDraft(ctx, mailbox, newDraft("u"))
			if err == nil || graph.Refused(err) || count(fake, "POST", "/messages") != 1 || len(fake.Messages()) != 0 {
				t.Fatalf("%d: %v, %d drafts asked for", status, err, count(fake, "POST", "/messages"))
			}
		}
	})
	t.Run("a throttle is waited for and tried again", func(t *testing.T) {
		fake := fakegraph.New(mailbox)
		s := &sleeps{}
		fake.FailNextOn("/messages", 1, 429, "ApplicationThrottled", "3")
		id, err := fake.Graph(graph.WithSleep(s.sleep)).CreateDraft(ctx, mailbox, newDraft("u"))
		if err != nil || id == "" || count(fake, "POST", "/messages") != 2 || len(s.waits) != 1 || s.waits[0].Seconds() != 3 {
			t.Fatalf("%v, %d requests, waits %v", err, count(fake, "POST", "/messages"), s.waits)
		}
	})
	t.Run("the send: a 5xx is unknown, never sent again", func(t *testing.T) {
		fake := fakegraph.New(mailbox)
		c := fake.Graph(graph.WithSleep((&sleeps{}).sleep))
		id, _ := c.CreateDraft(ctx, mailbox, newDraft("u"))
		fake.FailNextOn("/send", 1, 504, "", "")
		err := c.SendDraft(ctx, mailbox, id)
		if err == nil || graph.Refused(err) || count(fake, "POST", "/send") != 1 {
			t.Fatalf("%v, %d sends", err, count(fake, "POST", "/send"))
		}
		// A throttled send went nowhere: tried again.
		fake.FailNextOn("/send", 1, 429, "", "1")
		if err := c.SendDraft(ctx, mailbox, id); err != nil || count(fake, "POST", "/send") != 3 {
			t.Fatalf("throttled: %v, %d sends", err, count(fake, "POST", "/send"))
		}
	})
	t.Run("a refusal is Refused; send as denied is told apart", func(t *testing.T) {
		fake := fakegraph.New(mailbox, fakegraph.WithAliases("baska@yildizskylab.com"))
		c := fake.Graph()
		id, _ := c.CreateDraft(ctx, mailbox, newDraft("u"))
		err := c.SendDraft(ctx, mailbox, id)
		if !graph.Refused(err) || !graph.SendAsDenied(err) || strings.Contains(err.Error(), alias) {
			t.Fatalf("%v", err)
		}
		if err := c.DeleteDraft(ctx, mailbox, id); err != nil {
			t.Fatal(err)
		}
		if err := c.DeleteDraft(ctx, mailbox, id); err != nil {
			t.Fatalf("a draft gone already: %v", err)
		}
		if len(fake.Messages()) != 0 {
			t.Fatal("the draft is still there")
		}
		// For good (permanentDelete), not to Deleted Items (DELETE).
		if count(fake, "POST", "/permanentDelete") != 2 || count(fake, "DELETE", "/"+id) != 0 {
			t.Fatalf("deleted with %d permanentDelete, %d DELETE", count(fake, "POST", "/permanentDelete"), count(fake, "DELETE", "/"+id))
		}
	})
}

func TestAnUploadIsNotRedirected(t *testing.T) {
	var elsewhere int
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/createUploadSession"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"uploadUrl": "`+server.URL+`/upload"}`)
		case r.URL.Path == "/upload":
			http.Redirect(w, r, server.URL+"/elsewhere", http.StatusTemporaryRedirect)
		default:
			elsewhere++
		}
	}))
	defer server.Close()
	c := graph.NewClient(server.URL+"/v1.0", graph.StaticToken("t"), server.Client())
	err := c.UploadAttachment(context.Background(), mailbox, "draft", graph.Attachment{Name: "a.bin", ContentBytes: make([]byte, graph.DirectAttachmentLimit)})
	var refused *graph.Error
	if !errors.As(err, &refused) || refused.Status != http.StatusTemporaryRedirect || elsewhere != 0 {
		t.Fatalf("%v, %d requests elsewhere", err, elsewhere)
	}
}

// Graph answers an attachment added in one request with its content
// (base64: 2.7 MB for 2 MB): SkyMail does not read it, so a file of 1 to
// 3 MB is added like a small one.
func TestALargeDirectAttachmentsAnswerIsNotRead(t *testing.T) {
	fake := fakegraph.New(mailbox, fakegraph.WithClock(func() time.Time { return t0 }))
	c := fake.Graph()
	ctx := context.Background()
	id, err := c.CreateDraft(ctx, mailbox, newDraft("0a7c3b52-8d4e-4f61-9b2a-7e5d1c3f9a80"))
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("n"), 2<<20)
	if err := c.AddAttachment(ctx, mailbox, id, graph.Attachment{Name: "iki.pdf", ContentType: "application/pdf", ContentBytes: data}); err != nil {
		t.Fatalf("an attachment of 2 MB: %v", err)
	}
	if err := c.SendDraft(ctx, mailbox, id); err != nil {
		t.Fatal(err)
	}
	if msgs := fake.Messages(); len(msgs) != 1 || len(msgs[0].Attachments) != 1 || !bytes.Equal(msgs[0].Attachments[0].ContentBytes, data) {
		t.Fatalf("the sent copy: %d", len(msgs))
	}
}

// A reply, a reply to all and a forward (ticket 16): Graph's draft from the
// alias written out, In-Reply-To and References from Exchange; the draft
// set as SkyMail says, an empty list too; what Graph put on it taken off.
func TestAResponseDraft(t *testing.T) {
	fake := fakegraph.New(mailbox, fakegraph.WithClock(func() time.Time { return t0 }), fakegraph.WithAliases(alias))
	c := fake.Graph()
	ctx := context.Background()
	orig := fake.Deliver(fakegraph.Inbound{
		From:              graph.EmailAddress{Name: "Sponsor", Address: "sponsor@example.com"},
		ReplyTo:           []graph.EmailAddress{{Address: "yanit@example.com"}},
		To:                []graph.EmailAddress{{Address: alias}, {Address: mailbox}},
		Cc:                []graph.EmailAddress{{Address: "cc@example.com"}},
		Subject:           "Teklif",
		HTML:              `<p>Asıl ileti <img src="cid:logo"></p>`,
		InternetMessageID: "<teklif@example.com>",
		Attachments: []graph.Attachment{
			{Name: "logo.png", ContentType: "image/png", IsInline: true, ContentID: "logo", ContentBytes: []byte("png")},
			{Name: "teklif.pdf", ContentType: "application/pdf", ContentBytes: []byte("%PDF teklif")},
		},
	})

	o, err := c.Original(ctx, mailbox, orig)
	if err != nil || *o.Subject != "Teklif" || o.From.EmailAddress.Address != "sponsor@example.com" || len(o.ReplyTo) != 1 ||
		len(o.ToRecipients) != 2 || len(o.CcRecipients) != 1 || o.Body != nil {
		t.Fatalf("the original: %+v %v", o, err)
	}
	if _, err := c.Original(ctx, mailbox, "yok"); !errors.Is(err, graph.ErrGone) {
		t.Fatalf("a message not there: %v", err)
	}
	from := graph.Recipient{EmailAddress: graph.EmailAddress{Name: "Kağan Kıvanç", Address: alias}}
	if _, err := c.CreateResponse(ctx, mailbox, orig, "createAnswer", from); !errors.Is(err, graph.ErrNotAResponse) {
		t.Fatalf("another way: %v", err)
	}

	draftID, err := c.CreateResponse(ctx, mailbox, orig, graph.ReplyAll, from)
	if err != nil || draftID == "" {
		t.Fatalf("the draft: %q %v", draftID, err)
	}
	draft := graph.Message{ID: draftID}
	var asked map[string]map[string]graph.Recipient
	for _, r := range fake.Requests() {
		if r.Method == "POST" && strings.HasSuffix(r.Path, "/createReplyAll") {
			_ = json.Unmarshal(r.Body, &asked)
		}
	}
	if asked["message"]["from"].EmailAddress.Address != alias {
		t.Fatalf("from is written out: %v", asked)
	}
	// The reply's inline image Exchange kept: taken off.
	atts, err := c.Attachments(ctx, mailbox, draft.ID)
	if err != nil || len(atts) != 1 || !atts[0].IsInline {
		t.Fatalf("the reply's attachments: %+v %v", atts, err)
	}
	if err := c.DeleteAttachment(ctx, mailbox, draft.ID, atts[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteAttachment(ctx, mailbox, draft.ID, atts[0].ID); err != nil {
		t.Fatalf("gone already: %v", err)
	}
	const uuid = "2b7e4c1d-5f3a-4e8b-9c6d-0a1b2c3d4e5f"
	if err := c.UpdateDraft(ctx, mailbox, draft.ID, graph.DraftChange{
		ToRecipients: []graph.Recipient{{EmailAddress: graph.EmailAddress{Address: "yanit@example.com"}}},
		Subject:      "RE: Teklif",
		Body:         &graph.ItemBody{ContentType: "html", Content: "<p>Teşekkürler</p>"},
		Importance:   "normal",
		SingleValueExtendedProperties: []graph.ExtendedProperty{
			{ID: graph.SendIDProperty, Value: uuid},
		},
	}); err != nil {
		t.Fatal(err)
	}
	var patch map[string]json.RawMessage
	for _, r := range fake.Requests() {
		if r.Method == "PATCH" {
			_ = json.Unmarshal(r.Body, &patch)
		}
	}
	if string(patch["ccRecipients"]) != "[]" || string(patch["bccRecipients"]) != "[]" || strings.Contains(string(patch["body"]), "\\u003c") {
		t.Fatalf("the change: %q %q %q", patch["ccRecipients"], patch["bccRecipients"], patch["body"])
	}
	// The body alone (ticket 24: a saved draft's quote at its send): the
	// recipients and the subject stay.
	if err := c.SetBody(ctx, mailbox, draft.ID, graph.ItemBody{ContentType: "html", Content: "<p>Teşekkürler</p><hr><div>alıntı</div>"}); err != nil {
		t.Fatal(err)
	}
	patch = nil
	for _, r := range fake.Requests() {
		if r.Method == "PATCH" {
			patch = nil
			_ = json.Unmarshal(r.Body, &patch)
		}
	}
	if len(patch) != 1 || strings.Contains(string(patch["body"]), "\\u003c") {
		t.Fatalf("the body's change: %v", patch)
	}
	if m, _ := fake.Message(draft.ID); m.Body == nil || m.Body.Content != "<p>Teşekkürler</p><hr><div>alıntı</div>" || len(m.ToRecipients) != 1 || *m.Subject != "RE: Teklif" {
		t.Fatalf("the draft: %+v", m)
	}
	if err := c.SendDraft(ctx, mailbox, draft.ID); err != nil {
		t.Fatal(err)
	}
	var sent graph.Message
	for _, m := range fake.Messages() {
		if m.ParentFolderID == fakegraph.FolderID(graph.FolderSentItems) {
			sent = m
		}
	}
	if sent.From == nil || sent.From.EmailAddress.Address != alias || len(sent.CcRecipients) != 0 || len(sent.ToRecipients) != 1 ||
		len(sent.Attachments) != 0 || sent.Property(graph.SendIDProperty) != uuid || sent.Property(graph.InReplyToProperty) != "<teklif@example.com>" ||
		*sent.Subject != "RE: Teklif" {
		t.Fatalf("the sent reply: %+v", sent)
	}

	// A forward carries every attachment; each can be taken off.
	fwd, err := c.CreateResponse(ctx, mailbox, orig, graph.Forward, from)
	if err != nil {
		t.Fatal(err)
	}
	if atts, err := c.Attachments(ctx, mailbox, fwd); err != nil || len(atts) != 2 {
		t.Fatalf("the forward's attachments: %+v %v", atts, err)
	}
	if err := c.DeleteAttachment(ctx, mailbox, orig, "yok"); err == nil {
		t.Fatal("an attachment taken off a message that is not a draft")
	}
}

// A forward's draft with more attachments than one page of the list: every
// page is read (the ones Graph put on it are all taken off).
func TestAnAttachmentListOfManyPages(t *testing.T) {
	fake := fakegraph.New(mailbox, fakegraph.WithClock(func() time.Time { return t0 }), fakegraph.WithAliases(alias))
	fake.PageAttachments(2)
	c := fake.Graph()
	ctx := context.Background()
	var atts []graph.Attachment
	for i := range 5 {
		atts = append(atts, graph.Attachment{Name: fmt.Sprintf("ek%d.pdf", i), ContentType: "application/pdf", ContentBytes: []byte("%PDF")})
	}
	orig := fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: "sponsor@example.com"}, To: []graph.EmailAddress{{Address: alias}},
		Subject: "Ekler", HTML: "<p>x</p>", Attachments: atts})
	got, err := c.Attachments(ctx, mailbox, orig)
	if err != nil || len(got) != 5 || got[4].Name != "ek4.pdf" {
		t.Fatalf("%d attachments: %v", len(got), err)
	}
	pages := 0
	for _, r := range fake.Requests() {
		if r.Method == "GET" && strings.HasSuffix(r.Path, "/attachments") {
			pages++
		}
	}
	if pages != 3 {
		t.Fatalf("%d pages read", pages)
	}
}

// A page whose next link is not Graph's is not followed.
func TestAnAttachmentListsNextLinkOffGraph(t *testing.T) {
	c := graph.NewClient("https://graph.example.invalid/v1.0", graph.StaticToken("t"), &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"value":[{"id":"a","name":"a.pdf"}],"@odata.nextLink":"https://evil.example/steal"}`), nil
	})})
	if _, err := c.Attachments(context.Background(), mailbox, "m"); !errors.Is(err, graph.ErrForeignLink) {
		t.Fatalf("%v", err)
	}
}

// Only the new draft's id is read of createReply's answer, as it comes; an
// answer that breaks off before it is ErrDraftUnread, not a retry.
func TestAResponseDraftsIDIsReadAsItComes(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want string
		err  error
	}{
		"id first, then a body larger than SkyMail reads": {`{"@odata.etag":"W/1","id":"d1","body":{"content":"` + strings.Repeat("a", graph.MaxBody+10), "d1", nil},
		"id after the body":        {`{"body":{"contentType":"html","content":"<p>x</p>"},"toRecipients":[{"emailAddress":{"address":"a@b"}}],"id":"d2"}`, "d2", nil},
		"broken off before the id": {`{"body":{"content":"<p>x`, "", graph.ErrDraftUnread},
		"no id":                    {`{"subject":"x"}`, "", graph.ErrDraftUnread},
		"not JSON":                 {`<html>`, "", graph.ErrDraftUnread},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			c := graph.NewClient("https://graph.example.invalid/v1.0", graph.StaticToken("t"), &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				return jsonResponse(201, tc.body), nil
			})}, graph.WithSleep((&sleeps{}).sleep))
			id, err := c.CreateResponse(context.Background(), mailbox, "m", graph.Reply, graph.Recipient{EmailAddress: graph.EmailAddress{Address: alias}})
			if id != tc.want || !errors.Is(err, tc.err) || calls != 1 {
				t.Fatalf("%q %v, %d calls", id, err, calls)
			}
		})
	}
}
