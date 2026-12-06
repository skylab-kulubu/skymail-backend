package main

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangesync"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/pilot"
)

// The pilot gate (hub ticket 26) narrows the people's /v1 and nothing else:
// the service accounts' routes (core's Erasure command, the Exchange
// worker's claim check) and /v1/metrics never pass it, and a listed person
// still needs the role a route asks for. No database: every answer below
// comes before a store is asked.
func TestPilotLeavesServiceRoutesAndRolesAlone(t *testing.T) {
	// Listed: a person with skymail:use only and one with no SkyMail role.
	// Not listed: YK (skymail:manage).
	gate, err := pilot.FromEnv(func(k string) string {
		if k == pilot.EnvSubjects {
			return subUse + "," + subNoRole
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	c := client{t: t, app: newApp(appDeps{
		Auth:             middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:        health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies:   []string{"127.0.0.0/8"},
		Pilot:            gate,
		Addresses:        handlers.NewAddresses(addresses.NewStore(nil), time.Now),
		AccountErasure:   handlers.NewAccountErasure(erasure.NewService(nil, nil, nil, time.Now, zerolog.Nop()), erasureTokens{}),
		ExchangeCommands: handlers.NewExchangeCommands(exchangesync.NewClaims(nil, time.Now), workerTokens{}),
	})}
	raw := func(method, path, authorization, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		resp, err := c.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	want := func(what string, status int, body string, wantStatus int, code string) {
		t.Helper()
		if status != wantStatus || !strings.Contains(body, code) || strings.Contains(body, "pilot.closed") {
			t.Errorf("%s: %d %s, want %d %s (not pilot.closed)", what, status, body, wantStatus, code)
		}
	}

	// core's Erasure command: its own token check answers, not the gate.
	request := uuid.NewString()
	status, body := raw("PUT", "/v1/account-erasures/"+request, "Bearer core-erasure", "{}")
	want("erasure, core-erasure, bad command", status, body, 400, "invalid_erasure_command")
	status, body = raw("PUT", "/v1/account-erasures/"+request, bearer(t, subYK), "{}")
	want("erasure, a person's token", status, body, 403, "erasure_forbidden")

	// The Exchange worker's claim check: the same.
	status, body = raw("GET", "/v1/exchange-commands/1", "Bearer skymail-exchange-worker", "")
	want("exchange command, worker", status, body, 404, "exchange_command_not_found")
	status, body = raw("GET", "/v1/exchange-commands/1", bearer(t, subYK), "")
	want("exchange command, a person's token", status, body, 403, "exchange_command_forbidden")

	// A listed person without the role a route asks for: the role answers.
	for _, sub := range []string{subUse, subNoRole} {
		status, body = c.do("GET", "/v1/addresses", sub, "")
		want("listed "+sub+" GET /v1/addresses", status, body, 403, "server.forbidden")
		status, body = c.do("POST", "/v1/addresses", sub, `{"address":"a.b@yildizskylab.com","owner_sub":"`+subMember+`"}`)
		want("listed "+sub+" POST /v1/addresses", status, body, 403, "server.forbidden")
	}
	// YK, not listed: the gate answers before the role would let it in.
	if status, body = c.do("GET", "/v1/addresses", subYK, ""); status != 403 || !strings.Contains(body, "pilot.closed") {
		t.Errorf("unlisted YK: %d %s, want 403 pilot.closed", status, body)
	}

	// /v1/metrics: no token, no gate; only the one person refused is counted.
	status, body = raw("GET", "/v1/metrics", "", "")
	if status != 200 || !strings.Contains(body, "skymail_pilot_subjects 2\n") || !strings.Contains(body, "skymail_pilot_refused_total 1\n") {
		t.Fatalf("metrics: %d %s", status, body)
	}
}

// An address manager off the list (skymail:addresses: ADMIN, YK) keeps the
// club addresses' management during the pilot, and nothing else: /v1/me says
// skymail:addresses alone, /v1/me/address says none, the address routes pass
// the gate, every mail route is pilot.closed. YK without skymail:addresses
// (before Keycloak's seed) stays refused. No database: each answer below
// comes before a store is asked.
func TestPilotLeavesAddressManagementToAddressManagers(t *testing.T) {
	const ykAll = "99999999-9999-4999-8999-999999999999" // YK with skymail:addresses, off the list
	rolesOf[ykAll] = []string{middlewares.RoleUse, middlewares.RoleManage, middlewares.RoleAddresses}
	t.Cleanup(func() { delete(rolesOf, ykAll) })
	gate, err := pilot.FromEnv(func(k string) string {
		if k == pilot.EnvSubjects {
			return subUse
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	c := client{t: t, app: newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Pilot:          gate,
		Addresses:      handlers.NewAddresses(addresses.NewStore(nil), time.Now),
	})}
	for _, sub := range []string{subAdmin, ykAll} {
		if status, body := c.do("GET", "/v1/me", sub, ""); status != 200 || !strings.Contains(body, `"roles":["skymail:addresses"]`) {
			t.Errorf("%s /v1/me: %d %s", sub, status, body)
		}
		if status, body := c.do("GET", "/v1/me/address", sub, ""); status != 404 || !strings.Contains(body, "address.not_assigned") {
			t.Errorf("%s /v1/me/address: %d %s", sub, status, body)
		}
		// The handler answers (a bad body), not the gate.
		for _, path := range []string{"/v1/addresses", "/v1/addresses/suggestions", "/V1/Addresses/", "/v1/team/reassign"} {
			if status, body := c.do("POST", path, sub, "not json"); status == 403 || strings.Contains(body, "pilot.closed") {
				t.Errorf("%s POST %s: %d %s", sub, path, status, body)
			}
		}
		for _, r := range []struct{ method, path string }{
			{"GET", "/v1/team/threads"}, {"GET", "/v1/me/threads"}, {"GET", "/v1/people"}, {"GET", "/v1/team/signature"},
			{"GET", "/v1/audit/mail-access"}, {"POST", "/v1/team/messages"}, {"POST", "/v1/team/reassign/x/revoke"},
			{"GET", "/v1/addressesx"}, {"GET", "/v1/members/other"}, {"DELETE", "/v1/members"},
		} {
			if status, body := c.do(r.method, r.path, sub, ""); status != 403 || !strings.Contains(body, "pilot.closed") {
				t.Errorf("%s %s %s: %d %s, want 403 pilot.closed", sub, r.method, r.path, status, body)
			}
		}
	}
	// YK without skymail:addresses: refused, the address list included.
	if status, body := c.do("GET", "/v1/me", subYK, ""); status != 403 || !strings.Contains(body, "pilot.closed") {
		t.Errorf("YK without skymail:addresses /v1/me: %d %s", status, body)
	}
	if status, body := c.do("POST", "/v1/addresses", subYK, "not json"); status != 403 || !strings.Contains(body, "pilot.closed") {
		t.Errorf("YK without skymail:addresses POST /v1/addresses: %d %s", status, body)
	}
	// A listed person keeps their roles as they are.
	if status, body := c.do("GET", "/v1/me", subUse, ""); status != 200 || !strings.Contains(body, `"roles":["skymail:use"]`) {
		t.Errorf("listed /v1/me: %d %s", status, body)
	}
}
