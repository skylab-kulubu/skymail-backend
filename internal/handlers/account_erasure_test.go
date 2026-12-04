package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
	"github.com/skylab-kulubu/skymail-backend/internal/erasuretoken"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
)

const (
	erasureID = "0b6f2a3e-1111-4222-8333-444455556666"
	erasedSub = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
)

// tokens: "Bearer core-erasure" is core-erasure's token, "Bearer keys-down"
// finds the realm's keys unreachable, any other bearer is a person's.
type tokens struct{}

func (tokens) Verify(_ context.Context, authorization string) (erasuretoken.Caller, error) {
	switch authorization {
	case "Bearer core-erasure":
		return erasuretoken.Caller{Subject: "c0000000-0000-4000-8000-000000000001", ClientID: "core-erasure"}, nil
	case "Bearer keys-down":
		return erasuretoken.Caller{}, erasuretoken.ErrKeysUnavailable
	case "":
		return erasuretoken.Caller{}, erasuretoken.ErrUnauthorized
	}
	return erasuretoken.Caller{}, erasuretoken.ErrForbidden
}

// eraser answers err, or a receipt of what it was asked.
type eraser struct {
	err   error
	asked []erasure.Command
}

func (e *eraser) Erase(_ context.Context, c erasure.Command) (erasure.Receipt, error) {
	e.asked = append(e.asked, c)
	if e.err != nil {
		return erasure.Receipt{}, e.err
	}
	return erasure.Receipt{RequestID: c.RequestID, CompletedAt: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC),
		Counts: map[string]int64{"signatures_deleted": 1, "addresses_released": 1}}, nil
}

type erasureAnswer struct {
	status int
	code   string
	body   string
	header map[string]string
}

func erasureApp(e handlers.Eraser) *fiber.App {
	app := fiber.New()
	app.Put("/v1/account-erasures/:request_id", handlers.NewAccountErasure(e, tokens{}).Erase)
	return app
}

func put(t *testing.T, app *fiber.App, id, bearer, contentType, body string) erasureAnswer {
	t.Helper()
	req := httptest.NewRequest("PUT", "/v1/account-erasures/"+id, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	var p struct{ Code string }
	_ = json.Unmarshal(raw, &p)
	return erasureAnswer{status: resp.StatusCode, code: p.Code, body: string(raw),
		header: map[string]string{"Retry-After": resp.Header.Get("Retry-After"), "Content-Type": resp.Header.Get("Content-Type"),
			"Cache-Control": resp.Header.Get("Cache-Control"), "WWW-Authenticate": resp.Header.Get("WWW-Authenticate")}}
}

func command(id, sub string, emails ...string) string {
	if emails == nil {
		emails = []string{}
	}
	raw, _ := json.Marshal(map[string]any{"request_id": id, "subject_id": sub, "emails": emails})
	return string(raw)
}

func TestAccountErasureRoute(t *testing.T) {
	var logs bytes.Buffer
	before := log.Logger
	log.Logger = zerolog.New(&logs)
	t.Cleanup(func() { log.Logger = before })
	good := command(erasureID, erasedSub, "ad.soyad@std.yildiz.edu.tr", "kisi@example.com")

	t.Run("core-erasure's command is carried out; the answer is the receipt", func(t *testing.T) {
		e := &eraser{}
		a := put(t, erasureApp(e), erasureID, "core-erasure", "application/json", good)
		if a.status != 200 || a.header["Cache-Control"] != "no-store" || len(e.asked) != 1 ||
			e.asked[0].RequestID != uuid.MustParse(erasureID) || e.asked[0].Subject != erasedSub {
			t.Fatalf("%d %s %+v", a.status, a.body, e.asked)
		}
		want := `{"request_id":"` + erasureID + `","status":"completed","completed_at":"2026-12-04T09:00:00Z","counts":{"addresses_released":1,"signatures_deleted":1}}`
		if a.body != want {
			t.Fatalf("%s\nwant %s", a.body, want)
		}
		// An upper-case request id in the path is the same request.
		if a := put(t, erasureApp(e), strings.ToUpper(erasureID), "core-erasure", "application/json; charset=utf-8", good); a.status != 200 {
			t.Fatalf("upper-case id: %d %s", a.status, a.body)
		}
	})

	t.Run("who may call", func(t *testing.T) {
		e := &eraser{}
		app := erasureApp(e)
		if a := put(t, app, erasureID, "", "application/json", good); a.status != 401 || a.code != "erasure_unauthorized" ||
			!strings.Contains(a.header["WWW-Authenticate"], "invalid_token") {
			t.Fatalf("no token: %d %s", a.status, a.body)
		}
		if a := put(t, app, erasureID, "a-person", "application/json", good); a.status != 403 || a.code != "erasure_forbidden" {
			t.Fatalf("a person's token: %d %s", a.status, a.body)
		}
		if a := put(t, app, erasureID, "keys-down", "application/json", good); a.status != 503 || a.code != "token_keys_unavailable" ||
			a.header["Retry-After"] != "30" {
			t.Fatalf("keys down: %d %s %v", a.status, a.body, a.header)
		}
		if len(e.asked) != 0 {
			t.Fatal("erased for a refused caller")
		}
	})

	t.Run("a bad command is refused before anything is read", func(t *testing.T) {
		e := &eraser{}
		app := erasureApp(e)
		long := strings.Repeat("a", 250) + "@example.com"
		for name, c := range map[string]struct{ id, contentType, body string }{
			"not JSON":             {erasureID, "text/plain", good},
			"no content type":      {erasureID, "", good},
			"another id":           {erasureID, "application/json", command("0b6f2a3e-1111-4222-8333-444455557777", erasedSub)},
			"a bad path id":        {"not-a-uuid", "application/json", good},
			"a braced path id":     {"{" + erasureID + "}", "application/json", good},
			"an upper-case sub":    {erasureID, "application/json", command(erasureID, strings.ToUpper(erasedSub))},
			"Silinmiş kullanıcı":   {erasureID, "application/json", command(erasureID, "00000000-0000-4000-8000-000000000000")},
			"not a sub":            {erasureID, "application/json", command(erasureID, "kagan")},
			"four addresses":       {erasureID, "application/json", command(erasureID, erasedSub, "a@b.c", "d@e.f", "g@h.i", "j@k.l")},
			"not an address":       {erasureID, "application/json", command(erasureID, erasedSub, "a b@c.d")},
			"no domain":            {erasureID, "application/json", command(erasureID, erasedSub, "ab@")},
			"too long":             {erasureID, "application/json", command(erasureID, erasedSub, long)},
			"emails not a list":    {erasureID, "application/json", `{"request_id":"` + erasureID + `","subject_id":"` + erasedSub + `","emails":"a@b.c"}`},
			"emails null":          {erasureID, "application/json", `{"request_id":"` + erasureID + `","subject_id":"` + erasedSub + `","emails":null}`},
			"an address not text":  {erasureID, "application/json", `{"request_id":"` + erasureID + `","subject_id":"` + erasedSub + `","emails":[1]}`},
			"an unknown field":     {erasureID, "application/json", `{"request_id":"` + erasureID + `","subject_id":"` + erasedSub + `","emails":[],"x":1}`},
			"a field twice":        {erasureID, "application/json", `{"request_id":"` + erasureID + `","request_id":"` + erasureID + `","subject_id":"` + erasedSub + `","emails":[]}`},
			"no emails":            {erasureID, "application/json", `{"request_id":"` + erasureID + `","subject_id":"` + erasedSub + `"}`},
			"something after it":   {erasureID, "application/json", good + "{}"},
			"not an object":        {erasureID, "application/json", `[1]`},
			"larger than 4 KB":     {erasureID, "application/json", command(erasureID, erasedSub, "a@b.c") + strings.Repeat(" ", 4096)},
			"a sub that is a null": {erasureID, "application/json", `{"request_id":"` + erasureID + `","subject_id":null,"emails":[]}`},
		} {
			a := put(t, app, c.id, "core-erasure", c.contentType, c.body)
			if a.status != 400 || a.code != "invalid_erasure_command" {
				t.Errorf("%s: %d %s", name, a.status, a.body)
			}
			if strings.Contains(a.body, erasedSub) || strings.Contains(a.body, "example.com") {
				t.Errorf("%s: the answer echoes the command: %s", name, a.body)
			}
		}
		if len(e.asked) != 0 {
			t.Fatalf("erased for a bad command: %+v", e.asked)
		}
	})

	t.Run("what the erasure answers", func(t *testing.T) {
		for _, c := range []struct {
			err         error
			status      int
			code        string
			retryAfter  string
			inProgress  bool
			description string
		}{
			{erasure.ErrInProgress, 202, "", "30", true, "drafts left"},
			{erasure.ErrSubjectNotBlocked, 409, "subject_not_blocked", "", false, "a live person"},
			{erasure.ErrSubjectUnverifiable, 503, "subject_block_unverifiable", "30", false, "core down"},
			{erasure.ErrCoreNotConfigured, 503, "subject_block_unverifiable", "300", false, "no CORE_URL"},
			{erasure.ErrMailboxUnavailable, 503, "mailbox_unavailable", "30", false, "Graph down"},
			{errors.New("connection refused"), 503, "erasure_store_unavailable", "30", false, "the database"},
		} {
			a := put(t, erasureApp(&eraser{err: c.err}), erasureID, "core-erasure", "application/json", good)
			if a.status != c.status || a.code != c.code || a.header["Retry-After"] != c.retryAfter {
				t.Errorf("%s: %d %s %v", c.description, a.status, a.body, a.header)
			}
			if c.inProgress && a.body != `{"request_id":"`+erasureID+`","status":"in_progress"}` {
				t.Errorf("%s: %s", c.description, a.body)
			}
			if !c.inProgress && !strings.HasPrefix(a.header["Content-Type"], "application/problem+json") {
				t.Errorf("%s: content type %q", c.description, a.header["Content-Type"])
			}
		}
	})

	// The log names the request and a code, never the person or an address.
	for _, w := range []string{erasedSub, "ad.soyad@std.yildiz.edu.tr", "kisi@example.com"} {
		if strings.Contains(logs.String(), w) {
			t.Fatalf("%q in the log:\n%s", w, logs.String())
		}
	}
	if !strings.Contains(logs.String(), erasureID) {
		t.Fatal("the log does not name the request")
	}
}

func TestAccountErasureBudget(t *testing.T) {
	now := time.Date(2026, 12, 4, 9, 0, 30, 0, time.UTC)
	h := handlers.NewAccountErasure(&eraser{}, tokens{})
	h.SetClock(func() time.Time { return now })
	app := fiber.New()
	app.Put("/v1/account-erasures/:request_id", h.Erase)
	body := command(erasureID, erasedSub)
	for i := range handlers.ErasureCallsPerMinute {
		if a := put(t, app, erasureID, "core-erasure", "application/json", body); a.status != 200 {
			t.Fatalf("call %d: %d", i, a.status)
		}
	}
	a := put(t, app, erasureID, "core-erasure", "application/json", body)
	if a.status != 429 || a.code != "erasure_rate_limited" || a.header["Retry-After"] != "60" {
		t.Fatalf("%d %s %v", a.status, a.body, a.header)
	}
	// A refused token is not counted; the next minute the budget is whole.
	now = now.Add(time.Minute)
	if a := put(t, app, erasureID, "core-erasure", "application/json", body); a.status != 200 {
		t.Fatalf("next minute: %d", a.status)
	}
}
