package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/handlers"
	"github.com/skylab-kulubu/skymail-backend/internal/health"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// fakeMemberSearch is core's GET /v1/members: found answers every search,
// err refuses; asked are the searches it got.
type fakeMemberSearch struct {
	found []core.Found
	err   error
	asked []string
}

func (f *fakeMemberSearch) Search(_ context.Context, q string, limit int) ([]core.Found, error) {
	f.asked = append(f.asked, q+"|"+strconv.Itoa(limit))
	if f.err != nil {
		return nil, f.err
	}
	return f.found, nil
}

// fakeNameSource is core.Names: the names it has, by subject.
type fakeNameSource map[string]string

func (f fakeNameSource) Of(_ context.Context, subs []string) map[string]string {
	out := map[string]string{}
	for _, sub := range subs {
		if name, ok := f[sub]; ok {
			out[sub] = name
		}
	}
	return out
}

// withRetryAfter is a GET as sub: the status, Retry-After and body.
func withRetryAfter(c client, path, sub string) (int, string, string) {
	c.t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", bearer(c.t, sub))
	resp, err := c.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
	if err != nil {
		c.t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Retry-After"), string(raw)
}

func membersApp(t *testing.T, search handlers.MemberSearcher, names handlers.NameSource) (client, *addresses.Store) {
	t.Helper()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	return membersAppAt(t, search, names, &now)
}

// membersAppAt is membersApp on the clock *now.
func membersAppAt(t *testing.T, search handlers.MemberSearcher, names handlers.NameSource, now *time.Time) (client, *addresses.Store) {
	t.Helper()
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	store := addresses.NewStore(db.Pool)
	h := handlers.NewAddresses(store, func() time.Time { return *now }).
		WithMembers(&fakeMembers{said: map[string]core.Member{subMember: coreMember, subUse: coreYK}})
	if search != nil {
		h.WithSearch(search)
	}
	if names != nil {
		h.WithNames(names)
	}
	app := newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Addresses:      h,
	})
	return client{t: t, app: app}, store
}

// YK searches the Members by name to give an address to (ticket 25): core
// is asked with the search as typed (trimmed), each found Member comes with
// their names as core has them, whether they are in YK and their pending or
// active address. Only YK; a bad search never reaches core; core's
// refusals keep their Retry-After.
func TestMemberSearch(t *testing.T) {
	search := &fakeMemberSearch{found: []core.Found{
		{Sub: subMember, FirstName: "Ayşe", LastName: "Işık", SchoolEmail: "a***@std.yildiz.edu.tr"},
		{Sub: subUse, FirstName: "Ayşe  Nur", LastName: "Kıvanç", YK: true},
	}}
	c, _ := membersApp(t, search, nil)
	if status, body := c.do("POST", "/v1/addresses", subYK, `{"address": "ayse.isik@yildizskylab.com", "owner_sub": "`+subMember+`"}`); status != 201 {
		t.Fatalf("assign: %d %s", status, body)
	}

	for sub, want := range map[string]int{subUse: 403, subDK: 403, subNoRole: 403, "": 401} {
		if status, _ := c.do("GET", "/v1/members?q=Ay%C5%9Fe", sub, ""); status != want {
			t.Errorf("as %q: %d, want %d", sub, status, want)
		}
	}
	for _, query := range []string{"", "?q=", "?q=a", "?q=a+b", "?q=%2A%2A", "?q=" + strings.Repeat("ab+", 22), "?q=Ayse&limit=0", "?q=Ayse&limit=21", "?q=Ayse&limit=x", "?q=Ayse&limit=05"} {
		if status, body := c.do("GET", "/v1/members"+query, subYK, ""); status != 400 || !strings.Contains(body, "members.bad_query") {
			t.Errorf("%s: %d %s", query, status, body)
		}
	}
	if len(search.asked) != 0 {
		t.Fatalf("core was asked for refused searches: %v", search.asked)
	}

	status, body := c.do("GET", "/v1/members?q=+Ay%C5%9Fe+", subYK, "")
	var got []handlers.Member
	if status != 200 || json.Unmarshal([]byte(body), &got) != nil || len(got) != 2 {
		t.Fatalf("%d %s", status, body)
	}
	if g := got[0]; g.Sub != subMember || g.GivenName != "Ayşe" || g.FamilyName != "Işık" || g.Name != "Ayşe Işık" || g.InYK ||
		g.Address == nil || *g.Address != "ayse.isik@yildizskylab.com" || g.AddressState == nil || *g.AddressState != "pending" ||
		g.SchoolEmail == nil || *g.SchoolEmail != "a***@std.yildiz.edu.tr" {
		t.Fatalf("first %s", body)
	}
	if g := got[1]; g.Sub != subUse || g.Name != "Ayşe Nur Kıvanç" || !g.InYK || g.Address != nil || g.AddressState != nil || g.SchoolEmail != nil {
		t.Fatalf("second %s", body)
	}
	if !strings.Contains(body, `"address":null`) || !strings.Contains(body, `"school_email":null`) {
		t.Fatalf("no address is not null: %s", body)
	}
	if status, _ := c.do("GET", "/v1/members?q=Ay%C5%9Fe&limit=20", subYK, ""); status != 200 {
		t.Fatalf("limit 20: %d", status)
	}
	if strings.Join(search.asked, ",") != "Ayşe|10,Ayşe|20" {
		t.Fatalf("asked %v", search.asked)
	}

	for name, tc := range map[string]struct {
		err         error
		status      int
		code, retry string
	}{
		"rate limited": {&core.StatusError{Status: 429, Code: "members_rate_limited", RetryAfter: 12 * time.Second}, 429, "members.rate_limited", "12"},
		"keycloak":     {&core.StatusError{Status: 503, Code: "members_directory_unavailable", RetryAfter: 30 * time.Second}, 503, "members.unavailable", "30"},
		"not deployed": {&core.StatusError{Status: 404}, 503, "members.unavailable", "30"},
		"no answer":    {errors.New("members search: core did not answer (timeout)"), 503, "members.unavailable", "30"},
		"refused":      {&core.StatusError{Status: 400, Code: "members_invalid"}, 400, "members.bad_query", ""},
	} {
		search.err = tc.err
		status, retry, body := withRetryAfter(c, "/v1/members?q=Ay%C5%9Fe", subYK)
		if status != tc.status || !strings.Contains(body, tc.code) || retry != tc.retry || strings.Contains(body, "Ayşe") {
			t.Errorf("%s: %d %q %s", name, status, retry, body)
		}
	}

	off, _ := membersApp(t, nil, nil)
	if status, body := off.do("GET", "/v1/members?q=Ay%C5%9Fe", subYK, ""); status != 503 || !strings.Contains(body, "members.unavailable") {
		t.Fatalf("no core: %d %s", status, body)
	}
}

// The address list names each owner as core gives them now: an owner core
// gives no name (being erased, erased, no longer a Member) has none, and
// without core nobody has one; the list itself always comes.
func TestAddressListNamesOwners(t *testing.T) {
	c, _ := membersApp(t, nil, fakeNameSource{subMember: "Ayşe Işık"})
	for _, a := range []struct{ address, owner string }{
		{"ayse.isik@yildizskylab.com", subMember},
		{"kagan.kivanc@yildizskylab.com", subUse},
	} {
		if status, body := c.do("POST", "/v1/addresses", subYK, `{"address": "`+a.address+`", "owner_sub": "`+a.owner+`"}`); status != 201 {
			t.Fatalf("assign %s: %d %s", a.address, status, body)
		}
	}
	for _, sub := range []string{subYK, subDK} {
		status, body := c.do("GET", "/v1/addresses", sub, "")
		var list []addresses.Address
		if status != 200 || json.Unmarshal([]byte(body), &list) != nil || len(list) != 2 {
			t.Fatalf("as %s: %d %s", sub, status, body)
		}
		if list[0].Address != "ayse.isik@yildizskylab.com" || list[0].OwnerName != "Ayşe Işık" || list[1].OwnerName != "" ||
			strings.Count(body, `"owner_name"`) != 1 {
			t.Fatalf("as %s: %s", sub, body)
		}
	}
	plain, _ := membersApp(t, nil, nil)
	if status, body := plain.do("POST", "/v1/addresses", subYK, `{"address": "ayse.isik@yildizskylab.com", "owner_sub": "`+subMember+`"}`); status != 201 {
		t.Fatalf("assign: %d %s", status, body)
	}
	if status, body := plain.do("GET", "/v1/addresses", subYK, ""); status != 200 || strings.Contains(body, "owner_name") {
		t.Fatalf("without core: %d %s", status, body)
	}
}

// The reassignments are listed newest first with how many messages each
// still gives: state=open the ones not taken back, from_sub one leaver's
// (the Adresler screen offers taking back an open one when the leaver has
// their address again). YK and DK read it; use alone does not.
func TestReassignmentList(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	c, _ := fullApp(t, func() time.Time { return now })
	for _, a := range []struct{ address, owner string }{
		{"ayrilan.uye@yildizskylab.com", subPlain},
		{"halef.uye@yildizskylab.com", subPlain2},
	} {
		if status, body := c.do("POST", "/v1/addresses", subYK, `{"address": "`+a.address+`", "owner_sub": "`+a.owner+`"}`); status != 201 {
			t.Fatalf("assign %s: %d %s", a.address, status, body)
		}
		if status, body := c.do("POST", "/v1/addresses/"+a.address+"/confirm-exchange", subYK, ""); status != 200 {
			t.Fatalf("confirm %s: %d %s", a.address, status, body)
		}
	}
	if status, body := c.do("POST", "/v1/addresses/ayrilan.uye@yildizskylab.com/release", subYK, ""); status != 200 {
		t.Fatalf("release: %d %s", status, body)
	}
	status, body := c.do("POST", "/v1/team/reassign", subYK, `{"from_sub": "`+subPlain+`", "to_sub": "`+subPlain2+`"}`)
	var given mail.Reassignment
	if status != 200 || json.Unmarshal([]byte(body), &given) != nil || given.ID == 0 {
		t.Fatalf("reassign: %d %s", status, body)
	}

	list := func(query, sub string) []mail.ReassignmentRecord {
		t.Helper()
		status, body := c.do("GET", "/v1/team/reassignments"+query, sub, "")
		var out []mail.ReassignmentRecord
		if status != 200 || json.Unmarshal([]byte(body), &out) != nil || out == nil {
			t.Fatalf("%s as %s: %d %s", query, sub, status, body)
		}
		return out
	}
	open := list("?state=open&from_sub="+subPlain, subYK)
	if len(open) != 1 || open[0].ID != given.ID || open[0].FromSub != subPlain || open[0].ToSub != subPlain2 ||
		open[0].ToAddress != "halef.uye@yildizskylab.com" || open[0].AssignedBy == nil || *open[0].AssignedBy != subYK ||
		!open[0].AssignedAt.Equal(now) || open[0].RevokedAt != nil || open[0].Messages != given.Assigned {
		t.Fatalf("open %+v", open)
	}
	if got := list("", subDK); len(got) != 1 {
		t.Fatalf("DK %+v", got)
	}
	if got := list("?from_sub="+subPlain2, subYK); len(got) != 0 {
		t.Fatalf("another leaver %+v", got)
	}
	if got := list("?to_sub="+subPlain2+"&limit=1", subYK); len(got) != 1 {
		t.Fatalf("the successor's %+v", got)
	}
	if got := list("?state=revoked", subYK); len(got) != 0 {
		t.Fatalf("revoked before revoke %+v", got)
	}
	if status, body := c.do("POST", "/v1/team/reassign/"+strconv.FormatInt(given.ID, 10)+"/revoke", subYK, ""); status != 204 {
		t.Fatalf("revoke: %d %s", status, body)
	}
	if got := list("?state=open", subYK); len(got) != 0 {
		t.Fatalf("open after revoke %+v", got)
	}
	revoked := list("?state=revoked&from_sub="+subPlain, subYK)
	if len(revoked) != 1 || revoked[0].RevokedAt == nil || revoked[0].RevokedBy == nil || *revoked[0].RevokedBy != subYK || revoked[0].Messages != 0 {
		t.Fatalf("revoked %+v", revoked)
	}

	for _, query := range []string{"?from_sub=x", "?to_sub=1", "?state=all", "?limit=0", "?limit=101", "?limit=05"} {
		if status, body := c.do("GET", "/v1/team/reassignments"+query, subYK, ""); status != 400 || !strings.Contains(body, "mail.bad_reassignment_filter") {
			t.Errorf("%s: %d %s", query, status, body)
		}
	}
	for sub, want := range map[string]int{subUse: 403, subPlain: 403, "": 401} {
		if status, _ := c.do("GET", "/v1/team/reassignments", sub, ""); status != want {
			t.Errorf("as %q: %d, want %d", sub, status, want)
		}
	}
}

// Each YK member has 20 searches a minute (core's budget stays for the
// assignments): the 21st is 429 members.rate_limited with the seconds left
// in the minute, without asking core; another member searches on; the next
// minute the budget is whole again.
func TestMemberSearchBudget(t *testing.T) {
	search := &fakeMemberSearch{found: []core.Found{}}
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	c, _ := membersAppAt(t, search, nil, &now)
	for i := 0; i < handlers.SearchesPerMinute; i++ {
		if status, body := c.do("GET", "/v1/members?q=Ay%C5%9Fe", subYK, ""); status != 200 {
			t.Fatalf("search %d: %d %s", i, status, body)
		}
		now = now.Add(time.Second)
	}
	status, retry, body := withRetryAfter(c, "/v1/members?q=Ay%C5%9Fe", subYK)
	if status != 429 || !strings.Contains(body, "members.rate_limited") || retry != "40" {
		t.Fatalf("over the budget: %d %q %s", status, retry, body)
	}
	if len(search.asked) != handlers.SearchesPerMinute {
		t.Fatalf("core asked %d times", len(search.asked))
	}
	if status, body := c.do("GET", "/v1/members?q=Ay%C5%9Fe", subMember, ""); status != 200 {
		t.Fatalf("another YK member: %d %s", status, body)
	}
	now = now.Add(41 * time.Second)
	if status, body := c.do("GET", "/v1/members?q=Ay%C5%9Fe", subYK, ""); status != 200 {
		t.Fatalf("the next minute: %d %s", status, body)
	}
}

// fakeYK is core's GET /v1/members/yk: list answers, err refuses.
type fakeYK struct {
	list  []core.YKMember
	err   error
	asked int
}

func (f *fakeYK) YK(context.Context) ([]core.YKMember, error) {
	f.asked++
	return f.list, f.err
}

// "Adres ver" before anything is typed: YK who may be given an address and
// hold none, by family name in Turkish order. Not the ones with an address,
// a disabled account, YK at the top alone (not a Member) or anyone core is
// erasing. Only YK; core not answering is 503 with Retry-After.
func TestYKWithoutAddress(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	store := addresses.NewStore(db.Pool)
	const (
		subTop     = "77777777-7777-4777-8777-777777777777" // YK at the top alone: not a Member
		subErasing = "88888888-8888-4888-8888-888888888888"
	)
	members := &fakeMembers{said: map[string]core.Member{
		subYK:      coreYK,
		subUse:     {Found: true, Member: true, YK: true, Enabled: true, FirstName: "Çağla", LastName: "Işık"},
		subMember:  {Found: true, Member: true, YK: true, Enabled: true, FirstName: "Ali", LastName: "İnce"},
		subNoRole:  {Found: true, Member: true, YK: true, Enabled: true, FirstName: "Can", LastName: "Işık"},
		subTop:     {Found: true, YK: true, Enabled: true, FirstName: "Ü", LastName: "Üst"},
		subErasing: {Found: true, Erasing: true},
	}}
	yk := &fakeYK{list: []core.YKMember{
		{Sub: subYK, FirstName: "Kağan", LastName: "Kıvanç", Enabled: true},
		{Sub: subUse, FirstName: "Çağla", LastName: "Işık", Enabled: true},
		{Sub: subDK, FirstName: "Kapalı", LastName: "Hesap", Enabled: false},
		{Sub: subNoRole, FirstName: "Can", LastName: "Işık", Enabled: true},
		{Sub: subMember, FirstName: "Ali", LastName: "İnce", Enabled: true},
		{Sub: subTop, FirstName: "Ü", LastName: "Üst", Enabled: true},
		{Sub: subErasing, FirstName: "S", LastName: "S", Enabled: true},
	}}
	h := handlers.NewAddresses(store, func() time.Time { return now }).WithMembers(members).WithYK(yk)
	c := client{t: t, app: newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Addresses:      h,
	})}
	if _, err := store.AssignMember(context.Background(), subYK, "kagan.kivanc@yildizskylab.com", subYK, ykMember, now); err != nil {
		t.Fatal(err)
	}
	for sub, want := range map[string]int{subUse: 403, subDK: 403, subNoRole: 403, "": 401} {
		if status, _ := c.do("GET", "/v1/members/yk", sub, ""); status != want {
			t.Errorf("as %q: %d, want %d", sub, status, want)
		}
	}
	if yk.asked != 0 {
		t.Fatalf("core asked for a refused caller: %d", yk.asked)
	}
	status, body := c.do("GET", "/v1/members/yk", subMember, "")
	if status != 200 {
		t.Fatalf("%d %s", status, body)
	}
	var got []handlers.Member
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	// Family name first, in Turkish order (Işık before İnce: ı before i),
	// given name next (Can before Çağla: c before ç).
	want := []string{subNoRole, subUse, subMember}
	if len(got) != len(want) {
		t.Fatalf("%s", body)
	}
	for i, m := range got {
		if m.Sub != want[i] || !m.InYK || m.Address != nil || m.SchoolEmail != nil {
			t.Fatalf("%d: %+v in %s", i, m, body)
		}
	}
	if got[1].Name != "Çağla Işık" || got[1].GivenName != "Çağla" || got[1].FamilyName != "Işık" {
		t.Fatalf("names: %+v", got[1])
	}
	if !strings.Contains(body, `"school_email":null`) || !strings.Contains(body, `"address":null`) {
		t.Fatalf("shape: %s", body)
	}

	// core not answering: 503 with its Retry-After; nothing about anyone.
	yk.err = &core.StatusError{Status: 503, Code: "members_directory_unavailable", RetryAfter: 40 * time.Second}
	if status, retry, body := withRetryAfter(c, "/v1/members/yk", subMember); status != 503 || retry != "40" || !strings.Contains(body, "members.unavailable") {
		t.Fatalf("core down: %d %q %s", status, retry, body)
	}
	yk.err = nil
	members.down = true
	if status, _, body := withRetryAfter(c, "/v1/members/yk", subMember); status != 503 || !strings.Contains(body, "members.unavailable") {
		t.Fatalf("resolve down: %d %s", status, body)
	}
	members.down = false

	// It is one of the YK member's searches.
	var last int
	for range handlers.SearchesPerMinute {
		last, _ = c.do("GET", "/v1/members/yk", subYK, "")
	}
	if status, retry, _ := withRetryAfter(c, "/v1/members/yk", subYK); last != 200 || status != 429 || retry == "" {
		t.Fatalf("budget: last %d, then %d %q", last, status, retry)
	}

	// Without core (no CORE_URL): 503.
	none := client{t: t, app: newApp(appDeps{
		Auth:           middlewares.NewAuth("skymail", fakeKeycloak(t)),
		Readiness:      health.NewReadiness(&fakeDB{}, health.Options{MaxAge: 1}),
		TrustedProxies: []string{"127.0.0.0/8"},
		Addresses:      handlers.NewAddresses(store, func() time.Time { return now }).WithMembers(members),
	})}
	if status, body := none.do("GET", "/v1/members/yk", subYK, ""); status != 503 || !strings.Contains(body, "members.unavailable") {
		t.Fatalf("no core: %d %s", status, body)
	}
}
