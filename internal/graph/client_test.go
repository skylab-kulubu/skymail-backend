package graph_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
)

const mailbox = "info@yildizskylab.com"

var t0 = time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)

// sleeps records the waits instead of waiting.
type sleeps struct{ waits []time.Duration }

func (s *sleeps) sleep(_ context.Context, d time.Duration) error {
	s.waits = append(s.waits, d)
	return nil
}

func readAll(t *testing.T, c *graph.Client, since time.Time) []graph.Message {
	t.Helper()
	var out []graph.Message
	link := c.MessagesSince(mailbox, since)
	for {
		page, err := c.Messages(context.Background(), link)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, page.Messages...)
		if page.Next == "" {
			return out
		}
		link = page.Next
	}
}

func TestMessagesSinceReadsTheWholeMailboxOldestFirstInPages(t *testing.T) {
	fake := fakegraph.New(mailbox)
	for i := range 2*graph.PageSize + 7 {
		fake.Deliver(fakegraph.Inbound{
			From:       graph.EmailAddress{Address: "sponsor@example.com"},
			To:         []graph.EmailAddress{{Address: mailbox}},
			Subject:    fmt.Sprintf("m%03d", i),
			ReceivedAt: t0.Add(time.Duration(i) * time.Minute),
			// Every folder is read: some land in Junk.
			Folder: []string{graph.FolderInbox, graph.FolderJunk, graph.FolderArchive}[i%3],
		})
	}
	c := fake.Graph()
	got := readAll(t, c, t0.Add(5*time.Minute))
	if len(got) != 2*graph.PageSize+2 {
		t.Fatalf("read %d messages", len(got))
	}
	for i, m := range got {
		if *m.Subject != fmt.Sprintf("m%03d", i+5) {
			t.Fatalf("message %d is %q: not oldest first", i, *m.Subject)
		}
		if m.Header(graph.HeaderInReplyTo) != "" || len(m.InternetMessageHeaders) == 0 {
			t.Fatalf("headers were not asked for: %+v", m.InternetMessageHeaders)
		}
		if m.Body != nil {
			t.Fatal("the list carries the bodies; they are read one by one")
		}
	}
	reqs := fake.Requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests for 3 pages", len(reqs))
	}
	for _, r := range reqs {
		if !slices.Contains(r.Prefer, `IdType="ImmutableId"`) || !r.HasAuth {
			t.Fatalf("request without immutable ids or a token: %+v", r)
		}
		if f := r.Query.Get("$filter"); !strings.HasPrefix(f, "receivedDateTime ge ") || r.Query.Get("$orderby") != "receivedDateTime asc" {
			t.Fatalf("query: %v", r.Query)
		}
		if strings.Contains(r.Path, "mailFolders") || r.Query.Get("$search") != "" || strings.Contains(r.Path, "delta") {
			t.Fatalf("a folder, delta or search query: %s", r.Path)
		}
	}
}

func TestBodyTextAndFolders(t *testing.T) {
	fake := fakegraph.New(mailbox)
	id := fake.Deliver(fakegraph.Inbound{
		From: graph.EmailAddress{Address: "sponsor@example.com"}, To: []graph.EmailAddress{{Address: mailbox}},
		HTML: `<html><head><style>p{}</style></head><body><p>Merhaba&nbsp;<b>YK</b></p><script>alert(1)</script><div>ikinci</div></body></html>`,
	})
	c := fake.Graph()
	text, err := c.BodyText(context.Background(), mailbox, id)
	if err != nil || text != "Merhaba YK\nikinci" {
		t.Fatalf("%q %v", text, err)
	}
	last := fake.Requests()[len(fake.Requests())-1]
	if !slices.Contains(last.Prefer, `outlook.body-content-type="text"`) {
		t.Fatalf("prefer: %v", last.Prefer)
	}
	if _, err := c.BodyText(context.Background(), mailbox, "fake-item-999999"); !errors.Is(err, graph.ErrGone) {
		t.Fatalf("a missing item: %v", err)
	}
	junk, err := c.FolderID(context.Background(), mailbox, graph.FolderJunk)
	if err != nil || junk != fakegraph.FolderID(graph.FolderJunk) {
		t.Fatalf("%q %v", junk, err)
	}
	// The application's scope holds info@ alone.
	if _, err := c.FolderID(context.Background(), "baska@yildizskylab.com", graph.FolderJunk); err == nil {
		t.Fatal("another mailbox answered")
	}
}

func TestRetries(t *testing.T) {
	ctx := context.Background()
	newClient := func(fake *fakegraph.Server) (*graph.Client, *sleeps) {
		s := &sleeps{}
		return fake.Graph(graph.WithSleep(s.sleep)), s
	}

	t.Run("429 waits Retry-After", func(t *testing.T) {
		fake := fakegraph.New(mailbox)
		c, s := newClient(fake)
		fake.FailNext(2, http.StatusTooManyRequests, "ApplicationThrottled", "7")
		if _, err := c.FolderID(ctx, mailbox, graph.FolderJunk); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(s.waits, []time.Duration{7 * time.Second, 7 * time.Second}) {
			t.Fatalf("waits %v", s.waits)
		}
	})
	t.Run("503 without Retry-After backs off, then gives up", func(t *testing.T) {
		fake := fakegraph.New(mailbox)
		c, s := newClient(fake)
		fake.FailNext(10, http.StatusServiceUnavailable, "ServiceUnavailable", "")
		_, err := c.FolderID(ctx, mailbox, graph.FolderJunk)
		var refused *graph.Error
		if !errors.As(err, &refused) || refused.Status != 503 || refused.Code != "ServiceUnavailable" {
			t.Fatalf("err %v", err)
		}
		if !slices.Equal(s.waits, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}) || len(fake.Requests()) != 4 {
			t.Fatalf("waits %v, %d requests", s.waits, len(fake.Requests()))
		}
	})
	t.Run("a Retry-After too long goes back to the next poll", func(t *testing.T) {
		fake := fakegraph.New(mailbox)
		c, s := newClient(fake)
		fake.FailNext(1, http.StatusTooManyRequests, "ApplicationThrottled", "600")
		if _, err := c.FolderID(ctx, mailbox, graph.FolderJunk); err == nil || len(s.waits) != 0 {
			t.Fatalf("err %v, waits %v", err, s.waits)
		}
	})
	t.Run("400 is not retried", func(t *testing.T) {
		fake := fakegraph.New(mailbox)
		c, s := newClient(fake)
		fake.FailNext(1, http.StatusBadRequest, "BadRequest", "")
		if _, err := c.FolderID(ctx, mailbox, graph.FolderJunk); err == nil || len(s.waits) != 0 || len(fake.Requests()) != 1 {
			t.Fatalf("err %v, waits %v", err, s.waits)
		}
	})
	t.Run("401 gets a new token once", func(t *testing.T) {
		fake := fakegraph.New(mailbox)
		tokens := &countingTokens{}
		c := graph.NewClient(fakegraph.BaseURL, tokens, fake.Client(), graph.WithSleep((&sleeps{}).sleep))
		fake.FailNext(1, http.StatusUnauthorized, "InvalidAuthenticationToken", "")
		if _, err := c.FolderID(ctx, mailbox, graph.FolderJunk); err != nil {
			t.Fatal(err)
		}
		fake.FailNext(2, http.StatusUnauthorized, "InvalidAuthenticationToken", "")
		if _, err := c.FolderID(ctx, mailbox, graph.FolderJunk); err == nil {
			t.Fatal("a second 401 was retried")
		}
		if tokens.invalidated != 2 {
			t.Fatalf("invalidated %d", tokens.invalidated)
		}
	})
	t.Run("a connection that fails is retried", func(t *testing.T) {
		fails := 2
		c := graph.NewClient("https://graph.example.invalid/v1.0", graph.StaticToken("t"), &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if fails > 0 {
				fails--
				return nil, errors.New("connection reset to 203.0.113.9")
			}
			return jsonResponse(200, `{"id":"j"}`), nil
		})}, graph.WithSleep((&sleeps{}).sleep))
		if id, err := c.FolderID(ctx, mailbox, graph.FolderJunk); err != nil || id != "j" {
			t.Fatalf("%q %v", id, err)
		}
	})
}

type countingTokens struct{ invalidated int }

func (c *countingTokens) Token(context.Context) (string, error) {
	return fmt.Sprintf("token-%d", c.invalidated), nil
}
func (c *countingTokens) Invalidate(string) { c.invalidated++ }

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(status int, body string) *http.Response {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	rec.WriteHeader(status)
	_, _ = io.WriteString(rec, body)
	return rec.Result()
}

func TestErrorsNameNoAddressAndLinksStayOnGraph(t *testing.T) {
	ctx := context.Background()
	c := graph.NewClient("https://graph.example.invalid/v1.0", graph.StaticToken("t"), &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Path, "/mailFolders/"):
			return jsonResponse(403, `{"error":{"code":"ErrorSendAsDenied","message":"kagan.kivanc@yildizskylab.com may not"}}`), nil
		case strings.Contains(r.URL.Path, "/messages/html"):
			return jsonResponse(200, `{"body":{"contentType":"html","content":"<p>a</p><p>b &amp; c</p>"}}`), nil
		case strings.Contains(r.URL.Path, "/messages/big"):
			rec := httptest.NewRecorder()
			rec.WriteHeader(200)
			_, _ = rec.Body.Write(make([]byte, graph.MaxBody+1))
			return rec.Result(), nil
		default:
			return jsonResponse(200, `{"value":[],"@odata.nextLink":"https://evil.example/steal"}`), nil
		}
	})}, graph.WithSleep((&sleeps{}).sleep))

	_, err := c.FolderID(ctx, mailbox, graph.FolderJunk)
	if err == nil || strings.Contains(err.Error(), "@") || err.Error() != "graph: 403 ErrorSendAsDenied" {
		t.Fatalf("err %q", err)
	}
	if _, err := c.Messages(ctx, c.MessagesSince(mailbox, t0)); !errors.Is(err, graph.ErrForeignLink) {
		t.Fatalf("a next link off Graph: %v", err)
	}
	if _, err := c.Messages(ctx, "https://evil.example/v1.0/users"); !errors.Is(err, graph.ErrForeignLink) {
		t.Fatalf("a first link off Graph: %v", err)
	}
	if text, err := c.BodyText(ctx, mailbox, "html"); err != nil || text != "a\nb & c" {
		t.Fatalf("html fallback: %q %v", text, err)
	}
	if _, err := c.BodyText(ctx, mailbox, "big"); !errors.Is(err, graph.ErrTooLarge) {
		t.Fatalf("a body past MaxBody: %v", err)
	}
}

func TestMessageIDsAndText(t *testing.T) {
	if got := graph.MessageIDs(" <a@x> <b@y>\r\n\t<a@x> "); !slices.Equal(got, []string{"<a@x>", "<b@y>"}) {
		t.Fatalf("%q", got)
	}
	if got := graph.MessageIDs("bare@id"); !slices.Equal(got, []string{"bare@id"}) {
		t.Fatalf("%q", got)
	}
	if got := graph.MessageIDs("not an id"); got != nil {
		t.Fatalf("%q", got)
	}
	if got := graph.Truncate("çok\x00uzun", 4); got != "çok" {
		t.Fatalf("%q", got)
	}
	if got := graph.Truncate("çok", 1); got != "" {
		t.Fatalf("%q", got)
	}
	if got := graph.Truncate("ab", 10); got != "ab" {
		t.Fatalf("%q", got)
	}
	if !graph.SameProperty("String {8A3C5F2E-4B71-4D9A-B6E0-91F2C7D3A845} Name SkyMailSendId", graph.SendIDProperty) {
		t.Fatal("a GUID's case matters")
	}
}

func TestBodiesAndAttachmentsForReading(t *testing.T) {
	fake := fakegraph.New(mailbox)
	png := []byte("\x89PNG\r\n\x1a\nlogo")
	id := fake.Deliver(fakegraph.Inbound{
		From:    graph.EmailAddress{Address: "sponsor@example.com"},
		To:      []graph.EmailAddress{{Address: "kagan.kivanc@yildizskylab.com"}},
		Subject: "Ekli",
		HTML:    `<p>Merhaba <img src="cid:logo@x"></p>`,
		Attachments: []graph.Attachment{
			{Name: "logo.png", ContentType: "image/png", IsInline: true, ContentID: "<logo@x>", ContentBytes: png},
			{Name: "rapor.pdf", ContentType: "application/pdf", ContentBytes: []byte("%PDF-1.7 rapor")},
		},
	})
	c := fake.Graph()
	ctx := context.Background()
	body, err := c.MessageBody(ctx, mailbox, id)
	if err != nil || body.ContentType != "html" || body.Content != `<p>Merhaba <img src="cid:logo@x"></p>` {
		t.Fatalf("body %+v %v", body, err)
	}
	list, err := c.Attachments(ctx, mailbox, id)
	if err != nil || len(list) != 2 || list[0].Name != "logo.png" || !list[0].IsInline || list[1].Size != int64(len("%PDF-1.7 rapor")) {
		t.Fatalf("attachments %+v %v", list, err)
	}
	for _, a := range list {
		if a.ContentBytes != nil {
			t.Fatal("the list carries content")
		}
	}
	reqs := fake.Requests()
	if q := reqs[len(reqs)-1].Query.Get("$select"); q != "id,name,contentType,size,isInline" {
		t.Fatalf("the list selects %q", q)
	}
	one, err := c.Attachment(ctx, mailbox, id, list[0].ID, 1<<20)
	if err != nil || one.ContentID != "<logo@x>" || string(one.ContentBytes) != string(png) {
		t.Fatalf("attachment %+v %v", one, err)
	}
	if _, err := c.Attachment(ctx, mailbox, id, list[1].ID, 4); !errors.Is(err, graph.ErrTooLarge) {
		t.Fatalf("over the limit: %v", err)
	}
	r, err := c.OpenAttachment(ctx, mailbox, id, list[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil || string(raw) != "%PDF-1.7 rapor" {
		t.Fatalf("content %q %v", raw, err)
	}
	if _, err := c.OpenAttachment(ctx, mailbox, id, "fake-attachment-999999"); !errors.Is(err, graph.ErrGone) {
		t.Fatalf("a missing attachment: %v", err)
	}
	if _, err := c.MessageBody(ctx, mailbox, "fake-item-999999"); !errors.Is(err, graph.ErrGone) {
		t.Fatalf("a missing message: %v", err)
	}
	// A throttled stream is tried again, as every read.
	s := &sleeps{}
	fake.FailNext(1, http.StatusTooManyRequests, "TooManyRequests", "3")
	r, err = fake.Graph(graph.WithSleep(s.sleep)).OpenAttachment(ctx, mailbox, id, list[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = io.ReadAll(r)
	_ = r.Close()
	if string(raw) != string(png) || len(s.waits) != 1 || s.waits[0] != 3*time.Second {
		t.Fatalf("after a throttle %q %v", raw, s.waits)
	}
}
