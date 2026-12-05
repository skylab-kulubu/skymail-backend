package main

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/clubemail"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangesync"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/imageproxy"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/mailnotify"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
	"github.com/skylab-kulubu/skymail-backend/internal/signature"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// subPlain and subPlain2 are Members outside YK and DK: no SkyMail role, an
// address of their own (ticket 35).
const (
	subPlain  = "77777777-7777-4777-8777-777777777777"
	subPlain2 = "78787878-7878-4787-8787-787878787878"
)

func init() {
	rolesOf[subPlain] = []string{}
	rolesOf[subPlain2] = []string{}
}

// The whole app on a fresh database, with core's fake: every route, as
// production mounts them (Graph left out: the routes here never reach it).
func fullApp(t *testing.T, now func() time.Time) (client, *addresses.Store) {
	c, store, _ := fullAppWith(t, now)
	return c, store
}

// fullAppWith is fullApp with its database and core's fake.
func fullAppWith(t *testing.T, now func() time.Time) (client, *addresses.Store, testpostgres.Database) {
	t.Helper()
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	store := addresses.NewStore(db.Pool)
	mailStore := mail.NewStore(db.Pool)
	members := &fakeMembers{said: map[string]core.Member{subPlain: coreMember, subPlain2: coreMember, subYK: coreYK}}
	app := newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Addresses:      handlers.NewAddresses(store, now).WithMembers(members),
		Mail:           handlers.NewMail(mailStore, nil, addresses.Mailbox, imageproxy.New(), now),
		Send:           handlers.NewSend(send.NewService(send.NewStore(db.Pool), nil, addresses.Mailbox, send.DefaultLimits(), now), mailStore),
		Signatures:     handlers.NewSignatures(signature.NewStore(db.Pool), now),
		Preferences:    handlers.NewPreferences(mailnotify.NewStore(db.Pool), now),
		// SKYMAIL_CLUB_EMAIL_SYNC=off: the outbox fills, nothing is called.
		ClubEmailMetrics: clubemail.NewMetrics(clubemail.ModeOff, db.Pool, now),
		// core's Erasure command: a person's token is refused (403) like
		// everywhere else without a role.
		AccountErasure: handlers.NewAccountErasure(erasure.NewService(db.Pool, members, nil, now, zerolog.Nop()), erasureTokens{}),
		// The Exchange worker's claim check: a person's token is refused
		// (403) as well.
		ExchangeCommands: handlers.NewExchangeCommands(exchangesync.NewClaims(db.Pool, now), workerTokens{}),
	})
	return client{t: t, app: app}, store, db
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

// sweepRoutes calls every /v1 route mounted (but the metrics) as sub with
// a body of {} and hands check its status and body.
func sweepRoutes(t *testing.T, c client, sub string, check func(key, path string, status int, body string)) int {
	t.Helper()
	fill := strings.NewReplacer(":address", "kagan.kivanc@yildizskylab.com", ":sub", subYK, ":aid", "x", ":action", "read",
		":id", "1", ":n", "0", "*", "x")
	tried := 0
	for _, r := range c.app.GetRoutes(true) {
		if !strings.HasPrefix(r.Path, "/v1/") || r.Path == "/v1/metrics" || r.Method == "HEAD" {
			continue
		}
		tried++
		path := fill.Replace(r.Path)
		status, body := c.do(r.Method, path, sub, `{}`)
		check(r.Method+" "+r.Path, path, status, body)
	}
	return tried
}

// A Member with an active address and no role: their own "Benim
// postalarım" (/v1/me…) and nothing else; every other route is 403
// server.forbidden, the address notwithstanding.
func TestAnAddressOpensOnlyTheOwnersOwnRoutes(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	c, store := fullApp(t, func() time.Time { return now })
	ctx := context.Background()
	const addr = "duz.uye@yildizskylab.com"
	if _, err := store.AssignMember(ctx, subYK, addr, subPlain, addresses.Membership{Found: true, Member: true, Enabled: true}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConfirmMember(ctx, subYK, addr, subPlain, addresses.Membership{Found: true, Member: true, Enabled: true}, now); err != nil {
		t.Fatal(err)
	}
	if status, _ := c.do("GET", "/v1/me/threads", subPlain, ""); status != 200 {
		t.Fatalf("their own: %d", status)
	}
	tried := sweepRoutes(t, c, subPlain, func(key, path string, status int, body string) {
		if path == "/v1/me" || strings.HasPrefix(path, "/v1/me/") {
			return
		}
		// core's Erasure command answers in the contract's codes.
		if strings.HasPrefix(path, "/v1/account-erasures/") {
			if status != 403 || !strings.Contains(body, "erasure_forbidden") {
				t.Errorf("%s with an address and no role: %d %s", key, status, body)
			}
			return
		}
		// So does the Exchange worker's claim check.
		if strings.HasPrefix(path, "/v1/exchange-commands/") {
			if status != 403 || !strings.Contains(body, "exchange_command_forbidden") {
				t.Errorf("%s with an address and no role: %d %s", key, status, body)
			}
			return
		}
		if status != 403 || !strings.Contains(body, "server.forbidden") {
			t.Errorf("%s (%s) with an address and no role: %d %s", key, path, status, body)
		}
	})
	if tried < 60 {
		t.Fatalf("only %d routes tried", tried)
	}
}

// A draft is the person's, not the address's (the default of ticket 35):
// whoever is given the address after its quarantine sees none of it; the
// person sees it again with any address of theirs.
func TestDraftsStayWithThePerson(t *testing.T) {
	clock := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	c, store, db := fullAppWith(t, func() time.Time { return clock })
	ctx := context.Background()
	const (
		addr  = "taslakli.uye@yildizskylab.com"
		other = "baska.adres@yildizskylab.com"
	)
	give := func(address, owner string) {
		t.Helper()
		if status, body := c.do("POST", "/v1/addresses", subYK, `{"address": "`+address+`", "owner_sub": "`+owner+`"}`); status != 201 {
			t.Fatalf("assign %s: %d %s", address, status, body)
		}
		if status, body := c.do("POST", "/v1/addresses/"+address+"/confirm-exchange", subYK, ""); status != 200 && status != 409 {
			t.Fatalf("confirm %s: %d %s", address, status, body)
		}
	}
	give(addr, subPlain)
	var id int64
	if err := db.Pool.QueryRow(ctx, `INSERT INTO drafts (graph_id, owner_sub, from_address, kind, subject, created_at, updated_at)
		VALUES ('taslak-kisinin', $1, $2, 'new', 'Yarım kalan', $3, $3) RETURNING id`, subPlain, addr, clock).Scan(&id); err != nil {
		t.Fatal(err)
	}
	draftPath := "/v1/me/drafts/" + strconv.FormatInt(id, 10)
	if status, body := c.do("GET", "/v1/me/drafts", subPlain, ""); status != 200 || !strings.Contains(body, "Yarım kalan") {
		t.Fatalf("theirs: %d %s", status, body)
	}
	if status, body := c.do("POST", "/v1/addresses/"+addr+"/release", subYK, ""); status != 200 {
		t.Fatalf("release: %d %s", status, body)
	}
	clock = clock.AddDate(1, 0, 1)
	if _, err := store.EndQuarantines(ctx, clock); err != nil {
		t.Fatal(err)
	}
	// The address to someone else: none of the drafts is theirs.
	give(addr, subPlain2)
	if status, body := c.do("GET", "/v1/me/drafts", subPlain2, ""); status != 200 || !strings.Contains(body, `"items":[]`) {
		t.Fatalf("the new owner's list: %d %s", status, body)
	}
	if status, body := c.do("GET", draftPath, subPlain2, ""); status != 404 || !strings.Contains(body, "mail.draft_not_found") {
		t.Fatalf("the new owner opens it: %d %s", status, body)
	}
	// The person with another address: theirs again.
	give(other, subPlain)
	if status, body := c.do("GET", "/v1/me/drafts", subPlain, ""); status != 200 || !strings.Contains(body, "Yarım kalan") {
		t.Fatalf("back with another address: %d %s", status, body)
	}
}

// The club e-mail sync (ticket 32) on the Adresler list: an active address
// says how far it is written to its owner's account while the sync writes;
// off, it says nothing and its wait is no alarm.
func TestTheAddressListSaysHowFarTheAccountIs(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	c, store, db := fullAppWith(t, func() time.Time { return now })
	const addr = "hesap.durum@yildizskylab.com"
	if status, body := c.do("POST", "/v1/addresses", subYK, `{"address": "`+addr+`", "owner_sub": "`+subPlain+`"}`); status != 201 || !strings.Contains(body, `"account_sync":null`) {
		t.Fatalf("assign: %d %s", status, body)
	}
	// The sync off: nothing is said of the account (it would wait for ever).
	if status, body := c.do("POST", "/v1/addresses/"+addr+"/confirm-exchange", subYK, ""); status != 200 ||
		!strings.Contains(body, `"account_sync":null`) {
		t.Fatalf("confirm: %d %s", status, body)
	}
	status, body := c.do("GET", "/v1/metrics", "", "")
	if status != 200 || !strings.Contains(body, `skymail_club_email_sync_mode{mode="off"} 1`) || !strings.Contains(body, "skymail_club_email_sync_pending 1\n") ||
		strings.Contains(body, "skymail_club_email_sync_oldest_pending_seconds") {
		t.Fatalf("metrics off: %d %s", status, body)
	}
	// The sync on.
	store.WithAccountSync()
	if status, body := c.do("GET", "/v1/addresses?state=active", subYK, ""); status != 200 ||
		!strings.Contains(body, `"account_sync":{"state":"pending","error_class":null}`) {
		t.Fatalf("list: %d %s", status, body)
	}
	if _, err := db.Pool.Exec(context.Background(), `UPDATE club_email_sync SET last_error_class = 'address_taken' WHERE owner_sub = $1`, subPlain); err != nil {
		t.Fatal(err)
	}
	if status, body := c.do("GET", "/v1/addresses?state=active", subYK, ""); status != 200 ||
		!strings.Contains(body, `"account_sync":{"state":"failed","error_class":"address_taken"}`) {
		t.Fatalf("list: %d %s", status, body)
	}
	// The person sees it failed; why is YK's.
	if status, body := c.do("GET", "/v1/me/address", subPlain, ""); status != 200 || !strings.Contains(body, `"account_sync":{"state":"failed","error_class":null}`) {
		t.Fatalf("mine: %d %s", status, body)
	}
	status, body = c.do("GET", "/v1/metrics", "", "")
	if status != 200 || !strings.Contains(body, `skymail_club_email_sync_failing{class="address_taken"} 1`) || strings.Contains(body, addr) {
		t.Fatalf("metrics: %d %s", status, body)
	}
}
