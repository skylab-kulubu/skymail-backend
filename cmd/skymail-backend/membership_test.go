package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/imageproxy"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
	"github.com/skylab-kulubu/skymail-backend/internal/signature"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// subPlain is a Member outside YK and DK: no SkyMail role, an address of
// their own (ticket 35).
const subPlain = "77777777-7777-4777-8777-777777777777"

func init() { rolesOf[subPlain] = []string{} }

// The whole app on a fresh database, with core's fake: every route, as
// production mounts them (Graph left out: the routes here never reach it).
func fullApp(t *testing.T, now func() time.Time) (client, *addresses.Store) {
	t.Helper()
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	store := addresses.NewStore(db.Pool)
	mailStore := mail.NewStore(db.Pool)
	members := &fakeMembers{said: map[string]core.Member{subPlain: coreMember, subYK: coreYK}}
	app := newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Addresses:      handlers.NewAddresses(store, now).WithMembers(members),
		Mail:           handlers.NewMail(mailStore, nil, addresses.Mailbox, imageproxy.New(), now),
		Send:           handlers.NewSend(send.NewService(send.NewStore(db.Pool), nil, addresses.Mailbox, send.DefaultLimits(), now), mailStore),
		Signatures:     handlers.NewSignatures(signature.NewStore(db.Pool), now),
	})
	return client{t: t, app: app}, store
}

// The club e-mail decision (ticket 35): the active address, not
// skymail:use, opens "Benim postalarım"; releasing it closes it at once,
// whatever the token still says.
func TestAMemberWithoutARoleReadsTheirOwnMail(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	c, _ := fullApp(t, func() time.Time { return now })
	const addr = "duz.uye@yildizskylab.com"
	own := []string{"/v1/me/threads", "/v1/me/counts", "/v1/me/search?q=x", "/v1/me/drafts", "/v1/me/sends", "/v1/me/signature"}

	if status, body := c.do("GET", "/v1/me", subPlain, ""); status != 200 || !strings.Contains(body, `"roles":[]`) {
		t.Fatalf("/v1/me: %d %s", status, body)
	}
	for _, path := range own {
		if status, body := c.do("GET", path, subPlain, ""); status != 403 || !strings.Contains(body, "mail.no_active_address") {
			t.Fatalf("no address yet, %s: %d %s", path, status, body)
		}
	}
	if status, body := c.do("POST", "/v1/addresses", subYK, `{"address": "`+addr+`", "owner_sub": "`+subPlain+`"}`); status != 201 {
		t.Fatalf("assign: %d %s", status, body)
	}
	// Pending: theirs, not open yet.
	if status, body := c.do("GET", "/v1/me/address", subPlain, ""); status != 200 || !strings.Contains(body, `"state":"pending"`) {
		t.Fatalf("pending: %d %s", status, body)
	}
	if status, _ := c.do("GET", "/v1/me/threads", subPlain, ""); status != 403 {
		t.Fatalf("pending opened the mail: %d", status)
	}
	if status, body := c.do("POST", "/v1/addresses/"+addr+"/confirm-exchange", subYK, ""); status != 200 {
		t.Fatalf("confirm: %d %s", status, body)
	}
	for _, path := range own {
		if status, body := c.do("GET", path, subPlain, ""); status != 200 {
			t.Fatalf("their own, %s: %d %s", path, status, body)
		}
	}
	// Their own and nothing more: the team's mailbox, the address list,
	// another person's view are YK's and DK's.
	for _, path := range []string{"/v1/team/threads", "/v1/team/counts", "/v1/team/drafts", "/v1/team/signature", "/v1/addresses",
		"/v1/addresses/exchange-plan", "/v1/people", "/v1/people/" + subYK + "/threads"} {
		if status, body := c.do("GET", path, subPlain, ""); status != 403 || !strings.Contains(body, "server.forbidden") {
			t.Fatalf("%s: %d %s", path, status, body)
		}
	}
	if status, body := c.do("POST", "/v1/addresses/"+addr+"/release", subYK, ""); status != 200 {
		t.Fatalf("release: %d %s", status, body)
	}
	for _, path := range own {
		if status, body := c.do("GET", path, subPlain, ""); status != 403 || !strings.Contains(body, "mail.no_active_address") {
			t.Fatalf("released, %s: %d %s", path, status, body)
		}
	}
	if status, body := c.do("GET", "/v1/me/address", subPlain, ""); status != 404 || !strings.Contains(body, "address.not_assigned") {
		t.Fatalf("released address: %d %s", status, body)
	}
}

// Every /v1 route mounted: a token without a role and without an address
// gets nothing but who they are and that they have no address. A route
// added later without its guard fails here.
func TestEveryRouteNeedsARoleOrAnAddress(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	c, _ := fullApp(t, func() time.Time { return now })
	open := map[string]bool{"GET /v1/me": true, "GET /v1/me/address": true}
	fill := strings.NewReplacer(":address", "kagan.kivanc@yildizskylab.com", ":sub", subYK, ":aid", "x", ":action", "read",
		":id", "1", ":n", "0", "*", "x")
	tried := 0
	for _, r := range c.app.GetRoutes(true) {
		if !strings.HasPrefix(r.Path, "/v1/") || r.Path == "/v1/metrics" || r.Method == "HEAD" {
			continue
		}
		tried++
		path := fill.Replace(r.Path)
		status, body := c.do(r.Method, path, subNoRole, `{}`)
		key := r.Method + " " + r.Path
		switch {
		case open[key]:
			if status != 200 && status != 404 {
				t.Errorf("%s: %d %s", key, status, body)
			}
		case status != 403:
			t.Errorf("%s (%s) without a role or an address: %d %s", key, path, status, body)
		}
		if status, _ := c.do(r.Method, path, "", `{}`); status != 401 {
			t.Errorf("%s without a token: %d", key, status)
		}
	}
	if tried < 60 {
		t.Fatalf("only %d routes tried", tried)
	}
}
