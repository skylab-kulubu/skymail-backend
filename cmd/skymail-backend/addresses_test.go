package main

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/oidc/oidctest"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// The people of these tests, by what their token carries.
const (
	subYK     = "11111111-1111-4111-8111-111111111111" // skymail:use + skymail:manage
	subUse    = "22222222-2222-4222-8222-222222222222" // skymail:use only
	subDK     = "33333333-3333-4333-8333-333333333333" // skymail:read
	subNoRole = "44444444-4444-4444-8444-444444444444" // a live token, no SkyMail role
	subMember = "55555555-5555-4555-8555-555555555555" // a YK member being given an address
	subAdmin  = "88888888-8888-4888-8888-888888888888" // skymail:addresses alone: ADMIN, the addresses and no mail
)

var rolesOf = map[string][]string{
	subYK:     {middlewares.RoleUse, middlewares.RoleManage},
	subUse:    {middlewares.RoleUse},
	subDK:     {middlewares.RoleRead},
	subNoRole: {},
	subMember: {middlewares.RoleUse, middlewares.RoleManage},
	subAdmin:  {middlewares.RoleAddresses},
}

// fakeMembers is core's POST /v1/members/resolve: what it says of each
// person (found: false for anyone it does not list); down refuses as core
// does when Keycloak is down.
type fakeMembers struct {
	said  map[string]core.Member
	down  bool
	asked int
}

func (f *fakeMembers) Resolve(_ context.Context, subs []string) ([]core.Member, error) {
	f.asked++
	if f.down {
		return nil, &core.StatusError{Status: 503, Code: "members_directory_unavailable", RetryAfter: 30 * time.Second}
	}
	out := make([]core.Member, len(subs))
	for i, sub := range subs {
		out[i] = f.said[sub]
		out[i].Sub = sub
	}
	return out, nil
}

// ykMember is core's answer about a YK member, for the tests that give
// addresses through the store.
var ykMember = addresses.Membership{Found: true, Member: true, YK: true, Enabled: true}

var (
	coreYK     = core.Member{Found: true, Member: true, YK: true, Enabled: true}
	coreMember = core.Member{Found: true, Member: true, Enabled: true}
)

// bearer is an unsigned JWT for sub with its roles; fakeKeycloak accepts it
// as the real one accepts a token it signed.
// keycloak is the realm every test here shares: SkyMail verifies the tokens
// it signs locally, against its published keys, as it does the real realm's.
var keycloak = oidctest.StartRealm("e-skylab")

// bearer is the Authorization header of sub's token: signed by the realm,
// with their roles, for a person rolesOf lists; for anyone else a token
// Keycloak never issued (the realm's key did not sign it).
func bearer(t *testing.T, sub string) string {
	t.Helper()
	roles := []any{}
	for _, r := range rolesOf[sub] {
		roles = append(roles, r)
	}
	claims := map[string]any{"sub": sub, "aud": "skymail", "azp": "skymail", "name": "Test",
		"resource_access": map[string]any{"skymail": map[string]any{"roles": roles}}}
	if _, ok := rolesOf[sub]; !ok {
		return "Bearer " + keycloak.Forged(t, claims)
	}
	return "Bearer " + keycloak.Token(t, claims)
}

// fakeKeycloak is the shared realm's URL (KEYCLOAK_REALM_URL): its tokens'
// iss, and where SkyMail reads its keys.
func fakeKeycloak(t *testing.T) string {
	t.Helper()
	return keycloak.URL
}

type client struct {
	t   *testing.T
	app *fiber.App
}

func (c client) do(method, path, sub, body string) (int, string) {
	c.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if sub != "" {
		req.Header.Set("Authorization", bearer(c.t, sub))
	}
	resp, err := c.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
	if err != nil {
		c.t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestAddressRoutes(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	store := addresses.NewStore(db.Pool)
	members := &fakeMembers{said: map[string]core.Member{subMember: coreYK, subUse: coreYK, subYK: coreYK}}
	app := newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Addresses:      handlers.NewAddresses(store, func() time.Time { return now }).WithMembers(members),
	})
	c := client{t: t, app: app}
	assign := `{"address": " Kagan.Kivanc@yildizskylab.com ", "owner_sub": "` + subMember + `"}`

	t.Run("who may do what", func(t *testing.T) {
		writes := []struct{ method, path, body string }{
			{"POST", "/v1/addresses", assign},
			{"POST", "/v1/addresses/suggestions", `{"given_name": "Kağan", "family_name": "Kıvanç"}`},
			{"POST", "/v1/addresses/kagan.kivanc@yildizskylab.com/confirm-exchange", ""},
			{"POST", "/v1/addresses/kagan.kivanc@yildizskylab.com/release", ""},
			{"POST", "/v1/addresses/kagan.kivanc@yildizskylab.com/request-removal", ""},
			{"POST", "/v1/addresses/kagan.kivanc@yildizskylab.com/confirm-removed", ""},
			{"POST", "/v1/addresses/kagan.kivanc@yildizskylab.com/exchange-retry", ""},
			{"DELETE", "/v1/addresses/kagan.kivanc@yildizskylab.com", ""},
			{"POST", "/v1/addresses/kagan.kivanc@yildizskylab.com/release-question", `{"answer": "keep"}`},
		}
		for _, r := range writes {
			for _, sub := range []string{subUse, subDK, subNoRole} {
				if status, body := c.do(r.method, r.path, sub, r.body); status != 403 || !strings.Contains(body, "server.forbidden") {
					t.Errorf("%s %s as %s: %d %s", r.method, r.path, sub, status, body)
				}
			}
			if status, _ := c.do(r.method, r.path, "", r.body); status != 401 {
				t.Errorf("%s %s without a token: %d", r.method, r.path, status)
			}
		}
		// The list and the plan: YK, ADMIN (skymail:addresses) and DK
		// (read-only); not use alone, not without a role.
		for _, path := range []string{"/v1/addresses", "/v1/addresses/exchange-plan"} {
			for sub, want := range map[string]int{subYK: 200, subAdmin: 200, subDK: 200, subUse: 403, subNoRole: 403} {
				if status, _ := c.do("GET", path, sub, ""); status != want {
					t.Errorf("GET %s as %s: %d, want %d", path, sub, status, want)
				}
			}
		}
		// My address: anyone's own, a role or none (any Member may have
		// one); none yet is 404.
		for _, sub := range []string{subUse, subYK, subDK, subNoRole} {
			if status, body := c.do("GET", "/v1/me/address", sub, ""); status != 404 || !strings.Contains(body, "address.not_assigned") || !strings.Contains(body, "Adresin henüz atanmadı.") {
				t.Errorf("GET /v1/me/address as %s: %d %s", sub, status, body)
			}
		}
		if status, _ := c.do("GET", "/v1/me/address", "", ""); status != 401 {
			t.Errorf("GET /v1/me/address without a token: %d", status)
		}
		if members.asked != 0 {
			t.Errorf("core was asked %d times for refused requests", members.asked)
		}
	})

	t.Run("the flow over HTTP", func(t *testing.T) {
		status, body := c.do("POST", "/v1/addresses", subYK, assign)
		if status != 201 || !strings.Contains(body, `"address":"kagan.kivanc@yildizskylab.com"`) || !strings.Contains(body, `"state":"pending"`) || !strings.Contains(body, `"assigned_by":"`+subYK+`"`) {
			t.Fatalf("assign: %d %s", status, body)
		}
		if status, body := c.do("POST", "/v1/addresses", subYK, assign); status != 409 || !strings.Contains(body, "address.taken") {
			t.Fatalf("assign twice: %d %s", status, body)
		}
		status, body = c.do("GET", "/v1/addresses/exchange-plan", subYK, "")
		if status != 200 || !strings.Contains(body, `"mailbox":"info@yildizskylab.com"`) || !strings.Contains(body, `"exchange_mode":"manual"`) || !strings.Contains(body, `"add":[{"address":"kagan.kivanc@yildizskylab.com"`) || !strings.Contains(body, `"remove":[]`) {
			t.Fatalf("plan: %d %s", status, body)
		}
		if status, body := c.do("GET", "/v1/me/address", subMember, ""); status != 200 || !strings.Contains(body, `"state":"pending"`) {
			t.Fatalf("mine, pending: %d %s", status, body)
		}
		// EXCHANGE_ALIAS_MODE=manual (the default): no command, no exchange
		// state, no retry.
		if status, body := c.do("GET", "/v1/addresses", subYK, ""); status != 200 || !strings.Contains(body, `"exchange":null`) {
			t.Fatalf("list in manual mode: %d %s", status, body)
		}
		if status, body := c.do("POST", "/v1/addresses/kagan.kivanc@yildizskylab.com/exchange-retry", subYK, ""); status != 409 || !strings.Contains(body, "address.exchange_manual") {
			t.Fatalf("retry in manual mode: %d %s", status, body)
		}
		var commands int
		if err := db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM exchange_commands`).Scan(&commands); err != nil || commands != 0 {
			t.Fatalf("commands in manual mode: %d %v", commands, err)
		}
		// The @ as the client may encode it.
		if status, body := c.do("POST", "/v1/addresses/kagan.kivanc%40yildizskylab.com/confirm-exchange", subYK, ""); status != 200 || !strings.Contains(body, `"state":"active"`) {
			t.Fatalf("confirm: %d %s", status, body)
		}
		if status, body := c.do("POST", "/v1/addresses/kagan.kivanc@yildizskylab.com/confirm-exchange", subYK, ""); status != 409 || !strings.Contains(body, "address.wrong_state") || !strings.Contains(body, `"state":"active"`) {
			t.Fatalf("confirm twice: %d %s", status, body)
		}
		if status, body := c.do("GET", "/v1/addresses?state=active", subDK, ""); status != 200 || !strings.Contains(body, "kagan.kivanc@yildizskylab.com") {
			t.Fatalf("DK list: %d %s", status, body)
		}
		if status, body := c.do("GET", "/v1/addresses?state=pending", subYK, ""); status != 200 || body != "[]" {
			t.Fatalf("filter: %d %s", status, body)
		}
		if status, body := c.do("GET", "/v1/addresses?state=active,nope", subYK, ""); status != 400 || !strings.Contains(body, "address.bad_state_filter") {
			t.Fatalf("bad filter: %d %s", status, body)
		}
		status, body = c.do("POST", "/v1/addresses/suggestions", subYK, `{"given_name": "Kağan", "family_name": "Kıvanç"}`)
		if status != 200 || !strings.Contains(body, `{"address":"kagan.kivanc@yildizskylab.com","available":false,"reason":"address.taken"}`) {
			t.Fatalf("suggestion: %d %s", status, body)
		}
		if status, body := c.do("POST", "/v1/addresses/kagan.kivanc@yildizskylab.com/release", subYK, ""); status != 200 || !strings.Contains(body, `"state":"released"`) || !strings.Contains(body, `"quarantine_until":"2027-12-03T12:00:00Z"`) {
			t.Fatalf("release: %d %s", status, body)
		}
		other := `{"address": "kagan.kivanc@yildizskylab.com", "owner_sub": "` + subUse + `"}`
		if status, body := c.do("POST", "/v1/addresses", subYK, other); status != 409 || !strings.Contains(body, "address.quarantined") || !strings.Contains(body, "2027-12-03T12:00:00Z") {
			t.Fatalf("someone else in quarantine: %d %s", status, body)
		}
		status, body = c.do("POST", "/v1/addresses/suggestions", subYK, `{"given_name": "Kağan", "family_name": "Kıvanç", "owner_sub": "`+subMember+`"}`)
		if status != 200 || !strings.Contains(body, `{"address":"kagan.kivanc@yildizskylab.com","available":true}`) {
			t.Fatalf("suggestion for the person who had it: %d %s", status, body)
		}
		if status, body := c.do("POST", "/v1/addresses/kagan.kivanc@yildizskylab.com/request-removal", subYK, ""); status != 200 || !strings.Contains(body, `"removal_requested_by":"`+subYK+`"`) {
			t.Fatalf("request removal: %d %s", status, body)
		}
		if status, body := c.do("GET", "/v1/addresses/exchange-plan", subYK, ""); status != 200 || !strings.Contains(body, `"remove":[{"address":"kagan.kivanc@yildizskylab.com","state":"released"`) {
			t.Fatalf("plan to remove: %d %s", status, body)
		}
		if status, body := c.do("POST", "/v1/addresses/kagan.kivanc@yildizskylab.com/confirm-removed", subYK, ""); status != 200 || !strings.Contains(body, `"state":"removed"`) {
			t.Fatalf("confirm removed: %d %s", status, body)
		}
	})

	t.Run("cancel", func(t *testing.T) {
		// ADMIN (skymail:addresses alone) gives and cancels as YK does, each
		// written to the audit log under ADMIN's name.
		body := `{"address": "yazim.hatasi@yildizskylab.com", "owner_sub": "` + subUse + `"}`
		if status, resp := c.do("POST", "/v1/addresses", subAdmin, body); status != 201 || !strings.Contains(resp, `"assigned_by":"`+subAdmin+`"`) {
			t.Fatalf("assign: %d %s", status, resp)
		}
		if status, resp := c.do("DELETE", "/v1/addresses/yazim.hatasi@yildizskylab.com", subAdmin, ""); status != 204 {
			t.Fatalf("cancel: %d %s", status, resp)
		}
		for _, action := range []string{addresses.ActionAssigned, addresses.ActionCancelled} {
			var n int
			if err := db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = $1 AND actor_sub = $2 AND target = $3`,
				action, subAdmin, "yazim.hatasi@yildizskylab.com").Scan(&n); err != nil || n != 1 {
				t.Fatalf("%s by ADMIN in the audit log: %d %v", action, n, err)
			}
		}
		if status, resp := c.do("DELETE", "/v1/addresses/yazim.hatasi@yildizskylab.com", subYK, ""); status != 404 || !strings.Contains(resp, "address.not_found") {
			t.Fatalf("cancel twice: %d %s", status, resp)
		}
	})

	t.Run("bad requests", func(t *testing.T) {
		for body, code := range map[string]string{
			`not json`: "address.bad_request",
			`{"address": "a.b@yildizskylab.com", "owner_sub": "not-a-uuid"}`:         "address.bad_request",
			`{"address": "info@yildizskylab.com", "owner_sub": "` + subUse + `"}`:    "address.reserved",
			`{"address": "a.b@gmail.com", "owner_sub": "` + subUse + `"}`:            "address.invalid",
			`{"address": "kağan.b@yildizskylab.com", "owner_sub": "` + subUse + `"}`: "address.invalid",
		} {
			if status, resp := c.do("POST", "/v1/addresses", subYK, body); status != 400 || !strings.Contains(resp, code) {
				t.Errorf("%s: %d %s, want %s", body, status, resp, code)
			}
		}
		if status, resp := c.do("POST", "/v1/addresses/a.b@gmail.com/release", subYK, ""); status != 400 || !strings.Contains(resp, "address.invalid") {
			t.Errorf("path on another domain: %d %s", status, resp)
		}
		if status, resp := c.do("POST", "/v1/addresses/suggestions", subYK, `{"given_name": "`+strings.Repeat("a", 201)+`", "family_name": "b"}`); status != 400 || !strings.Contains(resp, "address.bad_suggestion_request") {
			t.Errorf("long name: %d %s", status, resp)
		}
	})

	t.Run("a Member, in YK or not, may be given one; anyone else not; core down assigns nothing", func(t *testing.T) {
		const (
			plain    = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1"
			outsider = "b2b2b2b2-b2b2-4b2b-8b2b-b2b2b2b2b2b2"
			off      = "c3c3c3c3-c3c3-4c3c-8c3c-c3c3c3c3c3c3"
			erasing  = "d4d4d4d4-d4d4-4d4d-8d4d-d4d4d4d4d4d4"
			unknown  = "e5e5e5e5-e5e5-4e5e-8e5e-e5e5e5e5e5e5"
		)
		members.said[plain] = coreMember
		members.said[outsider] = core.Member{Found: true, Enabled: true}
		members.said[off] = core.Member{Found: true, Member: true}
		members.said[erasing] = core.Member{Found: true, Erasing: true}
		body := func(address, owner string) string {
			return `{"address": "` + address + `", "owner_sub": "` + owner + `"}`
		}
		for owner, reason := range map[string]string{outsider: "not_a_member", off: "disabled", erasing: "erasing", unknown: "account_gone",
			addresses.ErasedOwner: "account_gone"} {
			status, resp := c.do("POST", "/v1/addresses", subYK, body("olmaz.kisi@yildizskylab.com", owner))
			if status != 422 || !strings.Contains(resp, "address.not_a_member") || !strings.Contains(resp, `"reason":"`+reason+`"`) {
				t.Errorf("%s: %d %s", owner, status, resp)
			}
		}
		members.down = true
		status, resp := c.do("POST", "/v1/addresses", subYK, body("cekirdek.yok@yildizskylab.com", plain))
		if status != 503 || !strings.Contains(resp, "address.membership_unavailable") {
			t.Fatalf("core down: %d %s", status, resp)
		}
		members.down = false
		if found, _ := store.Lookup(context.Background(), []string{"olmaz.kisi@yildizskylab.com", "cekirdek.yok@yildizskylab.com"}); len(found) != 0 {
			t.Fatalf("assigned anyway: %+v", found)
		}
		status, resp = c.do("POST", "/v1/addresses", subYK, body("yk.disi.uye@yildizskylab.com", plain))
		if status != 201 || !strings.Contains(resp, `"in_yk":false`) || !strings.Contains(resp, `"release_question":null`) {
			t.Fatalf("a Member outside YK: %d %s", status, resp)
		}
		// SkyMail's own refusals come first: core is not asked about an
		// assignment that cannot happen.
		asked := members.asked
		for b, code := range map[string]string{
			body("yk.disi.uye@yildizskylab.com", outsider): "address.taken",
			body("kagan.kivanc@yildizskylab.com", plain):   "address.quarantined",
			body("ikinci.adres@yildizskylab.com", plain):   "address.owner_has_address",
		} {
			if status, resp := c.do("POST", "/v1/addresses", subYK, b); status != 409 || !strings.Contains(resp, code) {
				t.Errorf("%s: %d %s", b, status, resp)
			}
		}
		if members.asked != asked {
			t.Fatalf("core asked %d times for refused assignments", members.asked-asked)
		}
		// The confirmation asks core again: down, it waits; no longer a
		// Member, it is refused (YK cancels); the address stays pending.
		confirm := "/v1/addresses/yk.disi.uye@yildizskylab.com/confirm-exchange"
		members.down = true
		if status, resp := c.do("POST", confirm, subYK, ""); status != 503 || !strings.Contains(resp, "address.membership_unavailable") {
			t.Fatalf("confirm, core down: %d %s", status, resp)
		}
		members.down = false
		members.said[plain] = core.Member{Found: true, Enabled: true}
		if status, resp := c.do("POST", confirm, subYK, ""); status != 422 || !strings.Contains(resp, `"reason":"not_a_member"`) {
			t.Fatalf("confirm, no longer a Member: %d %s", status, resp)
		}
		if found, _ := store.Lookup(context.Background(), []string{"yk.disi.uye@yildizskylab.com"}); found["yk.disi.uye@yildizskylab.com"].State != addresses.StatePending {
			t.Fatalf("not pending: %+v", found)
		}
		members.said[plain] = coreYK
		if status, resp := c.do("POST", confirm, subYK, ""); status != 200 || !strings.Contains(resp, `"state":"active"`) || !strings.Contains(resp, `"in_yk":true`) {
			t.Fatalf("confirm: %d %s", status, resp)
		}
		// Without core (no CORE_URL) nobody is given an address.
		noCore := newApp(appDeps{
			Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
			Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
			TrustedProxies: []string{"127.0.0.0/8"},
			Addresses:      handlers.NewAddresses(store, func() time.Time { return now }),
		})
		if status, resp := (client{t: t, app: noCore}).do("POST", "/v1/addresses", subYK, body("cekirdeksiz@yildizskylab.com", outsider)); status != 503 || !strings.Contains(resp, "address.membership_unavailable") {
			t.Fatalf("no core: %d %s", status, resp)
		}
	})

	t.Run("left YK: the question in the list, answered by YK only", func(t *testing.T) {
		const (
			leaver = "f6f6f6f6-f6f6-4f6f-8f6f-f6f6f6f6f6f6"
			addr   = "yk.den.ayrilan@yildizskylab.com"
		)
		members.said[leaver] = coreYK
		if status, resp := c.do("POST", "/v1/addresses", subYK, `{"address": "`+addr+`", "owner_sub": "`+leaver+`"}`); status != 201 {
			t.Fatalf("assign: %d %s", status, resp)
		}
		if status, resp := c.do("POST", "/v1/addresses/"+addr+"/confirm-exchange", subYK, ""); status != 200 {
			t.Fatalf("confirm: %d %s", status, resp)
		}
		path := "/v1/addresses/" + addr + "/release-question"
		if status, resp := c.do("POST", path, subYK, `{"answer": "keep"}`); status != 409 || !strings.Contains(resp, "address.no_release_question") {
			t.Fatalf("no question yet: %d %s", status, resp)
		}
		if _, err := store.ApplyMembership(context.Background(), addresses.Owner{Address: addr, Sub: leaver},
			addresses.Membership{Found: true, Member: true, Enabled: true}, now.Add(24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{"?release_question=open", "?in_yk=false", "?in_yk=false&release_question=open&state=active"} {
			status, resp := c.do("GET", "/v1/addresses"+q, subDK, "")
			if status != 200 || !strings.Contains(resp, `"address":"`+addr+`"`) || !strings.Contains(resp, `"release_question":{"id":`) ||
				strings.Contains(resp, "kagan.kivanc@") {
				t.Fatalf("%s: %d %s", q, status, resp)
			}
		}
		for _, q := range []string{"?in_yk=maybe", "?release_question=closed"} {
			if status, resp := c.do("GET", "/v1/addresses"+q, subYK, ""); status != 400 || !strings.Contains(resp, "address.bad_filter") {
				t.Fatalf("%s: %d %s", q, status, resp)
			}
		}
		for _, b := range []string{``, `{"answer": "maybe"}`, `{}`} {
			if status, resp := c.do("POST", path, subYK, b); status != 400 || !strings.Contains(resp, "address.bad_answer") {
				t.Fatalf("%q: %d %s", b, status, resp)
			}
		}
		// DK sees it, never answers it.
		if status, _ := c.do("POST", path, subDK, `{"answer": "release"}`); status != 403 {
			t.Fatalf("DK answered: %d", status)
		}
		status, resp := c.do("POST", path, subYK, `{"answer": "keep"}`)
		if status != 200 || !strings.Contains(resp, `"state":"active"`) || !strings.Contains(resp, `"release_question":null`) {
			t.Fatalf("keep: %d %s", status, resp)
		}
		if status, resp := c.do("POST", path, subYK, `{"answer": "release"}`); status != 409 || !strings.Contains(resp, "address.no_release_question") {
			t.Fatalf("answered twice: %d %s", status, resp)
		}
		if status, resp := c.do("GET", "/v1/addresses?release_question=open", subYK, ""); status != 200 || strings.Contains(resp, addr) {
			t.Fatalf("still waiting: %d %s", status, resp)
		}
	})

	t.Run("the API document lists the routes", func(t *testing.T) {
		_, body := c.do("GET", "/docs/openapi.json", "", "")
		for _, path := range []string{`"/v1/addresses"`, `"/v1/addresses/{address}/release"`, `"/v1/addresses/exchange-plan"`, `"/v1/me/address"`,
			`"/v1/addresses/{address}/release-question"`, `"/v1/addresses/{address}/exchange-retry"`} {
			if !strings.Contains(body, path) {
				t.Errorf("missing %s", path)
			}
		}
	})
}
