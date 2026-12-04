package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/erasuretoken"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangesync"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// workerTokens stands in for the realm's keys: the Exchange worker's token
// is "Bearer skymail-exchange-worker"; any other bearer (a person's, core's)
// is refused as the verifier refuses it.
type workerTokens struct{}

func (workerTokens) Verify(_ context.Context, authorization string) (erasuretoken.Caller, error) {
	switch authorization {
	case "Bearer skymail-exchange-worker":
		return erasuretoken.Caller{Subject: "0c0e0000-0000-4000-8000-000000000002", ClientID: exchangecmd.WorkerClientID}, nil
	case "":
		return erasuretoken.Caller{}, erasuretoken.ErrUnauthorized
	}
	return erasuretoken.Caller{}, erasuretoken.ErrForbidden
}

// The claim check (hub ticket 10, e-skylab ADR 0104): the worker reads a
// live command's record with its own token; nobody else, and nothing of an
// answered or taken back command.
func TestExchangeCommandRecord(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	addresses.SetExchangeMode(addresses.ExchangeAuto)
	t.Cleanup(func() { addresses.SetExchangeMode(addresses.ExchangeManual) })
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	store := addresses.NewStore(db.Pool)
	const addr = "kayit.okuma@yildizskylab.com"
	if _, err := store.AssignMember(ctx, subYK, addr, subPlain, addresses.Membership{Found: true, Member: true, Enabled: true}, now); err != nil {
		t.Fatal(err)
	}
	var id uuid.UUID
	if err := db.Pool.QueryRow(ctx, `SELECT id FROM exchange_commands WHERE address = $1`, addr).Scan(&id); err != nil {
		t.Fatal(err)
	}
	route := handlers.NewExchangeCommands(exchangesync.NewClaims(db.Pool, clock), workerTokens{})
	route.SetClock(clock)
	c := client{t: t, app: newApp(appDeps{
		Auth:             middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:        health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies:   []string{"127.0.0.0/8"},
		ExchangeCommands: route,
	})}
	get := func(path, bearer string) (int, string) {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", bearer)
		}
		resp, err := c.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 && resp.Header.Get("Content-Type") != "application/problem+json" {
			t.Fatalf("%s: content type %q", path, resp.Header.Get("Content-Type"))
		}
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: cache-control %q", path, resp.Header.Get("Cache-Control"))
		}
		return resp.StatusCode, string(raw)
	}

	status, body := get("/v1/exchange-commands/"+id.String(), "Bearer skymail-exchange-worker")
	var record struct {
		ID, Operation, Address string
		Version                int64
		ExpiresAt              time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(body), &record); status != 200 || err != nil || record.ID != id.String() || record.Operation != "add" ||
		record.Address != addr || record.Version != 1 || !record.ExpiresAt.Equal(now.Add(exchangecmd.CommandLifetime)) {
		t.Fatalf("%d %s", status, body)
	}
	// What the worker's decoder makes of it is the command's claim.
	var claim exchangecmd.Claim
	if err := json.Unmarshal([]byte(body), &claim); err != nil || claim != (exchangecmd.Claim{ID: id, Operation: exchangecmd.OperationAdd, Address: addr, Version: 1}) {
		t.Fatalf("%v %v", claim, err)
	}

	// A person's token (whatever its roles), core's, none: never the address.
	for bearer, want := range map[string]int{"Bearer " + subYK: 403, "Bearer core-erasure": 403, "": 401} {
		status, body := get("/v1/exchange-commands/"+id.String(), bearer)
		if status != want || strings.Contains(body, "@") {
			t.Fatalf("%q: %d %s", bearer, status, body)
		}
	}
	// Unknown, not a UUID: 404.
	for _, path := range []string{"/v1/exchange-commands/" + uuid.NewString(), "/v1/exchange-commands/1"} {
		if status, body := get(path, "Bearer skymail-exchange-worker"); status != 404 || !strings.Contains(body, "exchange_command_not_found") {
			t.Fatalf("%s: %d %s", path, status, body)
		}
	}
	// Taken back before it went out (superseded), or past its expiry: 410.
	if err := store.Cancel(ctx, subYK, addr); err != nil {
		t.Fatal(err)
	}
	if status, body := get("/v1/exchange-commands/"+id.String(), "Bearer skymail-exchange-worker"); status != 410 ||
		!strings.Contains(body, "exchange_command_gone") || strings.Contains(body, "@") {
		t.Fatalf("taken back: %d %s", status, body)
	}
	const later = "kayit.suresi@yildizskylab.com"
	if _, err := store.AssignMember(ctx, subYK, later, subPlain2, addresses.Membership{Found: true, Member: true, Enabled: true}, now); err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT id FROM exchange_commands WHERE address = $1`, later).Scan(&id); err != nil {
		t.Fatal(err)
	}
	now = now.Add(exchangecmd.CommandLifetime)
	if status, body := get("/v1/exchange-commands/"+id.String(), "Bearer skymail-exchange-worker"); status != 410 {
		t.Fatalf("expired: %d %s", status, body)
	}
}
