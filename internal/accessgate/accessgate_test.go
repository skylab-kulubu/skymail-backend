package accessgate_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/accessgate"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

const (
	person  = "5f7c2a8e-0000-4000-8000-000000000001"
	another = "5f7c2a8e-0000-4000-8000-000000000002"
)

type fakeReader struct {
	blocked map[string]bool
	err     error
	asked   int
}

func (f *fakeReader) Blocked(_ context.Context, sub string) (bool, error) {
	f.asked++
	return f.blocked[sub], f.err
}

// app is /v1/me behind the gate, the caller put where middlewares.Auth puts
// it (its Locals key) for sub; "" leaves no caller.
func app(gate *accessgate.Gate, sub string) *fiber.App {
	a := fiber.New(fiber.Config{ErrorHandler: func(c fiber.Ctx, err error) error {
		var appErr *apperrors.AppError
		if errors.As(err, &appErr) {
			if appErr.RetryAfter > 0 {
				c.Set(fiber.HeaderRetryAfter, "1")
			}
			return c.Status(appErr.Status).SendString(appErr.Code)
		}
		return c.SendStatus(http.StatusInternalServerError)
	}})
	a.Get("/v1/me", func(c fiber.Ctx) error {
		if sub != "" {
			c.Locals("skymail_caller", middlewares.Caller{Subject: sub})
		}
		return c.Next()
	}, gate.Check, func(c fiber.Ctx) error { return c.SendString("handler") })
	return a
}

func call(t *testing.T, a *fiber.App) (*http.Response, string) {
	t.Helper()
	resp, err := a.Test(httptest.NewRequest(http.MethodGet, "/v1/me", nil))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// enforce: a blocked person gets the generic 401 before any handler, the
// record not answering is 503 with Retry-After, anyone else gets through;
// the lines name the request and the decision, never the person.
func TestEnforce(t *testing.T) {
	var logs bytes.Buffer
	reader := &fakeReader{blocked: map[string]bool{person: true}}
	gate := accessgate.NewGate(accessgate.ModeEnforce, reader, zerolog.New(&logs))

	resp, body := call(t, app(gate, person))
	if resp.StatusCode != http.StatusUnauthorized || body != "server.unauthorized" {
		t.Fatalf("blocked: %d %q", resp.StatusCode, body)
	}
	if resp.Header.Get(fiber.HeaderWWWAuthenticate) != `Bearer error="invalid_token"` || resp.Header.Get(fiber.HeaderCacheControl) != "no-store" {
		t.Fatalf("blocked headers: %v", resp.Header)
	}

	resp, body = call(t, app(gate, another))
	if resp.StatusCode != http.StatusOK || body != "handler" {
		t.Fatalf("allowed: %d %q", resp.StatusCode, body)
	}

	reader.err = errors.New("accessgate: the record could not be read")
	resp, body = call(t, app(gate, another))
	if resp.StatusCode != http.StatusServiceUnavailable || body != "server.access_gate_unavailable" || resp.Header.Get(fiber.HeaderRetryAfter) != "1" {
		t.Fatalf("unavailable: %d %q %v", resp.StatusCode, body, resp.Header)
	}

	resp, _ = call(t, app(gate, ""))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no caller: %d", resp.StatusCode)
	}

	if strings.Contains(logs.String(), person) || strings.Contains(logs.String(), another) {
		t.Fatalf("a line names the person: %s", logs.String())
	}
	if !strings.Contains(logs.String(), `"decision":"blocked"`) || !strings.Contains(logs.String(), `"decision":"unavailable"`) {
		t.Fatalf("lines: %s", logs.String())
	}
	metrics := gate.Prometheus()
	for _, want := range []string{
		`skymail_account_access_gate_total{mode="enforce",decision="allowed"} 1`,
		`skymail_account_access_gate_total{mode="enforce",decision="blocked"} 1`,
		`skymail_account_access_gate_total{mode="enforce",decision="unavailable"} 1`,
	} {
		if !strings.Contains(metrics, want+"\n") {
			t.Fatalf("metrics lack %s:\n%s", want, metrics)
		}
	}
}

// log lets everyone through and counts; off and no gate read nothing.
func TestLogAndOff(t *testing.T) {
	reader := &fakeReader{blocked: map[string]bool{person: true}}
	logGate := accessgate.NewGate(accessgate.ModeLog, reader, zerolog.Nop())
	if resp, body := call(t, app(logGate, person)); resp.StatusCode != http.StatusOK || body != "handler" {
		t.Fatalf("log: %d %q", resp.StatusCode, body)
	}
	reader.err = errors.New("down")
	if resp, _ := call(t, app(logGate, person)); resp.StatusCode != http.StatusOK {
		t.Fatalf("log, unavailable: %d", resp.StatusCode)
	}
	if !strings.Contains(logGate.Prometheus(), `skymail_account_access_gate_total{mode="log",decision="blocked"} 1`) {
		t.Fatalf("log metrics:\n%s", logGate.Prometheus())
	}

	asked := reader.asked
	offGate := accessgate.NewGate(accessgate.ModeOff, reader, zerolog.Nop())
	var noGate *accessgate.Gate
	for _, gate := range []*accessgate.Gate{offGate, noGate} {
		if resp, _ := call(t, app(gate, person)); resp.StatusCode != http.StatusOK {
			t.Fatalf("off: %d", resp.StatusCode)
		}
		if gate.Prometheus() != "" {
			t.Fatal("off has metrics")
		}
	}
	if reader.asked != asked {
		t.Fatal("off read the record")
	}
}

func TestModeFromEnv(t *testing.T) {
	for raw, want := range map[string]accessgate.Mode{"": accessgate.ModeEnforce, " log ": accessgate.ModeLog, "off": accessgate.ModeOff, "enforce": accessgate.ModeEnforce} {
		got, err := accessgate.ModeFromEnv(func(string) string { return raw })
		if err != nil || got != want {
			t.Fatalf("%q: %v %v", raw, got, err)
		}
	}
	if _, err := accessgate.ModeFromEnv(func(string) string { return "observe" }); err == nil {
		t.Fatal("observe taken")
	}
}

// The record in PostgreSQL: a block is kept once, its first source stays,
// and the reader tells blocked from not.
func TestStore(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	ctx := context.Background()
	if _, err := migrations.Run(ctx, db.URL); err != nil {
		t.Fatal(err)
	}
	store := accessgate.NewStore(db.Pool)
	if blocked, err := store.Blocked(ctx, person); err != nil || blocked {
		t.Fatalf("before: %v %v", blocked, err)
	}
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	if err := accessgate.Block(ctx, db.Pool, person, accessgate.SourceCoreEvent, at); err != nil {
		t.Fatal(err)
	}
	if err := accessgate.Block(ctx, db.Pool, person, accessgate.SourceErasureCommand, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var source string
	var when time.Time
	if err := db.Pool.QueryRow(ctx, `SELECT source, blocked_at FROM account_blocks WHERE sub_digest = $1`, accessgate.Digest(person)).Scan(&source, &when); err != nil {
		t.Fatal(err)
	}
	if source != accessgate.SourceCoreEvent || !when.Equal(at) {
		t.Fatalf("first block not kept: %s %s", source, when)
	}
	if blocked, err := store.Blocked(ctx, person); err != nil || !blocked {
		t.Fatalf("after: %v %v", blocked, err)
	}
	if blocked, err := store.Blocked(ctx, another); err != nil || blocked {
		t.Fatalf("another: %v %v", blocked, err)
	}
	if err := accessgate.Block(ctx, db.Pool, another, "somewhere", at); err == nil || strings.Contains(err.Error(), another) {
		t.Fatalf("an unknown source: %v", err)
	}
	// A disabled account: blocked, then unblocked when it is on again; an
	// erasure overrides it, and enabling never takes an erasure's block.
	const third = "5f7c2a8e-0000-4000-8000-000000000003"
	reason := func(sub string) string {
		t.Helper()
		var r string
		if err := db.Pool.QueryRow(ctx, `SELECT coalesce((SELECT reason FROM account_blocks WHERE sub_digest = $1), '')`, accessgate.Digest(sub)).Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if err := accessgate.BlockDisabled(ctx, db.Pool, third, at); err != nil || reason(third) != "disabled" {
		t.Fatalf("disabled: %v %q", err, reason(third))
	}
	if blocked, err := store.Blocked(ctx, third); err != nil || !blocked {
		t.Fatalf("disabled not blocked: %v %v", blocked, err)
	}
	if err := accessgate.Unblock(ctx, db.Pool, third); err != nil || reason(third) != "" {
		t.Fatalf("enabled: %v %q", err, reason(third))
	}
	if err := accessgate.BlockDisabled(ctx, db.Pool, third, at); err != nil {
		t.Fatal(err)
	}
	if err := accessgate.Block(ctx, db.Pool, third, accessgate.SourceErasureCommand, at); err != nil || reason(third) != "erasure" {
		t.Fatalf("erasure over disabled: %v %q", err, reason(third))
	}
	if err := accessgate.BlockDisabled(ctx, db.Pool, third, at); err != nil || reason(third) != "erasure" {
		t.Fatalf("disabled over erasure: %v %q", err, reason(third))
	}
	if err := accessgate.Unblock(ctx, db.Pool, person); err != nil || reason(person) != "erasure" {
		t.Fatalf("enabled took an erasure's block: %v %q", err, reason(person))
	}

	db.Pool.Close()
	if _, err := store.Blocked(ctx, person); err == nil || strings.Contains(err.Error(), person) {
		t.Fatalf("a closed pool: %v", err)
	}
}
