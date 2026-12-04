package clubemail_test

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/clubemail"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

const yk = "11111111-1111-4111-8111-111111111111"

var member = addresses.Membership{Found: true, Member: true, Enabled: true}

// syncLogs is a log the tests read while the worker writes it.
type syncLogs struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *syncLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *syncLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// fixture is a fresh database, SkyMail's addresses on it, the fake
// Keycloak and a clock the tests move.
type fixture struct {
	t     *testing.T
	db    *pgxpool.Pool
	store *addresses.Store
	kc    *fakeKeycloak
	api   *clubemail.Client
	clock time.Time
	logs  *syncLogs
}

func newFixture(t *testing.T) *fixture {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, db: db.Pool, store: addresses.NewStore(db.Pool).WithAccountSync(), kc: newFakeKeycloak(t),
		clock: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC), logs: &syncLogs{}}
	tokens := core.ServiceTokens(env(map[string]string{"KEYCLOAK_SERVICE_CLIENT_SECRET": "s1"}), f.kc.realmURL(),
		core.NoRedirects(5*time.Second), f.now)
	f.api = clubemail.NewClient(f.kc.realmURL(), tokens, core.NoRedirects(5*time.Second))
	return f
}

func (f *fixture) now() time.Time { return f.clock }

func (f *fixture) worker() *clubemail.Worker {
	return clubemail.NewWorker(f.db, f.api, f.now, zerolog.New(f.logs), nil)
}

// activate gives address to owner and confirms it in Exchange.
func (f *fixture) activate(address, owner string) {
	f.t.Helper()
	ctx := context.Background()
	if _, err := f.store.AssignMember(ctx, yk, address, owner, member, f.clock); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.store.ConfirmMember(ctx, yk, address, owner, member, f.clock); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) process(t *testing.T, w *clubemail.Worker, want clubemail.Result) {
	t.Helper()
	got, err := w.Process(context.Background())
	if err != nil || got != want {
		t.Fatalf("process: %+v %v, want %+v", got, err, want)
	}
}

// row is a person's outbox row: want, synced ("" for null), its last
// error class, attempts and when it is due.
type row struct {
	Want, Synced, Class string
	Attempts            int
	Next                time.Time
}

func (f *fixture) row(owner string) (row, bool) {
	f.t.Helper()
	var r row
	var want, synced, class *string
	err := f.db.QueryRow(context.Background(), `SELECT want_address, synced_address, last_error_class, attempts, next_attempt_at
		FROM club_email_sync WHERE owner_sub = $1`, owner).Scan(&want, &synced, &class, &r.Attempts, &r.Next)
	if err != nil {
		return r, false
	}
	for _, p := range []struct {
		from *string
		to   *string
	}{{want, &r.Want}, {synced, &r.Synced}, {class, &r.Class}} {
		if p.from != nil {
			*p.to = *p.from
		}
	}
	r.Next = r.Next.UTC()
	return r, true
}

// audit are the sync's audit lines: action and target, oldest first; it
// fails when one names an address.
func (f *fixture) audit() []string {
	f.t.Helper()
	rows, err := f.db.Query(context.Background(), `SELECT action || ' ' || target || ' ' || details::text FROM audit_log
		WHERE action LIKE 'club_email.%' ORDER BY id`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			f.t.Fatal(err)
		}
		if strings.Contains(line, "@") {
			f.t.Fatalf("an audit line names an address: %s", line)
		}
		action, rest, _ := strings.Cut(line, " ")
		target, _, _ := strings.Cut(rest, " ")
		out = append(out, action+" "+target)
	}
	return out
}

func TestWorker(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	w := f.worker()
	const (
		ayse  = "22222222-2222-4222-8222-222222222222"
		kagan = "33333333-3333-4333-8333-333333333333"
		ece   = "44444444-4444-4444-8444-444444444444"
		mert  = "55555555-5555-4555-8555-555555555555"
		other = "99999999-9999-4999-8999-999999999999"
	)

	t.Run("the active address is written, the let-go one deleted, each with its audit line", func(t *testing.T) {
		const addr = "ayse.yilmaz@yildizskylab.com"
		f.activate(addr, ayse)
		f.process(t, w, clubemail.Result{Written: 1})
		if got := f.kc.valuesOf(ayse); !slicesEqual(got, []string{addr}) {
			t.Fatalf("keycloak %q", got)
		}
		if r, _ := f.row(ayse); r.Want != addr || r.Synced != addr || r.Class != "" {
			t.Fatalf("row %+v", r)
		}
		if s := get(t, f.store, addr).AccountSync; s == nil || s.State != addresses.AccountSynced {
			t.Fatalf("account sync %+v", s)
		}
		f.process(t, w, clubemail.Result{})
		if _, err := f.store.Release(ctx, yk, addr, f.clock); err != nil {
			t.Fatal(err)
		}
		f.process(t, w, clubemail.Result{Deleted: 1})
		if got := f.kc.valuesOf(ayse); len(got) != 0 {
			t.Fatalf("keycloak after release %q", got)
		}
		if r, ok := f.row(ayse); ok {
			t.Fatalf("a row with nothing wanted or synced stays: %+v", r)
		}
		if got := f.kc.took(); !slicesEqual(got, []string{"PUT " + ayse, "DELETE " + ayse}) {
			t.Fatalf("requests %q", got)
		}
		if got := f.audit(); !slicesEqual(got, []string{"club_email.written " + ayse, "club_email.deleted " + ayse}) {
			t.Fatalf("audit %q", got)
		}
	})

	t.Run("released and given back in the same minute: the last request stands", func(t *testing.T) {
		const addr, next = "kagan.kivanc@yildizskylab.com", "kagan.k@yildizskylab.com"
		f.activate(addr, kagan)
		f.process(t, w, clubemail.Result{Written: 1})
		if _, err := f.store.Release(ctx, yk, addr, f.clock); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.AssignMember(ctx, yk, addr, kagan, member, f.clock); err != nil {
			t.Fatal(err)
		}
		// The new request is written once more: one idempotent PUT, no
		// deletion.
		f.process(t, w, clubemail.Result{Written: 1})
		if got := f.kc.took(); !slicesEqual(got, []string{"PUT " + kagan, "PUT " + kagan}) || !slicesEqual(f.kc.valuesOf(kagan), []string{addr}) {
			t.Fatalf("requests %q", got)
		}
		// Released again; given back while the deletion is on its way: the
		// deletion is recorded, the address written after it.
		if _, err := f.store.Release(ctx, yk, addr, f.clock); err != nil {
			t.Fatal(err)
		}
		f.kc.onNext("DELETE", func() {
			if _, err := f.store.AssignMember(ctx, yk, addr, kagan, member, f.clock); err != nil {
				t.Error(err)
			}
		})
		f.process(t, w, clubemail.Result{Deleted: 1})
		if r, _ := f.row(kagan); r.Want != addr || r.Synced != "" {
			t.Fatalf("after the deletion: %+v", r)
		}
		f.process(t, w, clubemail.Result{Written: 1})
		if got := f.kc.valuesOf(kagan); !slicesEqual(got, []string{addr}) {
			t.Fatalf("keycloak %q", got)
		}
		// Released, then another address confirmed in the same minute: the
		// new one replaces the old in one write.
		if _, err := f.store.Release(ctx, yk, addr, f.clock); err != nil {
			t.Fatal(err)
		}
		f.activate(next, kagan)
		f.kc.took()
		f.process(t, w, clubemail.Result{Written: 1})
		if got := f.kc.valuesOf(kagan); !slicesEqual(got, []string{next}) || !slicesEqual(f.kc.took(), []string{"PUT " + kagan}) {
			t.Fatalf("keycloak %q", got)
		}
	})

	t.Run("409: the class is kept, tried again later, the alarm", func(t *testing.T) {
		const addr = "ece.demir@yildizskylab.com"
		f.kc.set(other, addr)
		f.activate(addr, ece)
		f.process(t, w, clubemail.Result{Failed: 1})
		r, _ := f.row(ece)
		if r.Class != "address_taken" || r.Attempts != 1 || !r.Next.Equal(f.clock.Add(time.Minute)) {
			t.Fatalf("row %+v", r)
		}
		if s := get(t, f.store, addr).AccountSync; s == nil || s.State != addresses.AccountFailed || *s.ErrorClass != "address_taken" {
			t.Fatalf("account sync %+v", s)
		}
		logs := f.logs.String()
		if !strings.Contains(logs, `"level":"error"`) || !strings.Contains(logs, `"event":"club_email_sync_refused"`) ||
			!strings.Contains(logs, `"class":"address_taken"`) || !strings.Contains(logs, ece) {
			t.Fatalf("logs %s", logs)
		}
		// Not due before its minute; then again, twice as long.
		f.process(t, w, clubemail.Result{})
		f.clock = f.clock.Add(time.Minute)
		f.process(t, w, clubemail.Result{Failed: 1})
		if r, _ := f.row(ece); r.Attempts != 2 || !r.Next.Equal(f.clock.Add(2*time.Minute)) {
			t.Fatalf("second failure %+v", r)
		}
		// Taken off the other account: written, the class gone.
		f.kc.set(other)
		f.clock = f.clock.Add(2 * time.Minute)
		f.process(t, w, clubemail.Result{Written: 1})
		if r, _ := f.row(ece); r.Synced != addr || r.Class != "" || r.Attempts != 0 {
			t.Fatalf("written %+v", r)
		}
	})

	t.Run("Keycloak busy: its Retry-After, a warning; a 429 stops the pass and fails nobody", func(t *testing.T) {
		const a = "mert.ak@yildizskylab.com"
		f.activate(a, mert)
		f.kc.answer("503 ownership_unavailable 5")
		f.process(t, w, clubemail.Result{Failed: 1})
		if r, _ := f.row(mert); r.Class != "ownership_unavailable" || !r.Next.Equal(f.clock.Add(time.Minute)) {
			t.Fatalf("row %+v", r)
		}
		if strings.Contains(f.logs.String(), `"level":"error","event":"club_email_sync_refused","op":"put","class":"ownership_unavailable"`) {
			t.Fatal("a passing failure is an error line")
		}
		f.clock = f.clock.Add(time.Minute)
		f.kc.set(other)
		if _, err := f.store.Release(ctx, yk, "ece.demir@yildizskylab.com", f.clock); err != nil {
			t.Fatal(err)
		}
		f.kc.answer("429 rate_limited 30")
		f.kc.took()
		f.process(t, w, clubemail.Result{RateLimited: true})
		if got := f.kc.took(); len(got) != 1 {
			t.Fatalf("the pass went on after 429: %q", got)
		}
		for _, owner := range []string{ece, mert} {
			r, _ := f.row(owner)
			if !r.Next.Equal(f.clock.Add(30 * time.Second)) {
				t.Fatalf("%s %+v", owner, r)
			}
		}
		if r, _ := f.row(ece); r.Class != "" || r.Attempts != 0 {
			t.Fatalf("429 failed the row: %+v", r)
		}
		f.clock = f.clock.Add(30 * time.Second)
		f.process(t, w, clubemail.Result{Written: 1, Deleted: 1})
	})

	t.Run("Keycloak down: the first passing failure ends the pass, the others wait untouched", func(t *testing.T) {
		const p1, p2 = "d4d4d4d4-d4d4-4d4d-8d4d-d4d4d4d4d4d4", "e5e5e5e5-e5e5-4e5e-8e5e-e5e5e5e5e5e5"
		f.activate("dusuk.bir@yildizskylab.com", p1)
		f.activate("dusuk.iki@yildizskylab.com", p2)
		f.kc.took()
		f.kc.answer("500")
		f.process(t, w, clubemail.Result{Failed: 1})
		if got := f.kc.took(); len(got) != 1 {
			t.Fatalf("the pass went on: %q", got)
		}
		if r, _ := f.row(p1); r.Class != clubemail.ClassServer || r.Attempts != 1 {
			t.Fatalf("first %+v", r)
		}
		if r, _ := f.row(p2); r.Class != "" || r.Attempts != 0 || !r.Next.Equal(f.clock) {
			t.Fatalf("second %+v", r)
		}
		f.process(t, w, clubemail.Result{Written: 1})
		f.clock = f.clock.Add(time.Minute)
		f.process(t, w, clubemail.Result{Written: 1})
	})

	t.Run("let go while a write of unknown outcome was on its way: it is deleted, conditionally", func(t *testing.T) {
		const p, addr = "f6f6f6f6-f6f6-4f6f-8f6f-f6f6f6f6f6f6", "kayip.cevap@yildizskylab.com"
		f.activate(addr, p)
		f.kc.answer("lost")
		f.kc.onNext("PUT", func() {
			if _, err := f.store.Release(ctx, yk, addr, f.clock); err != nil {
				t.Error(err)
			}
		})
		f.process(t, w, clubemail.Result{Failed: 1})
		if got := f.kc.valuesOf(p); !slicesEqual(got, []string{addr}) {
			t.Fatalf("keycloak %q", got)
		}
		if r, _ := f.row(p); r.Want != "" || r.Synced != addr || !r.Next.Equal(f.clock) {
			t.Fatalf("row %+v", r)
		}
		f.process(t, w, clubemail.Result{Deleted: 1})
		if _, ok := f.row(p); ok || len(f.kc.valuesOf(p)) != 0 {
			t.Fatal("the value or the row stays")
		}
		// A refusal that says nothing was written (the ownership lock)
		// leaves nothing to delete.
		const q, other = "a7a7a7a7-a7a7-4a7a-8a7a-a7a7a7a7a7a7", "kilitli.cevap@yildizskylab.com"
		f.activate(other, q)
		f.kc.answer("503 ownership_unavailable 5")
		f.kc.onNext("PUT", func() {
			if _, err := f.store.Release(ctx, yk, other, f.clock); err != nil {
				t.Error(err)
			}
		})
		f.process(t, w, clubemail.Result{Failed: 1})
		if r, ok := f.row(q); ok && r.Synced != "" {
			t.Fatalf("row %+v", r)
		}
		f.process(t, w, clubemail.Result{})
		if _, ok := f.row(q); ok {
			t.Fatal("the empty row stays")
		}
	})

	t.Run("a write of unknown outcome, let go and given back before the next pass: written again", func(t *testing.T) {
		const p, addr = "b8b8b8b8-b8b8-4b8b-8b8b-b8b8b8b8b8b8", "geri.verilen@yildizskylab.com"
		f.activate(addr, p)
		// Keycloak fails without writing; the address is let go meanwhile.
		f.kc.answer("500")
		f.kc.onNext("PUT", func() {
			if _, err := f.store.Release(ctx, yk, addr, f.clock); err != nil {
				t.Error(err)
			}
		})
		f.process(t, w, clubemail.Result{Failed: 1})
		if r, _ := f.row(p); r.Want != "" || r.Synced != addr {
			t.Fatalf("after the unknown write: %+v", r)
		}
		// Given back to the same person within the 30 seconds.
		if _, err := f.store.AssignMember(ctx, yk, addr, p, member, f.clock); err != nil {
			t.Fatal(err)
		}
		if r, _ := f.row(p); r.Want != addr || r.Synced != "" {
			t.Fatalf("given back: %+v", r)
		}
		f.kc.took()
		f.process(t, w, clubemail.Result{Written: 1})
		if got := f.kc.valuesOf(p); !slicesEqual(got, []string{addr}) || !slicesEqual(f.kc.took(), []string{"PUT " + p}) {
			t.Fatalf("keycloak %q", got)
		}
		if r, _ := f.row(p); r.Want != addr || r.Synced != addr {
			t.Fatalf("written: %+v", r)
		}
	})

	t.Run("an erased person's deletion names the placeholder; the row goes", func(t *testing.T) {
		const p, addr = "66666666-6666-4666-8666-666666666666", "silinen.kisi@yildizskylab.com"
		f.activate(addr, p)
		f.process(t, w, clubemail.Result{Written: 1})
		f.audit()
		if _, err := f.store.EraseOwner(ctx, p, f.clock); err != nil {
			t.Fatal(err)
		}
		f.kc.answer("503 ownership_unavailable 5")
		before := f.logs.String()
		f.process(t, w, clubemail.Result{Failed: 1})
		if after := strings.TrimPrefix(f.logs.String(), before); strings.Contains(after, p) {
			t.Fatalf("the failure of an erased person's row names them: %s", after)
		}
		f.clock = f.clock.Add(time.Minute)
		f.process(t, w, clubemail.Result{Deleted: 1})
		lines := f.audit()
		if last := lines[len(lines)-1]; last != "club_email.deleted "+addresses.ErasedOwner {
			t.Fatalf("audit %q", lines)
		}
		if _, ok := f.row(p); ok || len(f.kc.valuesOf(p)) != 0 {
			t.Fatal("the erased person's row or value stays")
		}
	})

	t.Run("let go while its first write is on its way: what was written is deleted next", func(t *testing.T) {
		const p, addr = "a1a1a1a1-a1a1-4a1a-8a1a-a1a1a1a1a1a1", "yolda.birakilan@yildizskylab.com"
		f.activate(addr, p)
		f.kc.onNext("PUT", func() {
			if _, err := f.store.Release(ctx, yk, addr, f.clock); err != nil {
				t.Error(err)
			}
		})
		f.process(t, w, clubemail.Result{Written: 1})
		if r, ok := f.row(p); !ok || r.Want != "" || r.Synced != addr {
			t.Fatalf("row %+v %v", r, ok)
		}
		f.process(t, w, clubemail.Result{Deleted: 1})
		if _, ok := f.row(p); ok || len(f.kc.valuesOf(p)) != 0 {
			t.Fatal("the value or the row stays")
		}
	})

	t.Run("erased while its write is on its way: the row stays marked; the audit lines name the placeholder", func(t *testing.T) {
		const p, addr = "b2b2b2b2-b2b2-4b2b-8b2b-b2b2b2b2b2b2", "yolda.silinen@yildizskylab.com"
		f.activate(addr, p)
		f.audit()
		f.kc.onNext("PUT", func() {
			if _, err := f.store.EraseOwner(ctx, p, f.clock); err != nil {
				t.Error(err)
			}
		})
		f.process(t, w, clubemail.Result{Written: 1})
		f.process(t, w, clubemail.Result{Deleted: 1})
		lines := f.audit()
		if got := lines[len(lines)-2:]; !slicesEqual(got, []string{"club_email.written " + addresses.ErasedOwner, "club_email.deleted " + addresses.ErasedOwner}) {
			t.Fatalf("audit %q", lines)
		}
		if _, ok := f.row(p); ok || len(f.kc.valuesOf(p)) != 0 {
			t.Fatal("the value or the row stays")
		}
	})

	t.Run("an erasure while a pass holds the lock: the empty row waits for the sweep", func(t *testing.T) {
		const p, addr = "c3c3c3c3-c3c3-4c3c-8c3c-c3c3c3c3c3c3", "kilitte.silinen@yildizskylab.com"
		f.activate(addr, p)
		conn, err := f.db.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, clubemail.SyncLockName); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.EraseOwner(ctx, p, f.clock); err != nil {
			t.Fatal(err)
		}
		if n, err := f.store.PruneClubEmail(ctx); err != nil || n != 0 {
			t.Fatalf("pruned under the lock: %d %v", n, err)
		}
		if r, ok := f.row(p); !ok || r.Want != "" || r.Synced != "" {
			t.Fatalf("row %+v %v", r, ok)
		}
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, clubemail.SyncLockName); err != nil {
			t.Fatal(err)
		}
		if n, err := f.store.PruneClubEmail(ctx); err != nil || n != 1 {
			t.Fatalf("pruned: %d %v", n, err)
		}
		if _, ok := f.row(p); ok {
			t.Fatal("the row stays")
		}
		f.kc.took()
	})

	t.Run("another task's pass: nothing", func(t *testing.T) {
		f.activate("kilit.kisi@yildizskylab.com", "77777777-7777-4777-8777-777777777777")
		conn, err := f.db.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, clubemail.SyncLockName); err != nil {
			t.Fatal(err)
		}
		f.kc.took()
		f.process(t, w, clubemail.Result{})
		if got := f.kc.took(); len(got) != 0 {
			t.Fatalf("requests %q", got)
		}
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, clubemail.SyncLockName); err != nil {
			t.Fatal(err)
		}
		f.process(t, w, clubemail.Result{Written: 1})
	})

	t.Run("waiting longer than an hour: the alarm, once an hour", func(t *testing.T) {
		const p, addr = "88888888-8888-4888-8888-888888888888", "bekleyen.uzun@yildizskylab.com"
		f.kc.set(other, addr)
		f.activate(addr, p)
		f.process(t, w, clubemail.Result{Failed: 1})
		w.Alarm(ctx)
		if strings.Contains(f.logs.String(), "club_email_sync_stuck") {
			t.Fatal("an alarm within the hour")
		}
		f.clock = f.clock.Add(61 * time.Minute)
		w.Alarm(ctx)
		logs := f.logs.String()
		if strings.Count(logs, "club_email_sync_stuck") != 1 || !strings.Contains(logs, `"failing_classes":["address_taken"]`) {
			t.Fatalf("logs %s", logs)
		}
		w.Alarm(ctx)
		if strings.Count(f.logs.String(), "club_email_sync_stuck") != 1 {
			t.Fatal("the alarm twice within the hour")
		}
		f.kc.set(other)
	})

	t.Run("no log line names an address", func(t *testing.T) {
		if logs := f.logs.String(); strings.Contains(logs, "@") {
			t.Fatalf("logs %s", logs)
		}
	})
}

func get(t *testing.T, store *addresses.Store, address string) addresses.Address {
	t.Helper()
	list, err := store.List(context.Background(), addresses.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.Address == address {
			return a
		}
	}
	t.Fatalf("%s: no such row", address)
	return addresses.Address{}
}
