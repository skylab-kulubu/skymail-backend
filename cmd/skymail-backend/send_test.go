package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/accessgate"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/imageproxy"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
	"github.com/skylab-kulubu/skymail-backend/internal/signature"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// The people of the send tests: Kağan (subYK), Ayşe (subUse) and a DK
// member (subDK) have active addresses Exchange has as aliases; subMember's
// is active here but not (yet) in Exchange.
const (
	dkUye   = "dk.uye@yildizskylab.com"
	yeniUye = "yeni.uye@yildizskylab.com"
	sponsor = "sponsor@example.com"
)

// The limits these tests keep: a person's small, so they are reached; the
// mailbox's large (their own test sets them small).
var testLimits = send.Limits{MessagesPerMinute: 3, RecipientsPerDay: 10, RecipientsPerMessage: 5, BytesPerFiveMinutes: 100 << 20,
	Mailbox: send.MailboxLimits{MessagesPerMinute: 30, RecipientsPerDay: 10000, ExternalRecipientsPerDay: 1000, BytesPerFiveMinutes: 140 << 20}}

type sendFixture struct {
	t        *testing.T
	db       testpostgres.Database
	fake     *fakegraph.Server
	clock    time.Time
	reader   *reader.Reader
	app      *fiber.App
	logs     *bytes.Buffer
	metrics  *send.Metrics
	rMetrics *reader.Metrics
	keys     int
}

func newSendFixture(t *testing.T) *sendFixture {
	t.Helper()
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	f := &sendFixture{t: t, db: db, clock: time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC), logs: &bytes.Buffer{}}
	ctx := context.Background()
	store := addresses.NewStore(db.Pool)
	for address, owner := range map[string]string{kagan: subYK, ayse: subUse, dkUye: subDK, yeniUye: subMember} {
		if _, err := store.AssignMember(ctx, subYK, address, owner, ykMember, f.clock); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmMember(ctx, subYK, address, owner, ykMember, f.clock); err != nil {
			t.Fatal(err)
		}
	}
	now := func() time.Time { return f.clock }
	f.fake = fakegraph.New(addresses.Mailbox, fakegraph.WithClock(now), fakegraph.WithAliases(kagan, ayse, dkUye))
	noWait := graph.WithSleep(func(context.Context, time.Duration) error { return nil })
	f.rMetrics = reader.NewMetrics(reader.ModeOn)
	f.reader = reader.New(reader.NewStore(db.Pool), f.fake.Graph(noWait), addresses.Mailbox, reader.ModeOn,
		reader.WithClock(now), reader.WithMetrics(f.rMetrics))
	f.clock = time.Date(2026, 12, 3, 7, 0, 0, 0, time.UTC)
	f.poll()

	f.metrics = send.NewMetrics()
	service := send.NewService(send.NewStore(db.Pool), f.fake.Graph(noWait), addresses.Mailbox, testLimits, now,
		send.WithMetrics(f.metrics), send.WithLogger(zerolog.New(f.logs)))
	f.app = newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Mail:           handlers.NewMail(mail.NewStore(db.Pool), f.fake.Graph(noWait), addresses.Mailbox, imageproxy.New(), now),
		Send:           handlers.NewSend(service, mail.NewStore(f.db.Pool)),
		SendMetrics:    f.metrics,
		ReaderMetrics:  f.rMetrics,
		Signatures:     handlers.NewSignatures(signature.NewStore(db.Pool), now),
		AccessGate:     accessgate.NewGate(accessgate.ModeEnforce, accessgate.NewStore(db.Pool), zerolog.Nop()),
	})
	return f
}

// hooked is a Graph client of the fake whose requests go through before
// first: an error from it fails the request unsent.
func (f *sendFixture) hooked(before func(*http.Request) error) *graph.Client {
	return graph.NewClient(fakegraph.BaseURL, graph.StaticToken("fake"),
		&http.Client{Transport: hookTransport{base: f.fake.Client().Transport, before: before}},
		graph.WithSleep(func(context.Context, time.Duration) error { return nil }))
}

type hookTransport struct {
	base   http.RoundTripper
	before func(*http.Request) error
}

func (h hookTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := h.before(r); err != nil {
		return nil, err
	}
	return h.base.RoundTrip(r)
}

// with serves the next requests with a service sending through client
// (opts on top), until the returned func puts the fixture's own back.
func (f *sendFixture) with(client *graph.Client, opts ...send.Option) func() {
	now := func() time.Time { return f.clock }
	service := send.NewService(send.NewStore(f.db.Pool), client, addresses.Mailbox, testLimits, now,
		append([]send.Option{send.WithMetrics(f.metrics), send.WithLogger(zerolog.New(f.logs))}, opts...)...)
	own := f.app
	f.app = newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(f.t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Mail:           handlers.NewMail(mail.NewStore(f.db.Pool), client, addresses.Mailbox, imageproxy.New(), now),
		Send:           handlers.NewSend(service, mail.NewStore(f.db.Pool)),
	})
	return func() { f.app = own }
}

// limited serves the next requests with a service keeping limits instead of
// testLimits (the fixture's Graph, metrics and log), until the returned
// func puts the fixture's own back.
func (f *sendFixture) limited(limits send.Limits) func() {
	now := func() time.Time { return f.clock }
	client := f.fake.Graph(graph.WithSleep(func(context.Context, time.Duration) error { return nil }))
	service := send.NewService(send.NewStore(f.db.Pool), client, addresses.Mailbox, limits, now,
		send.WithMetrics(f.metrics), send.WithLogger(zerolog.New(f.logs)))
	own := f.app
	f.app = newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(f.t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Mail:           handlers.NewMail(mail.NewStore(f.db.Pool), client, addresses.Mailbox, imageproxy.New(), now),
		Send:           handlers.NewSend(service, mail.NewStore(f.db.Pool)),
		SendMetrics:    f.metrics,
	})
	return func() { f.app = own }
}

// sendAs is one send of atOnce: m as sub under key.
type sendAs struct {
	sub, key string
	m        map[string]any
}

// atOnce posts the sends all at once (no test helper that stops the test
// runs off its goroutine); a request that got no answer is status 0.
func (f *sendFixture) atOnce(sends ...sendAs) []answer {
	out := make([]answer, len(sends))
	app := f.app
	var wg sync.WaitGroup
	for i, s := range sends {
		token := bearer(f.t, s.sub)
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, _ := json.Marshal(s.m)
			req := httptest.NewRequest("POST", "/v1/me/messages", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", s.key)
			req.Header.Set("Authorization", token)
			resp, err := app.Test(req, fiber.TestConfig{Timeout: 60 * time.Second})
			if err != nil {
				return
			}
			body, _ := io.ReadAll(resp.Body)
			out[i] = answer{status: resp.StatusCode, body: string(body), header: resp.Header}
		}()
	}
	wg.Wait()
	return out
}

// on says r is a POST whose path ends with suffix.
func on(r *http.Request, suffix string) bool {
	return r.Method == "POST" && strings.HasSuffix(r.URL.Path, suffix)
}

func (f *sendFixture) poll() {
	f.t.Helper()
	if err := f.reader.Poll(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

// later moves the clock a day on: every limit's window is empty again.
func (f *sendFixture) later() { f.clock = f.clock.Add(25 * time.Hour) }

// key is a new Idempotency-Key.
func (f *sendFixture) key() string {
	f.keys++
	return fmt.Sprintf("anahtar-%04d", f.keys)
}

type answer struct {
	status int
	body   string
	header http.Header
}

func (a answer) code() string {
	var p struct{ Code string }
	_ = json.Unmarshal([]byte(a.body), &p)
	return p.Code
}

func (a answer) send(t *testing.T) send.Send {
	t.Helper()
	var s send.Send
	if err := json.Unmarshal([]byte(a.body), &s); err != nil {
		t.Fatalf("%v: %s", err, a.body)
	}
	return s
}

func (f *sendFixture) request(method, path, sub string, header map[string]string, body []byte) answer {
	f.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if sub != "" {
		req.Header.Set("Authorization", bearer(f.t, sub))
	}
	resp, err := f.app.Test(req, fiber.TestConfig{Timeout: 60 * time.Second})
	if err != nil {
		f.t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	return answer{status: resp.StatusCode, body: string(raw), header: resp.Header}
}

// msg is a message from from to the addresses.
func msg(from, subject string, to ...string) map[string]any {
	list := []map[string]string{}
	for _, a := range to {
		list = append(list, map[string]string{"address": a})
	}
	return map[string]any{"from": from, "to": list, "subject": subject,
		"body": map[string]string{"content_type": "html", "content": "<p>" + subject + "</p>"}}
}

// post sends m as JSON under key.
func (f *sendFixture) post(sub, key string, m any) answer {
	f.t.Helper()
	raw, _ := json.Marshal(m)
	header := map[string]string{"Content-Type": "application/json"}
	if key != "" {
		header["Idempotency-Key"] = key
	}
	return f.request("POST", "/v1/me/messages", sub, header, raw)
}

type upload struct {
	name, contentType string
	data              []byte
}

// postForm sends m with files as multipart/form-data under key.
func (f *sendFixture) postForm(sub, key string, m any, files ...upload) answer {
	f.t.Helper()
	var buf bytes.Buffer
	contentType := newForm(&buf, m, files...)
	return f.request("POST", "/v1/me/messages", sub, map[string]string{"Content-Type": contentType, "Idempotency-Key": key}, buf.Bytes())
}

// newForm writes m (the message part) and files (attachments parts) as
// multipart/form-data into buf and answers its content type.
func newForm(buf *bytes.Buffer, m any, files ...upload) string {
	w := multipart.NewWriter(buf)
	raw, _ := json.Marshal(m)
	part, _ := w.CreateFormField("message")
	_, _ = part.Write(raw)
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

func (f *sendFixture) want(a answer, status int, code string) {
	f.t.Helper()
	if a.status != status || (code != "" && a.code() != code) {
		f.t.Fatalf("%d %s, want %d %s", a.status, a.body, status, code)
	}
}

// sentCopies are the fake's Sent Items whose subject is subject.
func (f *sendFixture) sentCopies(subject string) []graph.Message {
	var out []graph.Message
	for _, m := range f.fake.Messages() {
		if m.Subject != nil && *m.Subject == subject && m.ParentFolderID == fakegraph.FolderID(graph.FolderSentItems) {
			out = append(out, m)
		}
	}
	return out
}

func (f *sendFixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.db.Pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *sendFixture) requests(method, suffix string) int {
	n := 0
	for _, r := range f.fake.Requests() {
		if r.Method == method && strings.HasSuffix(r.Path, suffix) {
			n++
		}
	}
	return n
}

// noContent: the service's log and the record name no subject, body,
// recipient or file name.
func (f *sendFixture) noContent(words ...string) {
	f.t.Helper()
	var record string
	if err := f.db.Pool.QueryRow(context.Background(),
		`SELECT coalesce(string_agg(row_to_json(s)::text, ' '), '') || coalesce((SELECT string_agg(row_to_json(a)::text, ' ') FROM audit_log a), '') FROM sends s`).Scan(&record); err != nil {
		f.t.Fatal(err)
	}
	for _, w := range words {
		if strings.Contains(f.logs.String(), w) || strings.Contains(record, w) {
			f.t.Fatalf("%q is in the log or the record:\n%s\n%s", w, f.logs.String(), record)
		}
	}
}

func TestSending(t *testing.T) {
	f := newSendFixture(t)
	ctx := context.Background()
	// The fixture's helpers fail the subtest they run in.
	run := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			f.t = t
			fn(t)
		})
	}

	run("from my own address: sent, found by its UUID, confirmed; the copies go where they belong", func(t *testing.T) {
		m := msg(kagan, "Sponsorluk teklifi", ayse, sponsor)
		m["bcc"] = []map[string]string{{"name": "Gizli Kişi", "address": "gizli@example.com"}}
		m["body"] = map[string]string{"content_type": "html", "content": `<p onclick="x()">Merhaba</p><script>alert(1)</script>`}
		a := f.post(subYK, f.key(), m)
		f.want(a, 202, "")
		s := a.send(t)
		if s.State != send.StateSent || s.From != kagan || s.Recipients != 3 || s.Attachments != 0 || s.SentAt == nil {
			t.Fatalf("%+v", s)
		}
		copies := f.sentCopies("Sponsorluk teklifi")
		if len(copies) != 1 {
			t.Fatalf("%d sent copies", len(copies))
		}
		c := copies[0]
		if c.From.EmailAddress.Address != kagan || c.From.EmailAddress.Name != "Test" || c.Property(graph.SendIDProperty) != s.ID.String() {
			t.Fatalf("the sent copy: from %+v, uuid %q", c.From, c.Property(graph.SendIDProperty))
		}
		if strings.Contains(c.Body.Content, "script") || strings.Contains(c.Body.Content, "onclick") || !strings.Contains(c.Body.Content, "Merhaba") {
			t.Fatalf("the body went out as %q", c.Body.Content)
		}
		// The draft SkyMail wrote: from, recipients, subject, body,
		// importance, the UUID; no Reply-To, no Sender, no headers.
		for _, r := range f.fake.Requests() {
			if r.Method != "POST" || !strings.HasSuffix(r.Path, "/messages") {
				continue
			}
			var draft map[string]json.RawMessage
			if err := json.Unmarshal(r.Body, &draft); err != nil {
				t.Fatal(err)
			}
			for k := range draft {
				switch k {
				case "from", "toRecipients", "ccRecipients", "bccRecipients", "subject", "body", "importance", "singleValueExtendedProperties":
				default:
					t.Fatalf("the draft carries %s", k)
				}
			}
		}

		f.clock = f.clock.Add(2 * time.Minute)
		f.poll()
		var got send.Send
		a = f.request("GET", "/v1/me/sends/"+s.ID.String(), subYK, nil, nil)
		f.want(a, 200, "")
		got = a.send(t)
		if got.State != send.StateConfirmed || got.MessageID == nil || got.CheckedAt == nil {
			t.Fatalf("after the reader: %+v", got)
		}
		var view, via string
		if err := f.db.Pool.QueryRow(ctx, `SELECT view, via FROM access WHERE message_id = $1`, *got.MessageID).Scan(&view, &via); err != nil || view != reader.PersonView(subYK) || via != reader.ViaSent {
			t.Fatalf("the sent copy is seen as %s %s %v", view, via, err)
		}
		// Ayşe gets the copy delivered back, by To; it has no UUID.
		if n := f.count(`SELECT count(*) FROM messages m JOIN access a ON a.message_id = m.id
			WHERE m.subject = 'Sponsorluk teklifi' AND m.direction = 'received' AND m.send_id IS NULL AND a.view = $1 AND a.via = 'to'`, reader.PersonView(subUse)); n != 1 {
			t.Fatalf("ayse's copy: %d", n)
		}
		if n := f.count(`SELECT count(*) FROM messages WHERE send_id IS NOT NULL AND direction = 'received'`); n != 0 {
			t.Fatalf("%d received copies carry the UUID", n)
		}
		// In Kağan's Sent, with his Bcc; Ayşe is not shown the Bcc.
		var detail handlers.MessageDetail
		a = f.request("GET", "/v1/me/messages/"+strconv.FormatInt(*got.MessageID, 10), subYK, nil, nil)
		f.want(a, 200, "")
		_ = json.Unmarshal([]byte(a.body), &detail)
		if !detail.Sent || len(detail.Bcc) != 1 {
			t.Fatalf("kagan's sent copy: %s", a.body)
		}
		// Someone else's send is not there.
		f.want(f.request("GET", "/v1/me/sends/"+s.ID.String(), subUse, nil, nil), 404, "mail.send_not_found")
		f.want(f.request("GET", "/v1/me/sends/not-a-uuid", subYK, nil, nil), 404, "mail.send_not_found")
		f.noContent("Sponsorluk", "Merhaba", sponsor, "gizli@example.com", "Gizli Kişi")
	})

	run("attachments: under 3 MB in one request, from 3 MB through an upload session; programs refused", func(t *testing.T) {
		f.later()
		pdf := append([]byte("%PDF-1.7 "), bytes.Repeat([]byte("r"), 1000)...)
		large := bytes.Repeat([]byte("s"), 4<<20)
		a := f.postForm(subUse, f.key(), msg(ayse, "Ekli ileti", sponsor),
			upload{"rapor.pdf", "application/pdf", pdf},
			upload{"sunum\u202efdp.pdf", "application/pdf", large})
		f.want(a, 202, "")
		s := a.send(t)
		if s.Attachments != 2 || s.SizeBytes < int64(len(large)+len(pdf)) {
			t.Fatalf("%+v", s)
		}
		c := f.sentCopies("Ekli ileti")
		if len(c) != 1 || len(c[0].Attachments) != 2 || c[0].Attachments[1].Name != "sunumfdp.pdf" ||
			!bytes.Equal(c[0].Attachments[1].ContentBytes, large) || !bytes.Equal(c[0].Attachments[0].ContentBytes, pdf) {
			t.Fatalf("the sent copy's attachments: %+v", c)
		}
		if f.requests("POST", "/createUploadSession") != 1 || f.requests("POST", "/attachments") != 1 {
			t.Fatalf("%d upload sessions, %d attachments in one request", f.requests("POST", "/createUploadSession"), f.requests("POST", "/attachments"))
		}
		for _, r := range f.fake.Requests() {
			if strings.HasPrefix(r.Path, "/_upload/") && r.HasAuth {
				t.Fatal("the token went to the upload URL")
			}
		}

		sends := f.count(`SELECT count(*) FROM sends`)
		before := len(f.fake.Requests())
		for name, files := range map[string][]upload{
			"exe":                   {{"kurulum.exe", "application/octet-stream", []byte("x")}},
			"a program as a pdf":    {{"rapor.pdf", "application/pdf", []byte("MZ\x90\x00program")}},
			"a script":              {{"betik.vbs", "text/plain", []byte("x")}},
			"double extension, RLO": {{"fatura\u202eexe.pdf.exe", "application/pdf", []byte("x")}},
		} {
			a := f.postForm(subUse, f.key(), msg(ayse, "Zararli", sponsor), files...)
			if a.status != 400 || a.code() != "mail.attachment_blocked" {
				t.Errorf("%s: %d %s", name, a.status, a.body)
			}
		}
		f.want(f.postForm(subUse, f.key(), msg(ayse, "Kocaman", sponsor),
			upload{"a.bin", "application/octet-stream", bytes.Repeat([]byte("a"), 13<<20)},
			upload{"b.bin", "application/octet-stream", bytes.Repeat([]byte("b"), 13<<20)}), 413, "mail.too_large")
		f.want(f.request("POST", "/v1/me/messages", subUse, map[string]string{"Content-Type": "text/plain", "Idempotency-Key": f.key()}, []byte("merhaba")), 415, "mail.unsupported_media_type")
		// A part SkyMail does not know, or no message part.
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		p, _ := w.CreateFormField("headers")
		_, _ = p.Write([]byte("Reply-To: kotu@example.com"))
		_ = w.Close()
		f.want(f.request("POST", "/v1/me/messages", subUse, map[string]string{"Content-Type": w.FormDataContentType(), "Idempotency-Key": f.key()}, buf.Bytes()), 400, "mail.bad_message")
		if f.count(`SELECT count(*) FROM sends`) != sends || len(f.fake.Requests()) != before {
			t.Fatal("a refused message reached the record or Graph")
		}
	})

	run("only from my own active address; the headers are SkyMail's", func(t *testing.T) {
		f.later()
		sends := f.count(`SELECT count(*) FROM sends`)
		before := len(f.fake.Requests())
		for name, c := range map[string]struct {
			sub    string
			m      map[string]any
			status int
			code   string
		}{
			"another person's address": {subYK, msg(ayse, "Sahte", sponsor), 403, "mail.from_not_allowed"},
			"info@ (ticket 18)":        {subYK, msg(addresses.Mailbox, "Sahte", sponsor), 403, "mail.from_not_allowed"},
			"a plus tag":               {subYK, msg("kagan.kivanc+x@yildizskylab.com", "Sahte", sponsor), 403, "mail.from_not_allowed"},
			"a display name":           {subYK, msg("Başkan <"+kagan+">", "Sahte", sponsor), 403, "mail.from_not_allowed"},
			"DK as someone else":       {subDK, msg(kagan, "Sahte", sponsor), 403, "mail.from_not_allowed"},
			"a Reply-To":               {subYK, with(msg(kagan, "Sahte", sponsor), "reply_to", []map[string]string{{"address": "kotu@example.com"}}), 400, "mail.bad_message"},
			"a replyTo":                {subYK, with(msg(kagan, "Sahte", sponsor), "replyTo", []map[string]string{{"address": "kotu@example.com"}}), 400, "mail.bad_message"},
			"a Sender":                 {subYK, with(msg(kagan, "Sahte", sponsor), "sender", ayse), 400, "mail.bad_message"},
			"headers":                  {subYK, with(msg(kagan, "Sahte", sponsor), "headers", map[string]string{"Reply-To": "kotu@example.com"}), 400, "mail.bad_message"},
			"a CRLF in the subject":    {subYK, msg(kagan, "Sahte\r\nBcc: kotu@example.com", sponsor), 400, "mail.bad_subject"},
			"a CRLF in an address":     {subYK, msg(kagan, "Sahte", sponsor+"\r\nBcc: kotu@example.com"), 400, "mail.bad_recipient"},
			"a CRLF in a name": {subYK, with(msg(kagan, "Sahte"), "to", []map[string]string{{"name": "A\r\nBcc: kotu@example.com", "address": sponsor}}),
				400, "mail.bad_recipient"},
			"no recipient": {subYK, msg(kagan, "Sahte"), 400, "mail.no_recipients"},
		} {
			a := f.post(c.sub, f.key(), c.m)
			if a.status != c.status || a.code() != c.code {
				t.Errorf("%s: %d %s", name, a.status, a.body)
			}
		}
		if f.count(`SELECT count(*) FROM sends`) != sends || len(f.fake.Requests()) != before {
			t.Fatal("a refused message reached the record or Graph")
		}
		// DK writes nothing under /v1/people; a DK member with an address
		// sends from it as anyone.
		f.want(f.post(subDK, f.key(), msg(dkUye, "DK kendi adresinden", sponsor)), 202, "")
		raw, _ := json.Marshal(msg(kagan, "DK yolu", sponsor))
		f.want(f.request("POST", "/v1/people/"+subYK+"/messages", subDK, map[string]string{"Content-Type": "application/json", "Idempotency-Key": f.key()}, raw), 403, "")
		f.want(f.post(subNoRole, f.key(), msg(kagan, "Rolsüz", sponsor)), 403, "")
	})

	run("the same request again sends nothing; another message under a key is refused; at once, one send", func(t *testing.T) {
		f.later()
		key := f.key()
		first := f.post(subYK, key, msg(kagan, "Bir kez", sponsor))
		f.want(first, 202, "")
		again := f.post(subYK, key, msg(kagan, "Bir kez", sponsor))
		f.want(again, 202, "")
		if again.header.Get("Idempotent-Replayed") != "true" || again.send(t).ID != first.send(t).ID || len(f.sentCopies("Bir kez")) != 1 {
			t.Fatalf("replayed: %v %s, %d sent", again.header, again.body, len(f.sentCopies("Bir kez")))
		}
		f.want(f.post(subYK, key, msg(kagan, "Başka ileti", sponsor)), 422, "mail.idempotency_key_reused")
		// The same key of another person is theirs.
		f.want(f.post(subUse, key, msg(ayse, "Bir kez", sponsor)), 202, "")
		f.want(f.post(subYK, "", msg(kagan, "Anahtarsız", sponsor)), 400, "mail.idempotency_key_required")
		f.want(f.post(subYK, "iki kelime", msg(kagan, "Anahtarsız", sponsor)), 400, "mail.idempotency_key_required")

		f.later()
		key = f.key()
		var wg sync.WaitGroup
		statuses := make([]int, 6)
		for i := range statuses {
			wg.Add(1)
			go func() {
				defer wg.Done()
				raw, _ := json.Marshal(msg(kagan, "Aynı anda", sponsor))
				req := httptest.NewRequest("POST", "/v1/me/messages", bytes.NewReader(raw))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Idempotency-Key", key)
				req.Header.Set("Authorization", bearer(t, subYK))
				resp, err := f.app.Test(req, fiber.TestConfig{Timeout: 60 * time.Second})
				if err == nil {
					statuses[i] = resp.StatusCode
				}
			}()
		}
		wg.Wait()
		// The minute (3 here) holds the same key too, but not while it is
		// still being sent: how many are held depends on timing.
		for _, s := range statuses {
			switch s {
			case 202, 409, 429:
			default:
				t.Fatalf("statuses %v", statuses)
			}
		}
		if n := len(f.sentCopies("Aynı anda")); n != 1 {
			t.Fatalf("sent %d times", n)
		}
		if n := f.count(`SELECT count(*) FROM sends WHERE idempotency_key = $1`, key); n != 1 {
			t.Fatalf("%d records", n)
		}
	})

	run("limits: recipients a message, messages a minute, recipients a day; 429 in Turkish with Retry-After", func(t *testing.T) {
		f.later()
		six := []string{"a@example.com", "b@example.com", "c@example.com", "d@example.com", "e@example.com", "f@example.com"}
		a := f.post(subYK, f.key(), msg(kagan, "Çok alıcı", six...))
		f.want(a, 400, "mail.too_many_recipients")

		start := f.clock
		for i := range 3 {
			f.clock = start.Add(time.Duration(i) * 10 * time.Second)
			f.want(f.post(subYK, f.key(), msg(kagan, "Dakika "+strconv.Itoa(i), sponsor)), 202, "")
		}
		f.clock = start.Add(30 * time.Second)
		a = f.post(subYK, f.key(), msg(kagan, "Dördüncü", sponsor))
		f.want(a, 429, "mail.rate_limited")
		if a.header.Get("Retry-After") != "30" || !strings.Contains(a.body, "Dakikada en çok 3 ileti gönderebilirsin.") || !strings.Contains(a.body, `"limit":"messages_per_minute"`) {
			t.Fatalf("%v %s", a.header, a.body)
		}
		// Someone else is not held by Kağan's limit.
		f.want(f.post(subUse, f.key(), msg(ayse, "Ayşe", sponsor)), 202, "")

		// The minute over: 3 recipients so far today, 5 more fit, then 3
		// more do not until the first message leaves the 24 hours.
		f.clock = start.Add(81 * time.Second)
		f.want(f.post(subYK, f.key(), msg(kagan, "Beş alıcı", six[:5]...)), 202, "")
		f.clock = start.Add(82 * time.Second)
		a = f.post(subYK, f.key(), msg(kagan, "Üç alıcı", six[:3]...))
		f.want(a, 429, "mail.rate_limited")
		wantWait := int((24*time.Hour - 82*time.Second).Seconds())
		if a.header.Get("Retry-After") != strconv.Itoa(wantWait) || !strings.Contains(a.body, "24 saatte en çok 10 alıcıya gönderebilirsin.") {
			t.Fatalf("%v %s, want Retry-After %d", a.header, a.body, wantWait)
		}
		// Two still fit.
		f.want(f.post(subYK, f.key(), msg(kagan, "İki alıcı", six[:2]...)), 202, "")

		// At once, a fresh minute: one at a time (the others 429 at once),
		// never over the minute.
		f.later()
		var race []sendAs
		for i := range 5 {
			race = append(race, sendAs{subYK, fmt.Sprintf("yaris-%d", i), msg(kagan, "Yarış "+strconv.Itoa(i), sponsor)})
		}
		sent := 0
		for _, a := range f.atOnce(race...) {
			switch {
			case a.status == 202:
				sent++
			case a.status == 429 && a.code() == "mail.rate_limited":
			default:
				t.Fatalf("%d %s", a.status, a.body)
			}
		}
		if sent < 1 || sent > 3 || f.count(`SELECT count(*) FROM sends WHERE idempotency_key LIKE 'yaris-%'`) != sent {
			t.Fatalf("%d sent", sent)
		}
		var m strings.Builder
		_, _ = f.metrics.WriteTo(&m)
		// 2 here before, the race's, and those of the same key at once
		// above.
		var limitedTotal int
		if _, err := fmt.Sscanf(m.String()[strings.Index(m.String(), `{result="rate_limited"} `)+len(`{result="rate_limited"} `):], "%d", &limitedTotal); err != nil || limitedTotal < 2+5-sent {
			t.Fatalf("metrics:\n%s", m.String())
		}
	})

	run("Exchange does not have the address yet: 409 in Turkish, failed, the draft deleted, nothing counted", func(t *testing.T) {
		f.later()
		key := f.key()
		a := f.post(subMember, key, msg(yeniUye, "Yeni adres", sponsor))
		f.want(a, 409, "mail.send_as_denied")
		if !strings.Contains(a.body, "Adresin Exchange'te henüz yok.") {
			t.Fatal(a.body)
		}
		var state, failure string
		var draft *string
		if err := f.db.Pool.QueryRow(ctx, `SELECT state, error, draft_id FROM sends WHERE sender_sub = $1`, subMember).Scan(&state, &failure, &draft); err != nil {
			t.Fatal(err)
		}
		if state != send.StateFailed || failure != "graph: 403 ErrorSendAsDenied" || draft == nil {
			t.Fatalf("%s %s %v", state, failure, draft)
		}
		if _, ok := f.fake.Message(*draft); ok {
			t.Fatal("the draft was left in info@")
		}
		// Graph refused the address: the same request is only answered
		// again, never sent to Graph; and each counts against the minute.
		sendsBefore, draftsBefore := f.requests("POST", "/send"), f.requests("POST", "/messages")
		for range 2 {
			a := f.post(subMember, key, msg(yeniUye, "Yeni adres", sponsor))
			f.want(a, 409, "mail.send_as_denied")
			if a.header.Get("Retry-After") != "" || !strings.Contains(a.body, `"retryable":false`) {
				t.Fatalf("a refusal that does not pass: %v %s", a.header, a.body)
			}
		}
		a = f.post(subMember, key, msg(yeniUye, "Yeni adres", sponsor))
		f.want(a, 429, "mail.rate_limited")
		if f.requests("POST", "/send") != sendsBefore || f.requests("POST", "/messages") != draftsBefore {
			t.Fatal("a refused send went to Graph again")
		}
		if !strings.Contains(f.logs.String(), `"event":"send_as_denied"`) {
			t.Fatalf("log: %s", f.logs.String())
		}
		f.noContent("Yeni adres", sponsor)
		// Released: closed at once.
		if _, err := addresses.NewStore(f.db.Pool).Release(ctx, subYK, yeniUye, f.clock); err != nil {
			t.Fatal(err)
		}
		f.want(f.post(subMember, f.key(), msg(yeniUye, "Bırakılmış", sponsor)), 403, "mail.no_active_address")
	})

	run("Graph's failures: a lost answer to the send is unknown and settled by the reader; others fail and nothing goes", func(t *testing.T) {
		f.later()
		// The send gets no clear answer: unknown, never sent again.
		f.fake.FailNextOn("/send", 1, 504, "", "")
		key := f.key()
		a := f.post(subUse, key, msg(ayse, "Belirsiz", sponsor))
		f.want(a, 202, "")
		s := a.send(t)
		if s.State != send.StateUnknown || s.Error != "graph: 504" {
			t.Fatalf("%+v", s)
		}
		sendsBefore := f.requests("POST", "/send")
		again := f.post(subUse, key, msg(ayse, "Belirsiz", sponsor))
		if again.status != 202 || again.send(t).State != send.StateUnknown || f.requests("POST", "/send") != sendsBefore {
			t.Fatalf("replay: %d %s", again.status, again.body)
		}
		// It went after all (Graph's answer was lost): the reader finds it.
		var draft string
		if err := f.db.Pool.QueryRow(ctx, `SELECT draft_id FROM sends WHERE id = $1`, s.ID).Scan(&draft); err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest("POST", fakegraph.BaseURL+"/users/"+addresses.Mailbox+"/messages/"+draft+"/send", nil)
		req.Header.Set("Authorization", "Bearer fake")
		if resp, err := f.fake.Client().Do(req); err != nil || resp.StatusCode != 202 {
			t.Fatalf("%v %v", resp, err)
		}
		f.clock = f.clock.Add(2 * time.Minute)
		f.poll()
		a = f.request("GET", "/v1/me/sends/"+s.ID.String(), subUse, nil, nil)
		if a.send(t).State != send.StateConfirmed {
			t.Fatalf("settled: %s", a.body)
		}

		// The draft is not taken: failed, one request, nothing sent.
		f.fake.FailNextOn("/messages", 1, 503, "ServiceUnavailable", "")
		posts := f.requests("POST", "/messages")
		a = f.post(subUse, f.key(), msg(ayse, "Taslak olmadı", sponsor))
		f.want(a, 502, "mail.send_failed")
		if f.requests("POST", "/messages") != posts+1 || len(f.sentCopies("Taslak olmadı")) != 0 {
			t.Fatal("the draft was asked for twice, or something went")
		}
		// Throttled: waited for, then sent.
		f.fake.FailNextOn("/messages", 1, 429, "ApplicationThrottled", "1")
		f.want(f.post(subUse, f.key(), msg(ayse, "Yavaşla", sponsor)), 202, "")
		// The upload session fails: failed, the draft deleted.
		f.fake.FailNextOn("/createUploadSession", 1, 500, "", "")
		a = f.postForm(subUse, f.key(), msg(ayse, "Yükleme olmadı", sponsor), upload{"buyuk.pdf", "application/pdf", bytes.Repeat([]byte("p"), 3<<20)})
		f.want(a, 502, "mail.send_failed")
		var draftID string
		if err := f.db.Pool.QueryRow(ctx, `SELECT draft_id FROM sends WHERE state = 'failed' AND sender_sub = $1 AND draft_id IS NOT NULL`, subUse).Scan(&draftID); err != nil {
			t.Fatal(err)
		}
		if _, ok := f.fake.Message(draftID); ok {
			t.Fatal("the draft was left")
		}
		f.noContent("Belirsiz", "Yükleme olmadı", "buyuk.pdf", sponsor)
	})

	run("a passing failure is tried again by the same request, 30 s apart, 3 times at most; a refusal never", func(t *testing.T) {
		f.later()
		t0 := f.clock
		at := func(seconds int) { f.clock = t0.Add(time.Duration(seconds) * time.Second) }
		key := f.key()
		// Graph throttles the draft four times: nothing went out.
		f.fake.FailNextOn("/messages", 4, 429, "ApplicationThrottled", "1")
		a := f.post(subUse, key, msg(ayse, "Yoğun", sponsor))
		f.want(a, 503, "mail.graph_busy")
		if a.header.Get("Retry-After") != "30" || !strings.Contains(a.body, `"retryable":true`) {
			t.Fatalf("%v %s", a.header, a.body)
		}
		var first string
		if err := f.db.Pool.QueryRow(ctx, `SELECT id::text FROM sends WHERE idempotency_key = $1 AND state = 'failed'`, key).Scan(&first); err != nil {
			t.Fatal(err)
		}
		// At once: answered again, Graph not asked.
		drafts := f.requests("POST", "/messages")
		a = f.post(subUse, key, msg(ayse, "Yoğun", sponsor))
		f.want(a, 503, "mail.graph_busy")
		if a.header.Get("Retry-After") != "30" || f.requests("POST", "/messages") != drafts {
			t.Fatalf("too soon: %v, %d drafts", a.header, f.requests("POST", "/messages")-drafts)
		}
		// 30 s on: tried again under the same record.
		at(31)
		a = f.post(subUse, key, msg(ayse, "Yoğun", sponsor))
		f.want(a, 202, "")
		if s := a.send(t); s.ID.String() != first || s.State != send.StateSent || s.Attempts != 2 || s.Error != "" || a.header.Get("Idempotent-Replayed") != "" {
			t.Fatalf("tried again: %s", a.body)
		}
		if len(f.sentCopies("Yoğun")) != 1 || f.count(`SELECT count(*) FROM sends WHERE idempotency_key = $1`, key) != 1 {
			t.Fatal("one record, one message")
		}
		// Sent now: the same request again sends nothing.
		at(62)
		again := f.post(subUse, key, msg(ayse, "Yoğun", sponsor))
		if again.status != 202 || again.header.Get("Idempotent-Replayed") != "true" || len(f.sentCopies("Yoğun")) != 1 {
			t.Fatalf("%d %v", again.status, again.header)
		}

		// A failure that keeps passing stops after three tries.
		key = f.key()
		for i, second := range []int{62, 93, 124} {
			at(second)
			// A POST is not tried again after a 503: one failure per try.
			f.fake.FailNextOn("/messages", 1, 503, "ServiceUnavailable", "")
			a = f.post(subUse, key, msg(ayse, "Hep meşgul", sponsor))
			f.want(a, 502, "mail.send_failed")
			if s := f.count(`SELECT attempts FROM sends WHERE idempotency_key = $1`, key); s != i+1 {
				t.Fatalf("try %d: %d attempts", i+1, s)
			}
		}
		if a.header.Get("Retry-After") != "" || !strings.Contains(a.body, `"retryable":false`) {
			t.Fatalf("the last try: %v %s", a.header, a.body)
		}
		at(155)
		drafts = f.requests("POST", "/messages")
		f.want(f.post(subUse, key, msg(ayse, "Hep meşgul", sponsor)), 502, "mail.send_failed")
		if f.requests("POST", "/messages") != drafts {
			t.Fatal("a fourth try")
		}
		// Another message under the key is still refused.
		f.want(f.post(subUse, key, msg(ayse, "Başka", sponsor)), 422, "mail.idempotency_key_reused")

		// Graph refuses the message itself (a 400): never tried again.
		at(186)
		key = f.key()
		f.fake.FailNextOn("/messages", 1, 400, "ErrorInvalidRecipients", "")
		f.want(f.post(subUse, key, msg(ayse, "Geçersiz", sponsor)), 502, "mail.send_failed")
		at(217)
		drafts = f.requests("POST", "/messages")
		a = f.post(subUse, key, msg(ayse, "Geçersiz", sponsor))
		f.want(a, 502, "mail.send_failed")
		if f.requests("POST", "/messages") != drafts || a.header.Get("Retry-After") != "" {
			t.Fatal("a refused message was tried again")
		}
	})

	run("Graph's time runs out: how the send ended is still recorded, never left sending", func(t *testing.T) {
		f.later()
		// The send hangs until Graph's time is over: unknown, recorded.
		restore := f.with(f.hooked(func(r *http.Request) error {
			if on(r, "/send") {
				<-r.Context().Done()
				return r.Context().Err()
			}
			return nil
		}), send.WithSendTimeout(300*time.Millisecond))
		a := f.post(subUse, f.key(), msg(ayse, "Süre doldu", sponsor))
		restore()
		f.want(a, 202, "")
		s := a.send(t)
		if s.State != send.StateUnknown || s.Error != "timeout" {
			t.Fatalf("%+v", s)
		}
		var state string
		if err := f.db.Pool.QueryRow(ctx, `SELECT state FROM sends WHERE id = $1`, s.ID).Scan(&state); err != nil || state != send.StateUnknown {
			t.Fatalf("recorded %s %v", state, err)
		}
		// The upload hangs: failed, the draft deleted, recorded.
		restore = f.with(f.hooked(func(r *http.Request) error {
			if on(r, "/createUploadSession") {
				<-r.Context().Done()
				return r.Context().Err()
			}
			return nil
		}), send.WithSendTimeout(300*time.Millisecond))
		a = f.postForm(subUse, f.key(), msg(ayse, "Yükleme süresi", sponsor), upload{"buyuk.pdf", "application/pdf", bytes.Repeat([]byte("p"), 3<<20)})
		restore()
		f.want(a, 502, "mail.send_failed")
		var draft string
		if err := f.db.Pool.QueryRow(ctx, `SELECT state || ' ' || error || ' ' || draft_id FROM sends WHERE sender_sub = $1 AND created_at = $2 AND attachments = 1`, subUse, f.clock).Scan(&draft); err != nil {
			t.Fatal(err)
		}
		fields := strings.Fields(draft)
		if fields[0] != send.StateFailed || fields[1] != "timeout" {
			t.Fatalf("recorded %s", draft)
		}
		if _, ok := f.fake.Message(fields[2]); ok {
			t.Fatal("the draft was left")
		}
	})

	run("the address is released while the draft is written: nothing is sent", func(t *testing.T) {
		f.later()
		released := false
		restore := f.with(f.hooked(func(r *http.Request) error {
			if on(r, "/attachments") && !released {
				released = true
				if _, err := addresses.NewStore(f.db.Pool).Release(context.Background(), subYK, dkUye, f.clock); err != nil {
					return err
				}
			}
			return nil
		}))
		sends := f.requests("POST", "/send")
		a := f.postForm(subDK, f.key(), msg(dkUye, "Bırakılırken", sponsor), upload{"not.txt", "text/plain", []byte("not")})
		restore()
		f.want(a, 403, "mail.no_active_address")
		var state, failure, draft string
		if err := f.db.Pool.QueryRow(ctx, `SELECT state, error, draft_id FROM sends WHERE sender_sub = $1 AND state = 'failed'`, subDK).Scan(&state, &failure, &draft); err != nil {
			t.Fatal(err)
		}
		if failure != "address_not_active" || f.requests("POST", "/send") != sends || len(f.sentCopies("Bırakılırken")) != 0 {
			t.Fatalf("%s %s", state, failure)
		}
		if _, ok := f.fake.Message(draft); ok {
			t.Fatal("the draft was left")
		}
		// Back to DK for the tests that follow.
		if _, err := addresses.NewStore(f.db.Pool).AssignMember(ctx, subYK, dkUye, subDK, ykMember, f.clock); err != nil {
			t.Fatal(err)
		}
	})

	run("from_mismatch: the reader's alarm, kept on the record", func(t *testing.T) {
		f.later()
		f.fake.IgnoreFrom(true)
		a := f.post(subDK, f.key(), msg(dkUye, "Yanlış kimden", sponsor))
		f.fake.IgnoreFrom(false)
		f.want(a, 202, "")
		s := a.send(t)
		f.clock = f.clock.Add(2 * time.Minute)
		f.poll()
		var list send.SendPage
		a = f.request("GET", "/v1/me/sends?state=from_mismatch", subDK, nil, nil)
		f.want(a, 200, "")
		_ = json.Unmarshal([]byte(a.body), &list)
		if len(list.Items) != 1 || list.Items[0].ID != s.ID || list.Items[0].State != send.StateFromMismatch || list.Items[0].MessageID == nil {
			t.Fatalf("%s", a.body)
		}
		f.want(f.request("GET", "/v1/me/sends?state=bogus", subDK, nil, nil), 400, "mail.bad_query")
		a = f.request("GET", "/v1/me/sends", subDK, nil, nil)
		_ = json.Unmarshal([]byte(a.body), &list)
		if len(list.Items) != 3 || list.Items[0].ID != s.ID {
			t.Fatalf("newest first: %s", a.body)
		}
		var m strings.Builder
		_, _ = f.rMetrics.WriteTo(&m)
		if !strings.Contains(m.String(), `skymail_reader_send_checks_total{mode="on",result="from_mismatch"} 1`) {
			t.Fatalf("metrics:\n%s", m.String())
		}
		metrics := f.request("GET", "/v1/metrics", "", nil, nil)
		if !strings.Contains(metrics.body, `skymail_send_total{result="sent"}`) || !strings.Contains(metrics.body, "skymail_reader_send_checks_total") {
			t.Fatalf("/v1/metrics:\n%s", metrics.body)
		}
	})

	run("a send cut off while sending is unknown, not sending for ever", func(t *testing.T) {
		f.later()
		const cut = "0b6f2d36-7a1e-4c55-9a51-6c9e0f6c00ff"
		if _, err := f.db.Pool.Exec(ctx, `INSERT INTO sends (id, sender_sub, from_address, state, idempotency_key, request_hash, created_at)
			VALUES ($1, $2, $3, 'sending', 'kesik', '\x00', $4)`, cut, subYK, kagan, f.clock.Add(-20*time.Minute)); err != nil {
			t.Fatal(err)
		}
		f.want(f.post(subYK, f.key(), msg(kagan, "Sonraki", sponsor)), 202, "")
		var state, failure string
		if err := f.db.Pool.QueryRow(ctx, `SELECT state, error FROM sends WHERE id = $1`, cut).Scan(&state, &failure); err != nil || state != send.StateUnknown || failure != "interrupted" {
			t.Fatalf("%s %s %v", state, failure, err)
		}
		// One still in the minute is in progress.
		if _, err := f.db.Pool.Exec(ctx, `INSERT INTO sends (id, sender_sub, from_address, state, idempotency_key, request_hash, created_at)
			VALUES (gen_random_uuid(), $1, $2, 'sending', 'suruyor', $3, $4)`, subYK, kagan, sha(t, f, msg(kagan, "Süren", sponsor)), f.clock); err != nil {
			t.Fatal(err)
		}
		// Answered at once, as often as asked: it takes nothing of the
		// minute (3 here; "Sonraki" took one).
		for range 4 {
			a := f.post(subYK, "suruyor", msg(kagan, "Süren", sponsor))
			f.want(a, 409, "mail.send_in_progress")
			if a.header.Get("Retry-After") == "" {
				t.Fatal("no Retry-After")
			}
		}
		// One at a time, whichever task sends it (the record says so):
		// another message waits (nothing of it is counted: its transaction
		// is rolled back) until the record would be cut off, 11 minutes
		// after its last attempt.
		key := f.key()
		a := f.post(subYK, key, msg(kagan, "Yine de", sponsor))
		f.want(a, 429, "mail.rate_limited")
		if a.header.Get("Retry-After") != "660" || !strings.Contains(a.body, `"limit":"concurrent_sends"`) || !strings.Contains(a.body, "Önceki iletin hâlâ gönderiliyor") {
			t.Fatalf("%v %s", a.header, a.body)
		}
		if _, err := f.db.Pool.Exec(ctx, `UPDATE sends SET created_at = created_at - interval '10 minutes 30.5 seconds' WHERE idempotency_key = 'suruyor'`); err != nil {
			t.Fatal(err)
		}
		a = f.post(subYK, key, msg(kagan, "Yine de", sponsor))
		f.want(a, 429, "mail.rate_limited")
		if a.header.Get("Retry-After") != "30" || !strings.Contains(a.body, `"retry_after":30`) {
			t.Fatalf("a record 10.5 minutes old: %v %s", a.header, a.body)
		}
		if _, err := f.db.Pool.Exec(ctx, `UPDATE sends SET state = 'sent' WHERE idempotency_key = 'suruyor'`); err != nil {
			t.Fatal(err)
		}
		f.want(f.post(subYK, key, msg(kagan, "Yine de", sponsor)), 202, "")
	})

	run("a retry of an old send is not cut off by the sender's next request", func(t *testing.T) {
		f.later()
		// Failed passingly 20 minutes ago (its first try); tried again now.
		old := f.clock.Add(-20 * time.Minute)
		if _, err := f.db.Pool.Exec(ctx, `INSERT INTO sends (id, sender_sub, from_address, state, idempotency_key, request_hash,
				recipients, created_at, last_attempt_at, attempts, retryable, error)
			VALUES (gen_random_uuid(), $1, $2, 'failed', 'eski', $3, 1, $4, $4, 1, true, 'graph: 503 ServiceUnavailable')`,
			subYK, kagan, sha(t, f, msg(kagan, "Eski deneme", sponsor)), old); err != nil {
			t.Fatal(err)
		}
		var during string
		var other error
		nested := false
		restore := f.with(f.hooked(func(r *http.Request) error {
			if on(r, "/send") && !nested {
				nested = true
				// While the retry is being sent, the same person sends
				// another message (through another task: this one would
				// not take it): the sweep of cut-off sends runs, then one
				// at a time holds it.
				_, other = send.NewStore(f.db.Pool).Reserve(context.Background(), subYK, "arada",
					prepared(t, msg(kagan, "Arada", sponsor)), testLimits, f.clock)
				if err := f.db.Pool.QueryRow(context.Background(), `SELECT state FROM sends WHERE idempotency_key = 'eski'`).Scan(&during); err != nil {
					return err
				}
			}
			return nil
		}))
		a := f.post(subYK, "eski", msg(kagan, "Eski deneme", sponsor))
		restore()
		f.want(a, 202, "")
		if s := a.send(t); during != send.StateSending || s.State != send.StateSent || s.Attempts != 2 || !errors.Is(other, send.ErrConcurrent) {
			t.Fatalf("while the other was sent: %s (%v); then %s", during, other, a.body)
		}
		f.want(f.post(subYK, "arada", msg(kagan, "Arada", sponsor)), 202, "")
		if len(f.sentCopies("Eski deneme")) != 1 || len(f.sentCopies("Arada")) != 1 {
			t.Fatal("both go, once each")
		}
	})

	run("one send at a time per person: another waits (429), the same one is in progress (409); others are not held", func(t *testing.T) {
		f.later()
		firstKey := f.key()
		var other, same, ayses answer
		nested := false
		restore := f.with(f.hooked(func(r *http.Request) error {
			if on(r, "/send") && !nested {
				nested = true
				// Kağan's first send is with Graph.
				other = f.post(subYK, f.key(), msg(kagan, "İkinci", sponsor))
				same = f.post(subYK, firstKey, msg(kagan, "Birinci", sponsor))
				ayses = f.post(subUse, f.key(), msg(ayse, "Ayşe de", sponsor))
			}
			return nil
		}))
		first := f.post(subYK, firstKey, msg(kagan, "Birinci", sponsor))
		restore()
		f.want(first, 202, "")
		if other.status != 429 || other.code() != "mail.rate_limited" || other.header.Get("Retry-After") != "5" ||
			!strings.Contains(other.body, `"limit":"concurrent_sends"`) || !strings.Contains(other.body, "Önceki iletin hâlâ gönderiliyor; o gidince yenisini gönder.") {
			t.Fatalf("another message meanwhile: %d %v %s", other.status, other.header, other.body)
		}
		if same.status != 409 || same.code() != "mail.send_in_progress" || !strings.Contains(same.body, first.send(t).ID.String()) {
			t.Fatalf("the same one meanwhile: %d %s", same.status, same.body)
		}
		if ayses.status != 202 {
			t.Fatalf("someone else meanwhile: %d %s", ayses.status, ayses.body)
		}
		if len(f.sentCopies("İkinci")) != 0 || len(f.sentCopies("Birinci")) != 1 || f.count(`SELECT count(*) FROM sends WHERE sender_sub = $1 AND created_at = $2`, subYK, f.clock) != 1 {
			t.Fatal("the one held was recorded or sent")
		}
		// It went: the next one goes.
		f.want(f.post(subYK, f.key(), msg(kagan, "İkinci", sponsor)), 202, "")
	})

	run("the mailbox's limits: everyone's sends together, 429 in Turkish with Retry-After, never over at once", func(t *testing.T) {
		box := send.Limits{MessagesPerMinute: 3, RecipientsPerDay: 10, RecipientsPerMessage: 5, BytesPerFiveMinutes: 6 << 20,
			Mailbox: send.MailboxLimits{MessagesPerMinute: 4, RecipientsPerDay: 12, ExternalRecipientsPerDay: 6, BytesPerFiveMinutes: 8 << 20}}
		restore := f.limited(box)
		defer restore()
		mailboxLimited := func(a answer, limit string, max int, retryAfter int, text string) {
			t.Helper()
			f.want(a, 429, "mail.mailbox_rate_limited")
			if a.header.Get("Retry-After") != strconv.Itoa(retryAfter) || !strings.Contains(a.body, `"limit":"`+limit+`"`) ||
				!strings.Contains(a.body, fmt.Sprintf(`"max":%d`, max)) || !strings.Contains(a.body, "Kulüp kutusunun gönderim sınırı doldu: "+text) {
				t.Fatalf("%v %s, want %s Retry-After %d", a.header, a.body, limit, retryAfter)
			}
		}

		// Messages a minute: two people reach it together; neither has
		// reached their own.
		f.later()
		t0 := f.clock
		at := func(d time.Duration) { f.clock = t0.Add(d) }
		for i, who := range []struct{ sub, from string }{{subYK, kagan}, {subYK, kagan}, {subUse, ayse}, {subUse, ayse}} {
			at(time.Duration(i) * 5 * time.Second)
			f.want(f.post(who.sub, f.key(), msg(who.from, "Kutu dakika "+strconv.Itoa(i), sponsor)), 202, "")
		}
		at(20 * time.Second)
		mailboxLimited(f.post(subDK, f.key(), msg(dkUye, "Kutu dolu", sponsor)), "messages_per_minute", 4, 40, "kutudan dakikada en çok 4 ileti gidebilir.")
		at(25 * time.Second)
		mailboxLimited(f.post(subYK, f.key(), msg(kagan, "Kutu dolu", sponsor)), "messages_per_minute", 4, 35, "kutudan dakikada en çok 4 ileti gidebilir.")
		at(61 * time.Second)
		f.want(f.post(subDK, f.key(), msg(dkUye, "Kutu boşaldı", sponsor)), 202, "")
		if len(f.sentCopies("Kutu dolu")) != 0 || f.count(`SELECT count(*) FROM sends WHERE created_at BETWEEN $1 AND $2`, t0, f.clock) != 5 {
			t.Fatal("a held send was recorded or sent")
		}
		// The warning came once, as the minute got to 80 % (the 4th of 4);
		// the metrics say how near each limit is.
		if n := strings.Count(f.logs.String(), `"event":"send_mailbox_near_limit","limit":"messages_per_minute"`); n != 1 ||
			!strings.Contains(f.logs.String(), `"event":"send_mailbox_limited","limit":"messages_per_minute"`) {
			t.Fatalf("%d warnings:\n%s", n, f.logs.String())
		}
		metrics := f.request("GET", "/v1/metrics", "", nil, nil).body
		for _, line := range []string{
			`skymail_send_mailbox_limited_total{limit="messages_per_minute"} 2`,
			`skymail_send_mailbox_near_limit_total{limit="messages_per_minute"} 1`,
			// 5 s, 10 s, 15 s and 61 s are in the minute at 61 s.
			`skymail_send_mailbox_used{limit="messages_per_minute"} 4`,
			`skymail_send_mailbox_limit{limit="messages_per_minute"} 4`,
			`skymail_send_mailbox_usage_ratio{limit="messages_per_minute"} 1`,
			`skymail_send_mailbox_limit{limit="bytes_per_5_minutes"} 8388608`,
			`skymail_send_mailbox_limit{limit="recipients_per_day"} 12`,
			`skymail_send_mailbox_used{limit="recipients_per_day"} 5`,
			`skymail_send_mailbox_limit{limit="external_recipients_per_day"} 6`,
			`skymail_send_mailbox_used{limit="external_recipients_per_day"} 5`,
			`skymail_send_total{result="mailbox_rate_limited"} 2`,
		} {
			if !strings.Contains(metrics, line+"\n") {
				t.Fatalf("no %s in\n%s", line, metrics)
			}
		}

		// External recipients of 24 hours: the mailbox's own addresses
		// (info@, the club addresses) are not outside the tenant.
		f.later()
		t0 = f.clock
		m := msg(kagan, "Dış 1", ayse, sponsor)
		m["bcc"] = []map[string]string{{"address": "c@example.com"}}
		f.want(f.post(subYK, f.key(), m), 202, "")
		at(time.Minute)
		f.want(f.post(subUse, f.key(), msg(ayse, "Dış 2", kagan, "a@example.com", "b@example.com", "d@example.com")), 202, "")
		at(2 * time.Minute)
		mailboxLimited(f.post(subDK, f.key(), msg(dkUye, "Dış 3", "e@example.com", "f@example.com")),
			"external_recipients_per_day", 6, int((24*time.Hour - 2*time.Minute).Seconds()), "kutudan 24 saatte en çok 6 dış alıcıya gönderilebilir.")
		f.want(f.post(subDK, f.key(), msg(dkUye, "İçeride", kagan, ayse, addresses.Mailbox)), 202, "")
		at(3 * time.Minute)
		f.want(f.post(subDK, f.key(), msg(dkUye, "Dış 4", "e@example.com")), 202, "")
		at(4 * time.Minute)
		mailboxLimited(f.post(subDK, f.key(), msg(dkUye, "Dış 5", "f@example.com")),
			"external_recipients_per_day", 6, int((24*time.Hour - 4*time.Minute).Seconds()), "kutudan 24 saatte en çok 6 dış alıcıya gönderilebilir.")
		if n := f.count(`SELECT coalesce(sum(external_recipients), 0) FROM sends WHERE created_at >= $1`, t0); n != 6 {
			t.Fatalf("%d external recipients", n)
		}

		// Recipients of 24 hours, the club's own addresses too (Exchange's
		// recipient rate limit of a mailbox): nobody outside here.
		f.later()
		t0 = f.clock
		club := func(n int) []string {
			out := []string{}
			for i := range n {
				out = append(out, fmt.Sprintf("uye%d@yildizskylab.com", i))
			}
			return out
		}
		f.want(f.post(subYK, f.key(), msg(kagan, "Gün 1", club(5)...)), 202, "")
		at(time.Minute)
		f.want(f.post(subUse, f.key(), msg(ayse, "Gün 2", club(5)...)), 202, "")
		at(2 * time.Minute)
		mailboxLimited(f.post(subDK, f.key(), msg(dkUye, "Gün 3", club(3)...)),
			"recipients_per_day", 12, int((24*time.Hour - 2*time.Minute).Seconds()), "kutudan 24 saatte en çok 12 alıcıya gönderilebilir.")
		f.want(f.post(subDK, f.key(), msg(dkUye, "Gün 4", club(2)...)), 202, "")
		if len(f.sentCopies("Gün 3")) != 0 || f.count(`SELECT coalesce(sum(recipients), 0) FROM sends WHERE created_at >= $1`, t0) != 12 {
			t.Fatal("over the mailbox's day")
		}

		// Bytes of 5 minutes: a person's share first, then the mailbox's.
		f.later()
		t0 = f.clock
		file := func(size int) upload { return upload{"ek.pdf", "application/pdf", bytes.Repeat([]byte("p"), size)} }
		const big = 3584 << 10 // 3.5 MB
		f.want(f.postForm(subYK, f.key(), msg(kagan, "Bayt 1", sponsor), file(big)), 202, "")
		at(61 * time.Second)
		a := f.postForm(subYK, f.key(), msg(kagan, "Bayt 2", sponsor), file(big))
		f.want(a, 429, "mail.rate_limited")
		if a.header.Get("Retry-After") != "239" || !strings.Contains(a.body, `"limit":"bytes_per_5_minutes"`) || !strings.Contains(a.body, "5 dakikada en çok 6 MB gönderebilirsin.") {
			t.Fatalf("%v %s", a.header, a.body)
		}
		at(62 * time.Second)
		f.want(f.postForm(subUse, f.key(), msg(ayse, "Bayt 3", sponsor), file(big)), 202, "")
		at(63 * time.Second)
		// 0.75 MB under 3 MB goes in base64: 1 MB, over the mailbox's 8 MB
		// with the 7 MB of the two before (as it came, 7.75 MB, it would
		// fit). Graph counts what it is sent.
		mailboxLimited(f.postForm(subDK, f.key(), msg(dkUye, "Bayt 4", sponsor), file(768<<10)),
			"bytes_per_5_minutes", 8, 237, "kutuya 5 dakikada en çok 8 MB yüklenebilir.")
		at(5*time.Minute + time.Second)
		// In one request (Graph answers it with its content).
		f.want(f.postForm(subDK, f.key(), msg(dkUye, "Bayt 4", sponsor), file(768<<10)), 202, "")
		if len(f.sentCopies("Bayt 2")) != 0 || len(f.sentCopies("Bayt 4")) != 1 {
			t.Fatal("a held send went")
		}
		// The tries count what went to Graph, the record the size as it
		// came: the 3.5 MB as they are (an upload session), the 0.75 MB as
		// 1 MB of base64.
		more := func(sub string, at time.Time) int {
			return f.count(`SELECT a.bytes - s.size_bytes FROM send_attempts a
				JOIN sends s ON s.sender_sub = a.sender_sub AND s.last_attempt_at = a.at WHERE a.sender_sub = $1 AND a.at = $2`, sub, at)
		}
		if ayses, dks := more(subUse, t0.Add(62*time.Second)), more(subDK, f.clock); ayses != 0 || dks != 1<<20-768<<10 {
			t.Fatalf("over the size as it came: %d, %d bytes", ayses, dks)
		}

		// At once: never over the mailbox's minute (2 here).
		f.later()
		restore()
		restore = f.limited(send.Limits{MessagesPerMinute: 3, RecipientsPerDay: 10, RecipientsPerMessage: 5, BytesPerFiveMinutes: 6 << 20,
			Mailbox: send.MailboxLimits{MessagesPerMinute: 2, RecipientsPerDay: 12, ExternalRecipientsPerDay: 6, BytesPerFiveMinutes: 8 << 20}})
		sent, held := 0, 0
		for _, a := range f.atOnce(
			sendAs{subYK, f.key(), msg(kagan, "Aynı anda kutu", sponsor)},
			sendAs{subUse, f.key(), msg(ayse, "Aynı anda kutu", sponsor)},
			sendAs{subDK, f.key(), msg(dkUye, "Aynı anda kutu", sponsor)},
		) {
			switch {
			case a.status == 202:
				sent++
			case a.status == 429 && a.code() == "mail.mailbox_rate_limited":
				held++
			default:
				t.Fatalf("%d %s", a.status, a.body)
			}
		}
		if sent != 2 || held != 1 || len(f.sentCopies("Aynı anda kutu")) != 2 {
			t.Fatalf("%d sent, %d held", sent, held)
		}
		f.noContent("Kutu dolu", "Bayt", sponsor, "e@example.com", "ek.pdf")
	})
}

// with is m with key set to v.
func with(m map[string]any, key string, v any) map[string]any {
	m[key] = v
	return m
}

// sha is the request hash SkyMail keeps for m from Kağan.
func sha(t *testing.T, f *sendFixture, m map[string]any) []byte {
	t.Helper()
	return prepared(t, m).Hash
}

// prepared is m from Kağan, ready to send.
func prepared(t *testing.T, m map[string]any) send.Prepared {
	t.Helper()
	raw, _ := json.Marshal(m)
	var message send.Message
	if err := json.Unmarshal(raw, &message); err != nil {
		t.Fatal(err)
	}
	p, err := send.Prepare(message, nil, kagan, testLimits)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
