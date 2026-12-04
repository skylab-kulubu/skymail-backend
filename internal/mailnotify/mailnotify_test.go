package mailnotify_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/graph/fakegraph"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/mailnotify"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/notices"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

const (
	yk    = "11111111-1111-4111-8111-111111111111"
	ayse  = "22222222-2222-4222-8222-222222222222" // daily (the default), not in YK
	kagan = "33333333-3333-4333-8333-333333333333" // daily, in YK
	deniz = "44444444-4444-4444-8444-444444444444" // off, in YK
	ece   = "55555555-5555-4555-8555-555555555555" // instant

	ayseAddr  = "ayse.yilmaz@yildizskylab.com"
	kaganAddr = "kagan.kivanc@yildizskylab.com"
	denizAddr = "deniz.kaya@yildizskylab.com"
	eceAddr   = "ece.demir@yildizskylab.com"
)

func TestConfigFromEnv(t *testing.T) {
	env := map[string]string{}
	value := func(key string) string { return env[key] }
	cfg, err := mailnotify.ConfigFromEnv(value)
	if err != nil || cfg.Mode != mailnotify.ModeJobOn || cfg.AppURL != mailnotify.DefaultAppURL {
		t.Fatalf("default: %+v %v", cfg, err)
	}
	env["SKYMAIL_MAIL_NOTICES"] = "off"
	env["SKYMAIL_APP_URL"] = "https://sandbox-mail.yildizskylab.com/"
	if cfg, err := mailnotify.ConfigFromEnv(value); err != nil || cfg.Mode != mailnotify.ModeJobOff || cfg.AppURL != "https://sandbox-mail.yildizskylab.com" {
		t.Fatalf("set: %+v %v", cfg, err)
	}
	for k, v := range map[string]string{"SKYMAIL_MAIL_NOTICES": "dry-run", "SKYMAIL_APP_URL": "mail.yildizskylab.com"} {
		bad := map[string]string{k: v}
		if _, err := mailnotify.ConfigFromEnv(func(key string) string { return bad[key] }); err == nil {
			t.Fatalf("%s=%s taken", k, v)
		}
	}
}

func TestDigestHour(t *testing.T) {
	// 08:00 in Istanbul is 05:00 UTC.
	if due := mailnotify.DueSince(time.Date(2026, 12, 4, 4, 59, 0, 0, time.UTC)); !due.IsZero() {
		t.Fatalf("before 08:00: %v", due)
	}
	if due := mailnotify.DueSince(time.Date(2026, 12, 4, 5, 0, 0, 0, time.UTC)); !due.Equal(time.Date(2026, 12, 4, 5, 0, 0, 0, time.UTC)) {
		t.Fatalf("at 08:00: %v", due)
	}
}

// fakeSkyNotify is SkyNotify's POST /v1/notifications and Keycloak's token
// endpoint: a key it took answers again and sends nothing more.
type fakeSkyNotify struct {
	server *httptest.Server
	mu     sync.Mutex
	sent   []notification
	keys   map[string]bool
}

type notification struct {
	Key        string
	Type       string
	Recipients []struct {
		Sub             string   `json:"sub"`
		AllowedChannels []string `json:"allowed_channels"`
	} `json:"recipients"`
	Variables map[string]json.RawMessage `json:"variables"`
}

func newFakeSkyNotify(t *testing.T) *fakeSkyNotify {
	f := &fakeSkyNotify{keys: map[string]bool{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/realms/e-skylab/protocol/openid-connect/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "service-token", "expires_in": 300})
		case notices.NotifyPath:
			var n notification
			if json.NewDecoder(r.Body).Decode(&n) != nil || len(n.Recipients) != 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			n.Key = r.Header.Get("Idempotency-Key")
			if !f.keys[n.Key] {
				f.keys[n.Key] = true
				f.sent = append(f.sent, n)
			}
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

// internal is SkyMail's own key of the notice SkyNotify was sent under the
// wire key wire; the wire key itself names nobody (ticket 20).
func (f *fixture) internal(wire string) string {
	f.t.Helper()
	if strings.Contains(wire, ayse) || strings.Contains(wire, ece) || !strings.HasPrefix(wire, "skymail:") {
		f.t.Fatalf("the key SkyNotify keeps names someone: %q", wire)
	}
	var key string
	if err := f.db.Pool.QueryRow(context.Background(), `SELECT idempotency_key FROM address_notices WHERE 'skymail:' || wire_key = $1`, wire).Scan(&key); err != nil {
		f.t.Fatalf("%q: %v", wire, err)
	}
	return key
}

func (f *fakeSkyNotify) take() []notification {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.sent
	f.sent = nil
	return out
}

type fixture struct {
	t      *testing.T
	db     testpostgres.Database
	clock  time.Time
	fake   *fakegraph.Server
	reader *reader.Reader
	prefs  *mailnotify.Store
	mail   *mail.Store
	job    *mailnotify.Job
	worker *notices.Worker
	notify *fakeSkyNotify
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// 2026-12-04 07:00 in Istanbul.
	f := &fixture{t: t, db: db, clock: time.Date(2026, 12, 4, 4, 0, 0, 0, time.UTC)}
	now := func() time.Time { return f.clock }
	store := addresses.NewStore(db.Pool)
	member := addresses.Membership{Found: true, Member: true, Enabled: true}
	ykMember := addresses.Membership{Found: true, Member: true, YK: true, Enabled: true}
	for _, a := range []struct {
		address, owner string
		m              addresses.Membership
	}{{ayseAddr, ayse, member}, {kaganAddr, kagan, ykMember}, {denizAddr, deniz, ykMember}, {eceAddr, ece, member}} {
		if _, err := store.AssignMember(ctx, yk, a.address, a.owner, a.m, f.clock); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmMember(ctx, yk, a.address, a.owner, a.m, f.clock); err != nil {
			t.Fatal(err)
		}
	}
	// The address notices are not what is tested here.
	if _, err := db.Pool.Exec(ctx, `UPDATE address_notices SET sent_at = $1`, f.clock); err != nil {
		t.Fatal(err)
	}
	f.fake = fakegraph.New(addresses.Mailbox, fakegraph.WithClock(now))
	noWait := graph.WithSleep(func(context.Context, time.Duration) error { return nil })
	f.reader = reader.New(reader.NewStore(db.Pool), f.fake.Graph(noWait), addresses.Mailbox, reader.ModeOn, reader.WithClock(now))
	if err := f.reader.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	f.prefs = mailnotify.NewStore(db.Pool)
	f.mail = mail.NewStore(db.Pool)
	f.job = mailnotify.NewJob(db.Pool, f.mail, now, zerolog.Nop(), mailnotify.Config{Mode: mailnotify.ModeJobOn, AppURL: "https://mail.example"})
	mailnotify.SetSettle(f.job, 0)
	f.notify = newFakeSkyNotify(t)
	tokens := core.ServiceTokens(func(key string) string {
		if key == "KEYCLOAK_SERVICE_CLIENT_SECRET" {
			return "s1"
		}
		return ""
	}, f.notify.server.URL+"/realms/e-skylab", core.NoRedirects(5*time.Second), now)
	f.worker = notices.NewWorker(db.Pool, notices.NewClient(f.notify.server.URL, tokens, core.NoRedirects(5*time.Second)), now, zerolog.Nop())
	for sub, mode := range map[string]string{deniz: mailnotify.ModeOff, ece: mailnotify.ModeInstant} {
		if _, err := f.prefs.Put(ctx, sub, mode, f.clock); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// deliver puts a message from sender to to in info@ a minute later than the
// clock was, the clock with it, and indexes it.
func (f *fixture) deliver(fromName, from, to, subject string) {
	f.t.Helper()
	f.clock = f.clock.Add(time.Minute)
	f.fake.Deliver(fakegraph.Inbound{From: graph.EmailAddress{Name: fromName, Address: from}, To: []graph.EmailAddress{{Address: to}},
		Subject: subject, ReceivedAt: f.clock, HTML: "<p>gövde: gizli</p>"})
	if err := f.reader.Poll(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) tick(want mailnotify.Report) {
	f.t.Helper()
	got, err := f.job.Tick(context.Background())
	if err != nil || got != want {
		f.t.Fatalf("tick at %v: %+v %v, want %+v", f.clock, got, err, want)
	}
}

// send runs the notice worker until it sends nothing more (a person's
// notices go one after the other) and answers what SkyNotify took.
func (f *fixture) send() []notification {
	f.t.Helper()
	for range 10 {
		result, err := f.worker.Process(context.Background())
		if err != nil {
			f.t.Fatal(err)
		}
		if result.Sent == 0 {
			break
		}
	}
	return f.notify.take()
}

func (f *fixture) queued(kind string) int {
	f.t.Helper()
	var n int
	if err := f.db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM address_notices WHERE kind = $1`, kind).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func variable[T any](t *testing.T, n notification, name string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(n.Variables[name], &v); err != nil {
		t.Fatalf("%s: %v (%s)", name, err, n.Variables[name])
	}
	return v
}

func TestPreference(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if p, err := f.prefs.Get(ctx, ayse); err != nil || p.Mode != mailnotify.ModeDaily || p.UpdatedAt != nil {
		t.Fatalf("default: %+v %v", p, err)
	}
	if p, err := f.prefs.Put(ctx, ayse, mailnotify.ModeOff, f.clock); err != nil || p.Mode != mailnotify.ModeOff || p.UpdatedAt == nil {
		t.Fatalf("off: %+v %v", p, err)
	}
	if p, _ := f.prefs.Get(ctx, ayse); p.Mode != mailnotify.ModeOff || p.UpdatedAt == nil || !p.UpdatedAt.Equal(f.clock) {
		t.Fatalf("kept: %+v", p)
	}
	if _, err := f.prefs.Put(ctx, ayse, "weekly", f.clock); !errors.Is(err, mailnotify.ErrBad) {
		t.Fatalf("weekly: %v", err)
	}
	// The account erasure deletes the choice.
	if _, err := addresses.NewStore(f.db.Pool).EraseOwner(ctx, ayse, f.clock); err != nil {
		t.Fatal(err)
	}
	var left int
	_ = f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM notification_settings WHERE owner_sub = $1`, ayse).Scan(&left)
	if left != 0 {
		t.Fatalf("erased person's choice kept: %d", left)
	}
}

func TestDigests(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// Seven conversations to Ayşe, one of them read; one to Kağan, one to
	// Deniz (off), one to info@ alone (Sahipsiz's Açık).
	senders := []string{"Bir", "İki", "Üç", "Dört", "Beş", "Altı", "Yedi"}
	for i, name := range senders {
		f.deliver(name+" Gönderen", "gonderen"+strconv.Itoa(i)+"@example.com", ayseAddr, "Konu "+name)
	}
	f.deliver("", "dis@example.com", kaganAddr, "Kağan'a")
	f.deliver("Dış", "dis@example.com", denizAddr, "Deniz'e")
	f.deliver("Dış", "dis@example.com", addresses.Mailbox, "Sahipsiz")
	read, err := f.mail.Threads(ctx, mail.PersonScope(ayse, true, ""), mail.Filter{Folder: mail.FolderInbox, Query: "Yedi"}, 1, 10)
	if err != nil || len(read.Items) != 1 {
		t.Fatalf("%+v %v", read, err)
	}
	if _, err := f.mail.Change(ctx, mail.PersonScope(ayse, true, ""), mail.ActionRead, nil, []int64{read.Items[0].ID}, f.clock); err != nil {
		t.Fatal(err)
	}
	// One "bırakılsın mı?" question open.
	if _, err := f.db.Pool.Exec(ctx, `INSERT INTO release_questions (address, owner_sub, opened_at) VALUES ($1, $2, $3)`, denizAddr, deniz, f.clock); err != nil {
		t.Fatal(err)
	}

	// Before 08:00 in Istanbul: nothing (Ece's instant aside: no mail).
	f.tick(mailnotify.Report{})
	f.clock = time.Date(2026, 12, 4, 5, 0, 0, 0, time.UTC)
	f.tick(mailnotify.Report{Digests: true, People: 4, Digest: 2, Team: 1})
	// Once a day.
	f.clock = f.clock.Add(5 * time.Minute)
	f.tick(mailnotify.Report{})

	got := f.send()
	by := map[string]notification{}
	for _, n := range got {
		if len(n.Recipients[0].AllowedChannels) != 1 || n.Recipients[0].AllowedChannels[0] != "email" {
			t.Fatalf("channels %+v", n.Recipients)
		}
		by[n.Type+" "+n.Recipients[0].Sub] = n
	}
	if len(got) != 3 {
		t.Fatalf("%d sent: %+v", len(got), by)
	}
	d, ok := by[notices.TypeDigest+" "+ayse]
	if !ok || f.internal(d.Key) != "skymail:digest:"+ayse+":2026-12-04" {
		t.Fatalf("Ayşe's digest: %+v", by)
	}
	if variable[int](t, d, "UnreadCount") != 6 || variable[int](t, d, "NewCount") != 6 || variable[string](t, d, "MailUrl") != "https://mail.example" {
		t.Fatalf("%s", d.Variables)
	}
	items := variable[[]mail.UnreadItem](t, d, "Items")
	want := []mail.UnreadItem{{From: "Altı Gönderen", Subject: "Konu Altı"}, {From: "Beş Gönderen", Subject: "Konu Beş"},
		{From: "Dört Gönderen", Subject: "Konu Dört"}, {From: "Üç Gönderen", Subject: "Konu Üç"}, {From: "İki Gönderen", Subject: "Konu İki"}}
	if len(items) != len(want) {
		t.Fatalf("items %+v", items)
	}
	for i := range want {
		if items[i] != want[i] {
			t.Fatalf("items %+v", items)
		}
	}
	for _, n := range got {
		raw, _ := json.Marshal(n.Variables)
		if strings.Contains(string(raw), "gizli") {
			t.Fatalf("a body went: %s", raw)
		}
	}
	k := by[notices.TypeDigest+" "+kagan]
	if variable[int](t, k, "UnreadCount") != 1 {
		t.Fatalf("Kağan's digest %s", k.Variables)
	}
	// Kağan's items: the sender's address when it has no name.
	if items := variable[[]mail.UnreadItem](t, k, "Items"); len(items) != 1 || items[0].From != "dis@example.com" {
		t.Fatalf("%+v", items)
	}
	team, ok := by[notices.TypeTeamDigest+" "+kagan]
	if !ok || variable[int](t, team, "OpenCount") != 1 || variable[int](t, team, "QuestionCount") != 1 ||
		variable[string](t, team, "TeamUrl") != "https://mail.example/team" || variable[string](t, team, "QuestionsUrl") != "https://mail.example/addresses" {
		t.Fatalf("team digest %+v", team)
	}
	// Deniz (off) gets neither, though in YK; Ece (instant) no digest.
	for key := range by {
		if strings.HasSuffix(key, deniz) || strings.HasSuffix(key, ece) {
			t.Fatalf("sent %s", key)
		}
	}
	// Sent: the variables are not kept.
	var kept int
	_ = f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM address_notices WHERE variables IS NOT NULL`).Scan(&kept)
	if kept != 0 {
		t.Fatalf("%d notices keep their variables", kept)
	}

	t.Run("the next day: no digest without new mail; the team digest while something is open", func(t *testing.T) {
		f.clock = time.Date(2026, 12, 5, 5, 0, 0, 0, time.UTC)
		f.tick(mailnotify.Report{Digests: true, People: 4, Team: 1})
		f.deliver("Yeni", "yeni@example.com", ayseAddr, "Ertesi gün")
		f.clock = time.Date(2026, 12, 6, 5, 1, 0, 0, time.UTC)
		f.tick(mailnotify.Report{Digests: true, People: 4, Digest: 1, Team: 1})
		got := f.send()
		var digest *notification
		for i, n := range got {
			if n.Type == notices.TypeDigest {
				digest = &got[i]
			}
		}
		// The 5th's team digest, unsent, gave way to the 6th's.
		if len(got) != 2 || digest == nil || digest.Recipients[0].Sub != ayse || variable[int](t, *digest, "NewCount") != 1 ||
			variable[int](t, *digest, "UnreadCount") != 7 {
			t.Fatalf("%+v", got)
		}
	})

	t.Run("idempotent: the day's run again queues and sends nothing twice", func(t *testing.T) {
		before := f.queued(notices.KindDigest)
		// As if the run had not been recorded and Ayşe had not been told.
		if _, err := f.db.Pool.Exec(ctx, `DELETE FROM job_runs WHERE name = $1`, mailnotify.JobName); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.Pool.Exec(ctx, `UPDATE notification_settings SET notified_through = NULL WHERE owner_sub = $1`, ayse); err != nil {
			t.Fatal(err)
		}
		f.tick(mailnotify.Report{Digests: true, People: 4, Digest: 1, Team: 1})
		if after := f.queued(notices.KindDigest); after != before {
			t.Fatalf("queued %d, then %d", before, after)
		}
		if got := f.send(); len(got) != 0 {
			t.Fatalf("sent again: %+v", got)
		}
	})

	t.Run("an unsent digest gives way to the next day's", func(t *testing.T) {
		f.deliver("Yeni", "yeni@example.com", ayseAddr, "Üçüncü gün")
		f.clock = time.Date(2026, 12, 7, 5, 0, 0, 0, time.UTC)
		f.tick(mailnotify.Report{Digests: true, People: 4, Digest: 1, Team: 1})
		f.deliver("Yeni", "yeni@example.com", ayseAddr, "Dördüncü gün")
		f.clock = time.Date(2026, 12, 8, 5, 0, 0, 0, time.UTC)
		f.tick(mailnotify.Report{Digests: true, People: 4, Digest: 1, Team: 1})
		got := f.send()
		var keys []string
		for _, n := range got {
			if n.Type == notices.TypeDigest {
				keys = append(keys, f.internal(n.Key))
			}
		}
		if len(keys) != 1 || keys[0] != "skymail:digest:"+ayse+":2026-12-08" {
			t.Fatalf("%v", keys)
		}
		var why string
		if err := f.db.Pool.QueryRow(ctx, `SELECT last_error FROM address_notices WHERE idempotency_key = $1`,
			"skymail:digest:"+ayse+":2026-12-07").Scan(&why); err != nil || why != "superseded" {
			t.Fatalf("%q %v", why, err)
		}
	})
}

func TestInstant(t *testing.T) {
	f := newFixture(t)
	start := f.clock
	f.tick(mailnotify.Report{})
	f.deliver("Bir", "bir@example.com", eceAddr, "İlk")
	f.clock = start.Add(time.Minute)
	f.tick(mailnotify.Report{Instant: 1})
	got := f.send()
	if len(got) != 1 || got[0].Type != notices.TypeNew || got[0].Recipients[0].Sub != ece || variable[int](t, got[0], "NewCount") != 1 ||
		!strings.HasPrefix(f.internal(got[0].Key), "skymail:new:"+ece+":") {
		t.Fatalf("%+v", got)
	}

	// More mail within 10 minutes: it waits.
	f.clock = start.Add(3 * time.Minute)
	f.deliver("İki", "iki@example.com", eceAddr, "İkinci")
	f.clock = start.Add(5 * time.Minute)
	f.deliver("Üç", "uc@example.com", eceAddr, "Üçüncü")
	f.tick(mailnotify.Report{})
	f.clock = start.Add(10*time.Minute + 59*time.Second)
	f.tick(mailnotify.Report{})
	// Ten minutes after the last one: one notice for both.
	f.clock = start.Add(11 * time.Minute)
	f.tick(mailnotify.Report{Instant: 1})
	got = f.send()
	if len(got) != 1 || variable[int](t, got[0], "NewCount") != 2 || variable[int](t, got[0], "UnreadCount") != 3 {
		t.Fatalf("%+v", got)
	}
	if items := variable[[]mail.UnreadItem](t, got[0], "Items"); len(items) != 3 || items[0].Subject != "Üçüncü" {
		t.Fatalf("%+v", items)
	}
	// Nothing new: nothing.
	f.clock = start.Add(30 * time.Minute)
	f.tick(mailnotify.Report{})

	// Mail read before the tick: nothing to tell.
	f.deliver("Dört", "dort@example.com", eceAddr, "Okundu")
	page, err := f.mail.Threads(context.Background(), mail.PersonScope(ece, true, ""), mail.Filter{Folder: mail.FolderInbox, Query: "Okundu"}, 1, 10)
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("%+v %v", page, err)
	}
	if _, err := f.mail.Change(context.Background(), mail.PersonScope(ece, true, ""), mail.ActionRead, nil, []int64{page.Items[0].ID}, f.clock); err != nil {
		t.Fatal(err)
	}
	f.tick(mailnotify.Report{})

	// Off: nothing, whatever comes.
	if _, err := f.prefs.Put(context.Background(), ece, mailnotify.ModeOff, f.clock); err != nil {
		t.Fatal(err)
	}
	f.deliver("Beş", "bes@example.com", eceAddr, "Kapalıyken")
	f.clock = start.Add(50 * time.Minute)
	f.tick(mailnotify.Report{})
	f.clock = time.Date(2026, 12, 4, 5, 0, 0, 0, time.UTC)
	f.tick(mailnotify.Report{Digests: true, People: 4})
	if got := f.send(); len(got) != 0 {
		t.Fatalf("sent while off: %+v", got)
	}
	if n := f.queued(notices.KindNew); n != 2 {
		t.Fatalf("instant notices queued: %d", n)
	}
}

// SKYMAIL_MAIL_NOTICES=off is a way back: what is queued is given up at
// startup (the address notices stay) and nothing more is queued.
func TestOff(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver("Bir", "bir@example.com", ayseAddr, "Kapalı")
	f.clock = time.Date(2026, 12, 4, 5, 0, 0, 0, time.UTC)
	f.tick(mailnotify.Report{Digests: true, People: 4, Digest: 1})
	// An address notice waiting too.
	if _, err := f.db.Pool.Exec(ctx, `UPDATE address_notices SET sent_at = NULL WHERE owner_sub = $1`, kagan); err != nil {
		t.Fatal(err)
	}
	job := mailnotify.NewJob(f.db.Pool, f.mail, func() time.Time { return f.clock }, zerolog.Nop(),
		mailnotify.Config{Mode: mailnotify.ModeJobOff, AppURL: mailnotify.DefaultAppURL})
	job.Run(ctx, time.Hour) // gives up, then returns at once
	var why string
	var kept *[]byte
	if err := f.db.Pool.QueryRow(ctx, `SELECT last_error, variables FROM address_notices WHERE kind = $1`, notices.KindDigest).Scan(&why, &kept); err != nil ||
		why != "notices_off" || kept != nil {
		t.Fatalf("%q %v %v", why, kept, err)
	}
	if got, err := job.Tick(ctx); err != nil || got != (mailnotify.Report{}) {
		t.Fatalf("%+v %v", got, err)
	}
	got := f.send()
	if len(got) != 1 || got[0].Type != notices.TypeAdded || got[0].Recipients[0].Sub != kagan {
		t.Fatalf("sent %+v", got)
	}
}

// Choosing off gives up what is queued for the person; choosing daily
// again tells of mail from then on.
func TestPreferenceOffStopsTheQueue(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver("Bir", "bir@example.com", ayseAddr, "Önce")
	f.clock = time.Date(2026, 12, 4, 5, 0, 0, 0, time.UTC)
	f.tick(mailnotify.Report{Digests: true, People: 4, Digest: 1})
	if _, err := f.prefs.Put(ctx, ayse, mailnotify.ModeOff, f.clock); err != nil {
		t.Fatal(err)
	}
	if got := f.send(); len(got) != 0 {
		t.Fatalf("sent after off: %+v", got)
	}
	var why string
	if err := f.db.Pool.QueryRow(ctx, `SELECT last_error FROM address_notices WHERE kind = $1 AND owner_sub = $2`, notices.KindDigest, ayse).Scan(&why); err != nil || why != "preference_off" {
		t.Fatalf("%q %v", why, err)
	}
	// Off: the job reads the choice under the lock and queues nothing.
	if mode, ok, err := mailnotify.LockPerson(ctx, f.db.Pool, ayse); err != nil || !ok || mode != mailnotify.ModeOff {
		t.Fatalf("%q %v %v", mode, ok, err)
	}
	f.deliver("İki", "iki@example.com", ayseAddr, "Kapalıyken")
	// Back to daily: what came while off is not told.
	if _, err := f.prefs.Put(ctx, ayse, mailnotify.ModeDaily, f.clock); err != nil {
		t.Fatal(err)
	}
	f.clock = time.Date(2026, 12, 5, 5, 0, 0, 0, time.UTC)
	f.tick(mailnotify.Report{Digests: true, People: 4})
	f.deliver("Üç", "uc@example.com", ayseAddr, "Sonra")
	f.clock = time.Date(2026, 12, 6, 5, 0, 0, 0, time.UTC)
	f.tick(mailnotify.Report{Digests: true, People: 4, Digest: 1})
	got := f.send()
	if len(got) != 1 || variable[int](t, got[0], "NewCount") != 1 || variable[int](t, got[0], "UnreadCount") != 3 {
		t.Fatalf("%+v", got)
	}
}

// A person whose address went (here: their account erased) after the job
// listed them gets nothing, and their choice is not made again.
func TestErasedPersonIsNotWrittenFor(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver("Bir", "bir@example.com", eceAddr, "Silinmeden önce")
	if _, err := addresses.NewStore(f.db.Pool).EraseOwner(ctx, ece, f.clock); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := mailnotify.LockPerson(ctx, f.db.Pool, ece); err != nil || ok {
		t.Fatalf("%v %v", ok, err)
	}
	// A choice written after the erasure (its request passed Own before)
	// makes no row again.
	if _, err := f.prefs.Put(ctx, ece, mailnotify.ModeOff, f.clock); !errors.Is(err, mail.ErrNoActiveAddress) {
		t.Fatalf("put after erasure: %v", err)
	}
	f.clock = time.Date(2026, 12, 4, 5, 0, 0, 0, time.UTC)
	f.tick(mailnotify.Report{Digests: true, People: 3})
	var left int
	_ = f.db.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM notification_settings WHERE owner_sub = $1)
		+ (SELECT count(*) FROM address_notices WHERE owner_sub = $1)`, ece).Scan(&left)
	if left != 0 {
		t.Fatalf("written for the erased person: %d", left)
	}
}
