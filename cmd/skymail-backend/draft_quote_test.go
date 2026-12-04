package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
)

// A reply's or a forward's draft keeps the text alone; the original is
// quoted below it in info@ just before it is sent (ticket 24), a person's
// draft and the team's.
func TestDraftQuoteAtSend(t *testing.T) {
	f := newTeamFixture(t)
	ctx := context.Background()
	run := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			f.t = t
			fn(t)
		})
	}
	// quotes counts the quotes in a body: SkyMail's header line of each.
	quotes := func(body string) int { return strings.Count(body, "Konu:") }
	graphIDOf := func(table string, id int64) string {
		f.t.Helper()
		var g string
		if err := f.db.Pool.QueryRow(ctx, `SELECT graph_id FROM `+table+` WHERE id = $1`, id).Scan(&g); err != nil {
			f.t.Fatal(err)
		}
		return g
	}
	// original is a message to Kağan from outside, in his view.
	original := func(subject string) int64 {
		f.t.Helper()
		return f.deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: sponsor}, To: []graph.EmailAddress{{Address: kagan}},
			Subject: subject, HTML: "<p>Asıl: " + subject + "</p><script>x()</script>"})
	}
	reply := func(base, sub string, id int64, extra map[string]any) send.DraftDetail {
		f.t.Helper()
		answers := map[string]any{"message_id": id, "mode": "reply"}
		for k, v := range extra {
			answers[k] = v
		}
		a := f.jsonRequest("POST", base, sub, map[string]any{"answers": answers, "body": map[string]string{"content": "<p>Yanıtım</p>"}})
		f.want(a, 201, "")
		return a.draft(f.t)
	}
	sendPath := func(base string, d send.Draft, revision int) string {
		return fmt.Sprintf("%s/%d/send?revision=%d", base, d.ID, revision)
	}
	// quotedPatches counts the PATCHes of the draft id's body in info@ that
	// put a quote in it.
	quotedPatches := func(id int64) int {
		n := 0
		for _, r := range f.fake.Requests() {
			if r.Method == "PATCH" && strings.HasSuffix(r.Path, "/"+graphIDOf("drafts", id)) && quotes(string(r.Body)) > 0 {
				n++
			}
		}
		return n
	}
	opened := func(base, sub string, id int64) send.DraftDetail {
		f.t.Helper()
		a := f.request("GET", fmt.Sprintf("%s/%d", base, id), sub, nil, nil)
		f.want(a, 200, "")
		return a.draft(f.t)
	}

	run("a reply's draft is the text alone; the list and the opened draft say its quote; the send quotes once, made safe", func(t *testing.T) {
		f.later()
		id := original("Teklif")
		d := reply("/v1/me/drafts", subYK, id, nil)
		if d.Quote != send.QuoteReply || d.OriginalID == nil || *d.OriginalID != id || d.Body.Content != "<p>Yanıtım</p>" {
			t.Fatalf("%+v", d)
		}
		if m, _ := f.graphDraft(d.ID); m.Body == nil || strings.Contains(m.Body.Content, "Asıl") {
			t.Fatalf("the quote is in info@'s draft: %+v", m.Body)
		}
		if got := opened("/v1/me/drafts", subYK, d.ID); got.Quote != send.QuoteReply || got.OriginalID == nil || got.Body.Content != "<p>Yanıtım</p>" {
			t.Fatalf("%+v", got)
		}
		var page send.DraftPage
		f.get("/v1/me/drafts", subYK, &page)
		if len(page.Items) == 0 || page.Items[0].ID != d.ID || page.Items[0].Quote != send.QuoteReply || page.Items[0].OriginalID == nil {
			t.Fatalf("%+v", page)
		}
		f.want(f.jsonRequest("PATCH", fmt.Sprintf("/v1/me/drafts/%d", d.ID), subYK, map[string]any{"revision": 1,
			"body": map[string]string{"content": "<p>Yanıtım, düzeltildi</p>"}}), 200, "")
		a := f.request("POST", sendPath("/v1/me/drafts", d.Draft, 2), subYK, map[string]string{"Idempotency-Key": f.key()}, nil)
		f.want(a, 202, "")
		copies := f.sentCopies("RE: Teklif")
		if len(copies) != 1 || quotes(copies[0].Body.Content) != 1 || !strings.HasPrefix(copies[0].Body.Content, "<p>Yanıtım, düzeltildi</p>") ||
			!strings.Contains(copies[0].Body.Content, "Asıl: Teklif") || strings.Contains(copies[0].Body.Content, "script") {
			t.Fatalf("%+v", copies)
		}
		f.noContent("Asıl: Teklif", "Yanıtım")
	})

	run("quote false: nothing goes below the text", func(t *testing.T) {
		f.later()
		d := reply("/v1/me/drafts", subYK, original("Alıntısız"), map[string]any{"quote": false})
		if d.Quote != send.QuoteNone {
			t.Fatalf("%+v", d)
		}
		f.want(f.request("POST", sendPath("/v1/me/drafts", d.Draft, 1), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 202, "")
		if copies := f.sentCopies("RE: Alıntısız"); len(copies) != 1 || quotes(copies[0].Body.Content) != 0 || copies[0].Body.Content != "<p>Yanıtım</p>" {
			t.Fatalf("%+v", copies)
		}
	})

	run("a forward's draft: the attachments carried when it is made, the quote at the send", func(t *testing.T) {
		f.later()
		id := f.deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: sponsor}, To: []graph.EmailAddress{{Address: kagan}},
			Subject: "İletilecek", HTML: "<p>Asıl: İletilecek</p>",
			Attachments: []graph.Attachment{{Name: "ek.pdf", ContentType: "application/pdf", ContentBytes: []byte("%PDF ek")}}})
		a := f.jsonRequest("POST", "/v1/me/drafts", subYK, map[string]any{"answers": map[string]any{"message_id": id, "mode": "forward"},
			"to": []map[string]string{{"address": "dis.alici@example.com"}}})
		f.want(a, 201, "")
		d := a.draft(t)
		if d.Quote != send.QuoteForward || len(d.Attachments) != 1 || d.Body.Content != "" {
			t.Fatalf("%s", a.body)
		}
		f.want(f.request("POST", sendPath("/v1/me/drafts", d.Draft, 1), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 202, "")
		if copies := f.sentCopies("FW: İletilecek"); len(copies) != 1 || quotes(copies[0].Body.Content) != 1 || len(copies[0].Attachments) != 1 {
			t.Fatalf("%+v", copies)
		}
	})

	run("a failed send takes the quote off; the same key's retry quotes once, a person's draft and the team's", func(t *testing.T) {
		for _, c := range []struct {
			base, sub string
			message   func() int64
			subject   string
		}{
			{"/v1/me/drafts", subYK, func() int64 { return original("Yeniden dene") }, "RE: Yeniden dene"},
			{"/v1/team/drafts", subTeamOnly, func() int64 {
				return f.deliver(fakegraph.Inbound{To: []graph.EmailAddress{{Address: addresses.Mailbox}}, Subject: "Ekip yeniden dene"})
			}, "RE: Ekip yeniden dene"},
		} {
			f.later()
			d := reply(c.base, c.sub, c.message(), nil)
			key := f.key()
			t0 := f.clock
			// While the quote is taken off info@'s body the failure is not
			// recorded yet: the draft is nobody's to open (or save).
			token := bearer(t, c.sub)
			var app *fiber.App
			var during []string
			sent := false
			restore := f.with(f.hooked(func(r *http.Request) error {
				switch {
				case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/send"):
					sent = true
				case sent && r.Method == "PATCH":
					req := httptest.NewRequest("GET", fmt.Sprintf("%s/%d", c.base, d.ID), nil)
					req.Header.Set("Authorization", token)
					resp, err := app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
					if err != nil {
						return err
					}
					raw, _ := io.ReadAll(resp.Body)
					during = append(during, fmt.Sprintf("%d %s", resp.StatusCode, raw))
				}
				return nil
			}))
			app = f.app
			f.fake.FailNextOn("/send", 4, 429, "ApplicationThrottled", "1")
			a := f.request("POST", sendPath(c.base, d.Draft, d.Revision), c.sub, map[string]string{"Idempotency-Key": key}, nil)
			restore()
			f.want(a, 503, "mail.graph_busy")
			if len(during) == 0 {
				t.Fatalf("%s: the quote was not taken off", c.base)
			}
			for _, got := range during {
				if !strings.HasPrefix(got, "404 ") || !strings.Contains(got, "mail.draft_not_found") {
					t.Fatalf("%s: the draft opened while its quote was taken off: %s", c.base, got)
				}
			}
			// Still a draft, its quote taken off info@'s body and said again.
			got := opened(c.base, c.sub, d.ID)
			if got.Quote != send.QuoteReply || got.Revision != d.Revision || got.LastSendID == nil || quotes(got.Body.Content) != 0 {
				t.Fatalf("%s: %+v", c.base, got)
			}
			if m, _ := f.graphDraft(d.ID); quotes(m.Body.Content) != 0 || quotedPatches(d.ID) != 1 {
				t.Fatalf("%s: the quote not put in and taken off: %s", c.base, m.Body.Content)
			}
			f.clock = t0.Add(31 * time.Second)
			a = f.request("POST", sendPath(c.base, d.Draft, d.Revision), c.sub, map[string]string{"Idempotency-Key": key}, nil)
			f.want(a, 202, "")
			copies := f.sentCopies(c.subject)
			if s := a.send(t); s.Attempts != 2 || len(copies) != 1 || quotes(copies[0].Body.Content) != 1 || quotedPatches(d.ID) != 2 {
				t.Fatalf("%s: %+v, %d copies", c.base, s, len(copies))
			}
		}
	})

	run("a quote that could not be taken off: the draft says none, one revision on, its body's hash forgotten; a save of the text sends it alone", func(t *testing.T) {
		f.later()
		d := reply("/v1/me/drafts", subYK, original("Geri alınamayan"), nil)
		key := f.key()
		t0 := f.clock
		sent := false
		restore := f.with(f.hooked(func(r *http.Request) error {
			switch {
			case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/send"):
				sent = true
			case sent && r.Method == "PATCH":
				return errors.New("network down")
			}
			return nil
		}))
		f.fake.FailNextOn("/send", 4, 429, "ApplicationThrottled", "1")
		a := f.request("POST", sendPath("/v1/me/drafts", d.Draft, d.Revision), subYK, map[string]string{"Idempotency-Key": key}, nil)
		restore()
		f.want(a, 503, "mail.graph_busy")
		got := opened("/v1/me/drafts", subYK, d.ID)
		if got.Quote != send.QuoteNone || got.Revision != d.Revision+1 || quotes(got.Body.Content) != 1 {
			t.Fatalf("%+v", got)
		}
		// The window that had the text alone reads it again.
		f.clock = t0.Add(31 * time.Second)
		f.want(f.request("POST", sendPath("/v1/me/drafts", d.Draft, d.Revision), subYK, map[string]string{"Idempotency-Key": key}, nil), 409, "mail.draft_changed")
		f.want(f.jsonRequest("PATCH", fmt.Sprintf("/v1/me/drafts/%d", d.ID), subYK, map[string]any{"revision": d.Revision, "subject": "x"}), 409, "mail.draft_changed")
		// The same text saved again is written: what the window shows (no
		// quote) is what goes.
		if f.count(`SELECT count(*) FROM drafts WHERE id = $1 AND body_hash IS NULL`, d.ID) != 1 {
			t.Fatal("the body's hash kept")
		}
		f.want(f.jsonRequest("PATCH", fmt.Sprintf("/v1/me/drafts/%d", d.ID), subYK, map[string]any{"revision": got.Revision,
			"body": map[string]string{"content": "<p>Yanıtım</p>"}}), 200, "")
		var patch map[string]json.RawMessage
		_ = json.Unmarshal(f.lastBody("PATCH", "/"+graphIDOf("drafts", d.ID)), &patch)
		if _, ok := patch["body"]; !ok {
			t.Fatalf("the body not written: %v", patch)
		}
		f.want(f.request("POST", sendPath("/v1/me/drafts", d.Draft, got.Revision+1), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 202, "")
		if copies := f.sentCopies("RE: Geri alınamayan"); len(copies) != 1 || quotes(copies[0].Body.Content) != 0 || copies[0].Body.Content != "<p>Yanıtım</p>" {
			t.Fatalf("%+v", copies)
		}
	})

	run("the write-back running out of time does not take the record's write with it: none, one revision on, the hash forgotten", func(t *testing.T) {
		f.later()
		d := reply("/v1/me/drafts", subYK, original("Zaman aşımı"), nil)
		sent := false
		restore := f.with(f.hooked(func(r *http.Request) error {
			switch {
			case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/send"):
				sent = true
			case sent && r.Method == "PATCH":
				// Graph does not answer until the write-back's time is up.
				<-r.Context().Done()
				return r.Context().Err()
			}
			return nil
		}), send.WithRecordTimeout(time.Second))
		f.fake.FailNextOn("/send", 4, 429, "ApplicationThrottled", "1")
		a := f.request("POST", sendPath("/v1/me/drafts", d.Draft, d.Revision), subYK, map[string]string{"Idempotency-Key": f.key()}, nil)
		restore()
		f.want(a, 503, "mail.graph_busy")
		got := opened("/v1/me/drafts", subYK, d.ID)
		if got.Quote != send.QuoteNone || got.Revision != d.Revision+1 || quotes(got.Body.Content) != 1 ||
			f.count(`SELECT count(*) FROM drafts WHERE id = $1 AND body_hash IS NULL`, d.ID) != 1 {
			t.Fatalf("%+v", got)
		}
	})

	run("a quote too large for one Graph request: 413 mail.too_large before anything is recorded; Graph's own 413 too; then sent without it", func(t *testing.T) {
		f.later()
		sends := f.count(`SELECT count(*) FROM sends`)
		// Tabs: each is two bytes in the JSON of the request.
		id := f.deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: sponsor}, To: []graph.EmailAddress{{Address: kagan}},
			Subject: "Sekmeli", HTML: "<p>" + strings.Repeat("\t", 2_040_000) + "</p>"})
		d := reply("/v1/me/drafts", subYK, id, nil)
		a := f.request("POST", sendPath("/v1/me/drafts", d.Draft, 1), subYK, map[string]string{"Idempotency-Key": f.key()}, nil)
		f.want(a, 413, "mail.too_large")
		if !strings.Contains(a.body, `"part":"body"`) || f.count(`SELECT count(*) FROM sends`) != sends || quotedPatches(d.ID) != 0 {
			t.Fatalf("%s", a.body)
		}
		f.want(f.jsonRequest("PATCH", fmt.Sprintf("/v1/me/drafts/%d", d.ID), subYK, map[string]any{"revision": 1, "quote": "none"}), 200, "")
		f.want(f.request("POST", sendPath("/v1/me/drafts", d.Draft, 2), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 202, "")
		if copies := f.sentCopies("RE: Sekmeli"); len(copies) != 1 || quotes(copies[0].Body.Content) != 0 {
			t.Fatalf("%d copies", len(copies))
		}

		// Graph refusing the body with the quote itself (413): the same
		// answer, the quote taken off again, the failure not retried.
		f.later()
		d = reply("/v1/me/drafts", subYK, original("Graph reddeder"), nil)
		restore := f.with(graph.NewClient(fakegraph.BaseURL, graph.StaticToken("fake"), &http.Client{Transport: refusing{f.fake.Client().Transport}},
			graph.WithSleep(func(context.Context, time.Duration) error { return nil })))
		a = f.request("POST", sendPath("/v1/me/drafts", d.Draft, 1), subYK, map[string]string{"Idempotency-Key": f.key()}, nil)
		restore()
		f.want(a, 413, "mail.too_large")
		if strings.Contains(a.body, `"retryable":true`) || !strings.Contains(a.body, `"part":"body"`) {
			t.Fatal(a.body)
		}
		if got := opened("/v1/me/drafts", subYK, d.ID); got.Quote != send.QuoteReply || got.LastSendID == nil || quotes(got.Body.Content) != 0 {
			t.Fatalf("%+v", got)
		}
		if len(f.sentCopies("RE: Graph reddeder")) != 0 {
			t.Fatal("sent")
		}
	})

	run("the original gone: 409 mail.original_gone, nothing sent", func(t *testing.T) {
		f.later()
		sends := f.count(`SELECT count(*) FROM sends`)
		// Deleted from info@.
		id := original("Silinen")
		d := reply("/v1/me/drafts", subYK, id, nil)
		if err := f.fake.Graph().DeleteMessage(ctx, addresses.Mailbox, graphIDOf("messages", id)); err != nil {
			t.Fatal(err)
		}
		f.want(f.request("POST", sendPath("/v1/me/drafts", d.Draft, 1), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 409, "mail.original_gone")
		// No longer one the person sees (the trash emptied).
		id = original("Görünmeyen")
		hidden := reply("/v1/me/drafts", subYK, id, nil)
		f.want(f.request("POST", fmt.Sprintf("/v1/me/messages/%d/trash", id), subYK, nil, nil), 200, "")
		f.want(f.request("POST", "/v1/me/trash/empty", subYK, nil, nil), 200, "")
		f.want(f.request("POST", sendPath("/v1/me/drafts", hidden.Draft, 1), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 409, "mail.original_gone")
		// Gone from the index (original_id set null).
		gone := reply("/v1/me/drafts", subYK, original("Dizinden çıkan"), nil)
		if _, err := f.db.Pool.Exec(ctx, `UPDATE drafts SET original_id = NULL WHERE id = $1`, gone.ID); err != nil {
			t.Fatal(err)
		}
		f.want(f.request("POST", sendPath("/v1/me/drafts", gone.Draft, 1), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 409, "mail.original_gone")
		if f.count(`SELECT count(*) FROM sends`) != sends || len(f.sentCopies("RE: Silinen"))+len(f.sentCopies("RE: Görünmeyen"))+len(f.sentCopies("RE: Dizinden çıkan")) != 0 {
			t.Fatal("sent, or recorded")
		}
		// Still drafts, with their quote.
		if got := opened("/v1/me/drafts", subYK, d.ID); got.Quote != send.QuoteReply || got.LastSendID != nil {
			t.Fatalf("%+v", got)
		}
	})

	run("Alıntısız gönder: a save takes the quote off (none only), then the text goes alone; a person's draft and the team's", func(t *testing.T) {
		for _, c := range []struct {
			base, sub, subject string
			to                 []graph.EmailAddress
		}{
			{"/v1/me/drafts", subYK, "Alıntısız gönder", []graph.EmailAddress{{Address: kagan}}},
			{"/v1/team/drafts", subTeamOnly, "Ekip alıntısız gönder", []graph.EmailAddress{{Address: addresses.Mailbox}}},
		} {
			f.later()
			id := f.deliver(fakegraph.Inbound{From: graph.EmailAddress{Address: sponsor}, To: c.to, Subject: c.subject})
			d := reply(c.base, c.sub, id, nil)
			if err := f.fake.Graph().DeleteMessage(ctx, addresses.Mailbox, graphIDOf("messages", id)); err != nil {
				t.Fatal(err)
			}
			path := fmt.Sprintf("%s/%d", c.base, d.ID)
			f.want(f.request("POST", sendPath(c.base, d.Draft, 1), c.sub, map[string]string{"Idempotency-Key": f.key()}, nil), 409, "mail.original_gone")
			// Only none; never put back; not a new draft's field.
			f.want(f.jsonRequest("PATCH", path, c.sub, map[string]any{"revision": 1, "quote": "reply"}), 400, "mail.bad_message")
			f.want(f.jsonRequest("PATCH", path, c.sub, map[string]any{"revision": 1, "quote": "bogus"}), 400, "mail.bad_message")
			f.want(f.jsonRequest("POST", c.base, c.sub, map[string]any{"quote": "none"}), 400, "mail.bad_message")
			if c.base == "/v1/team/drafts" {
				f.want(f.jsonRequest("PATCH", path, c.sub, map[string]any{"quote": "none"}), 400, "mail.revision_required")
			}
			patches := f.requests("PATCH", "/"+graphIDOf("drafts", d.ID))
			a := f.jsonRequest("PATCH", path, c.sub, map[string]any{"revision": 1, "quote": "none"})
			f.want(a, 200, "")
			var saved send.Draft
			_ = json.Unmarshal([]byte(a.body), &saved)
			// SkyMail's record alone: info@'s draft is not written.
			if saved.Quote != send.QuoteNone || saved.Revision != 2 || f.requests("PATCH", "/"+graphIDOf("drafts", d.ID)) != patches {
				t.Fatalf("%s: %s", c.base, a.body)
			}
			if got := opened(c.base, c.sub, d.ID); got.Quote != send.QuoteNone || got.Body.Content != "<p>Yanıtım</p>" {
				t.Fatalf("%s: %+v", c.base, got)
			}
			f.want(f.request("POST", sendPath(c.base, d.Draft, 2), c.sub, map[string]string{"Idempotency-Key": f.key()}, nil), 202, "")
			if copies := f.sentCopies("RE: " + c.subject); len(copies) != 1 || quotes(copies[0].Body.Content) != 0 || copies[0].Body.Content != "<p>Yanıtım</p>" {
				t.Fatalf("%s: %+v", c.base, copies)
			}
		}
	})

	run("a draft made before ticket 24: its quote in its body, quote none; sent as it is", func(t *testing.T) {
		f.later()
		d := reply("/v1/me/drafts", subYK, original("Eski taslak"), nil)
		if _, err := f.db.Pool.Exec(ctx, `UPDATE drafts SET quote = 'none' WHERE id = $1`, d.ID); err != nil {
			t.Fatal(err)
		}
		f.fake.Change(graphIDOf("drafts", d.ID), func(m *graph.Message) {
			m.Body = &graph.ItemBody{ContentType: "html", Content: "<p>Eski yanıt</p><hr><div><b>Konu:</b> Eski taslak</div><div>eski alıntı</div>"}
		})
		if got := opened("/v1/me/drafts", subYK, d.ID); got.Quote != send.QuoteNone || !strings.Contains(got.Body.Content, "eski alıntı") {
			t.Fatalf("%+v", got)
		}
		f.want(f.request("POST", sendPath("/v1/me/drafts", d.Draft, 1), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 202, "")
		if copies := f.sentCopies("RE: Eski taslak"); len(copies) != 1 || quotes(copies[0].Body.Content) != 1 || strings.Contains(copies[0].Body.Content, "Asıl:") {
			t.Fatalf("%+v", copies)
		}
	})

	run("the team's reply draft, saved by another member with its revision: quoted at the send, as info@", func(t *testing.T) {
		f.later()
		d := reply("/v1/team/drafts", subYK, f.mShared, nil)
		if d.Quote != send.QuoteReply || d.From != kagan {
			t.Fatalf("%+v", d)
		}
		// From info@: the message that came to info@ alone.
		d = reply("/v1/team/drafts", subYK, f.mInfo, nil)
		if d.Quote != send.QuoteReply || d.From != addresses.Mailbox {
			t.Fatalf("%+v", d)
		}
		f.want(f.jsonRequest("PATCH", fmt.Sprintf("/v1/team/drafts/%d", d.ID), subTeamOnly, map[string]any{"revision": 1,
			"body": map[string]string{"content": "<p>Ekip yanıtı</p>"}}), 200, "")
		f.want(f.request("POST", sendPath("/v1/team/drafts", d.Draft, 1), subYK, map[string]string{"Idempotency-Key": f.key()}, nil), 409, "mail.draft_changed")
		a := f.request("POST", sendPath("/v1/team/drafts", d.Draft, 2), subYK, map[string]string{"Idempotency-Key": f.key()}, nil)
		f.want(a, 202, "")
		copies := f.sentCopies("RE: Bilgi isteği")
		if len(copies) != 1 || quotes(copies[0].Body.Content) != 1 || !strings.HasPrefix(copies[0].Body.Content, "<p>Ekip yanıtı</p>") ||
			!strings.Contains(copies[0].Body.Content, "bilgi") || copies[0].From.EmailAddress.Address != addresses.Mailbox {
			t.Fatalf("%+v", copies)
		}
	})

	run("an attachment id as Graph's (=, +, /) comes off percent-encoded, a person's draft and the team's", func(t *testing.T) {
		f.fake.GraphLikeAttachmentIDs(true)
		defer f.fake.GraphLikeAttachmentIDs(false)
		// encodeURIComponent's way.
		encode := strings.NewReplacer("+", "%2B", "/", "%2F", "=", "%3D").Replace
		for _, c := range []struct{ base, sub string }{{"/v1/me/drafts", subYK}, {"/v1/team/drafts", subTeamOnly}} {
			f.later()
			a := f.jsonRequest("POST", c.base, c.sub, map[string]any{"subject": "Ekli " + c.base})
			f.want(a, 201, "")
			d := a.draft(t)
			attach := func() string {
				var b bytes.Buffer
				ct := attachmentsForm(&b, upload{"rapor.pdf", "application/pdf", []byte("%PDF rapor")})
				a := f.request("POST", fmt.Sprintf("%s/%d/attachments", c.base, d.ID), c.sub, map[string]string{"Content-Type": ct}, b.Bytes())
				f.want(a, 200, "")
				list := a.draft(t).Attachments
				aid := list[len(list)-1].ID
				if !strings.ContainsAny(aid, "+/=") {
					t.Fatalf("not as Graph's: %s", aid)
				}
				return aid
			}
			for _, path := range []func(string) string{encode, url.PathEscape} {
				aid := attach()
				a := f.request("DELETE", fmt.Sprintf("%s/%d/attachments/%s", c.base, d.ID, path(aid)), c.sub, nil, nil)
				f.want(a, 200, "")
				if got := a.draft(t); len(got.Attachments) != 0 {
					t.Fatalf("%s: %s", c.base, a.body)
				}
			}
		}
	})
}

// refusing answers a PATCH that puts a quote in a draft's body with 413, as
// Graph answers a request over its 4 MB; every other request goes to base.
type refusing struct{ base http.RoundTripper }

func (r refusing) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == "PATCH" && req.Body != nil {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(raw))
		if strings.Contains(string(raw), "Konu:") {
			return &http.Response{StatusCode: http.StatusRequestEntityTooLarge, Header: http.Header{"Content-Type": {"application/json"}},
				Body:    io.NopCloser(strings.NewReader(`{"error":{"code":"ErrorRequestEntityTooLarge","message":"The request is too large."}}`)),
				Request: req}, nil
		}
	}
	return r.base.RoundTrip(req)
}
