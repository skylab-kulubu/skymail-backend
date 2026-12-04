package clubemail_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/clubemail"
)

func (f *fixture) job(cfg clubemail.Config, metrics *clubemail.Metrics, slept *[]time.Duration) *clubemail.Job {
	return clubemail.NewJob(f.db, f.api, f.now, zerolog.New(f.logs), cfg, metrics).
		WithSleep(func(_ context.Context, d time.Duration) error {
			if slept != nil {
				*slept = append(*slept, d)
			}
			return nil
		})
}

func (f *fixture) reconcile(t *testing.T, j *clubemail.Job) clubemail.Report {
	t.Helper()
	report, err := j.Reconcile(context.Background(), f.clock)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

// snapshot is every outbox row and the number of audit lines: what a run
// that writes nothing leaves as it was.
func (f *fixture) snapshot() string {
	f.t.Helper()
	var rows string
	var lines int
	err := f.db.QueryRow(context.Background(), `SELECT coalesce(string_agg(s::text, '|' ORDER BY owner_sub), ''),
		(SELECT count(*) FROM audit_log) FROM club_email_sync s`).Scan(&rows, &lines)
	if err != nil {
		f.t.Fatal(err)
	}
	return fmt.Sprintf("%s #%d", rows, lines)
}

func TestReconcile(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	w := f.worker()
	on := f.job(clubemail.Config{Mode: clubemail.ModeOn}, nil, nil)
	person := func(n int) string { return fmt.Sprintf("%08d-0000-4000-8d00-000000000000", n) }
	addr := func(n int) string { return fmt.Sprintf("kisi.%d@yildizskylab.com", n) }
	written := func(t *testing.T, n int) {
		t.Helper()
		f.activate(addr(n), person(n))
		f.process(t, w, clubemail.Result{Written: 1})
	}
	expectRow := func(t *testing.T, n int, want, synced string) {
		t.Helper()
		r, ok := f.row(person(n))
		if !ok || r.Want != want || r.Synced != synced {
			t.Fatalf("%d: %+v %v, want %q %q", n, r, ok, want, synced)
		}
	}

	t.Run("both directions: an extra value is wanted gone, a missing or different one written", func(t *testing.T) {
		written(t, 1)
		f.kc.set(person(1)) // taken off the account by hand
		f.kc.set(person(2), "elle.yazilmis@yildizskylab.com")
		written(t, 3)
		f.kc.set(person(3), "baska.deger@yildizskylab.com")
		written(t, 4)
		report := f.reconcile(t, on)
		want := clubemail.Report{Mode: clubemail.ModeOn, Accounts: 3, Active: 3, Compared: 4, Diff: 3, Missing: 1, Extra: 1,
			Different: 1, Changes: 3, Limit: 5, Applied: 3}
		if fmt.Sprint(report) != fmt.Sprint(want) {
			t.Fatalf("report %+v\nwant   %+v", report, want)
		}
		expectRow(t, 1, addr(1), "")
		expectRow(t, 2, "", "elle.yazilmis@yildizskylab.com")
		expectRow(t, 3, addr(3), "baska.deger@yildizskylab.com")
		f.process(t, w, clubemail.Result{Written: 2, Deleted: 1})
		for n, values := range map[int][]string{1: {addr(1)}, 2: nil, 3: {addr(3)}, 4: {addr(4)}} {
			if got := f.kc.valuesOf(person(n)); !slicesEqual(got, values) {
				t.Fatalf("%d: %q", n, got)
			}
		}
		lines := f.audit()
		reconciled := []string{}
		for _, l := range lines {
			if strings.HasPrefix(l, clubemail.ActionReconciled) {
				reconciled = append(reconciled, l)
			}
		}
		if !slicesEqual(reconciled, []string{"club_email.reconciled " + person(1), "club_email.reconciled " + person(2), "club_email.reconciled " + person(3)}) {
			t.Fatalf("audit %q", lines)
		}
		if report := f.reconcile(t, on); report.Diff != 0 || report.Changes != 0 {
			t.Fatalf("a second run: %+v", report)
		}
	})

	t.Run("a difference the outbox knows is no change; a wrong belief is", func(t *testing.T) {
		written(t, 6)
		if _, err := f.db.Exec(ctx, `UPDATE club_email_sync SET synced_address = NULL WHERE owner_sub = $1`, person(6)); err != nil {
			t.Fatal(err)
		}
		f.activate(addr(5), person(5)) // the worker has not written it yet
		report := f.reconcile(t, on)
		if report.Diff != 1 || report.Missing != 1 || report.Changes != 1 || report.Stale != 1 || report.Applied != 1 {
			t.Fatalf("report %+v", report)
		}
		expectRow(t, 5, addr(5), "")
		expectRow(t, 6, addr(6), addr(6))
		f.process(t, w, clubemail.Result{Written: 1})
	})

	t.Run("people core is erasing are left alone", func(t *testing.T) {
		written(t, 7)
		if _, err := f.store.ApplyMembership(ctx, addresses.Owner{Address: addr(7), Sub: person(7)},
			addresses.Membership{Found: true, Erasing: true}, f.clock); err != nil {
			t.Fatal(err)
		}
		f.kc.set(person(7))
		report := f.reconcile(t, on)
		if report.Erasing != 1 || report.Changes != 0 {
			t.Fatalf("report %+v", report)
		}
		expectRow(t, 7, addr(7), addr(7))
	})

	t.Run("a person who changed while Keycloak was listed is left for the next night", func(t *testing.T) {
		written(t, 8)
		f.kc.set(person(8))
		f.kc.onNext("GET", func() {
			if _, err := f.store.Release(ctx, yk, addr(8), f.clock); err != nil {
				t.Error(err)
			}
		})
		report := f.reconcile(t, on)
		if report.Changes != 1 || report.Moved != 1 || report.Applied != 0 {
			t.Fatalf("report %+v", report)
		}
		expectRow(t, 8, "", addr(8))
		f.process(t, w, clubemail.Result{Deleted: 1})
	})

	t.Run("the brake: more changes than max(5, 10%) applies none; SKYMAIL_CLUB_EMAIL_MAX_CHANGES lets a meant one through", func(t *testing.T) {
		for n := 100; n < 107; n++ {
			f.kc.set(person(n), fmt.Sprintf("eski.%d@yildizskylab.com", n))
		}
		before := f.snapshot()
		report := f.reconcile(t, on)
		if !report.Held || report.Changes != 7 || report.Extra != 7 || report.Limit != 5 || report.Applied != 0 {
			t.Fatalf("report %+v", report)
		}
		if after := f.snapshot(); after != before {
			t.Fatalf("a held run changed rows:\n%s\n%s", before, after)
		}
		seven := 7
		report = f.reconcile(t, f.job(clubemail.Config{Mode: clubemail.ModeOn, MaxChanges: &seven}, nil, nil))
		if report.Held || report.Applied != 7 || report.Limit != 7 {
			t.Fatalf("let through: %+v", report)
		}
		f.process(t, w, clubemail.Result{Deleted: 7})
	})

	t.Run("wrong beliefs are corrected however many: the brake counts differences", func(t *testing.T) {
		var subs []string
		for n := 300; n < 307; n++ {
			written(t, n)
			subs = append(subs, person(n))
		}
		if _, err := f.db.Exec(ctx, `UPDATE club_email_sync SET synced_address = NULL WHERE owner_sub = ANY($1)`, subs); err != nil {
			t.Fatal(err)
		}
		report := f.reconcile(t, on)
		if report.Held || report.Stale != 7 || report.Changes != 7 || report.Applied != 7 || report.Diff != 0 {
			t.Fatalf("report %+v", report)
		}
		for n := 300; n < 307; n++ {
			expectRow(t, n, addr(n), addr(n))
		}
	})

	t.Run("a dry run lists and checks each address it would write; it writes nothing", func(t *testing.T) {
		written(t, 9)
		f.kc.set(person(9))
		f.activate(addr(10), person(10))
		f.kc.set(person(200), addr(10)) // on another account
		f.kc.set(person(201), "fazla@yildizskylab.com")
		f.kc.took()
		before := f.snapshot()
		dry := f.job(clubemail.Config{Mode: clubemail.ModeDryRun}, nil, nil)
		report := f.reconcile(t, dry)
		if report.Diff != 4 || report.Missing != 2 || report.Extra != 2 || fmt.Sprint(report.Checks) != "map[address_taken:1 ok:1]" {
			t.Fatalf("report %+v", report)
		}
		if after := f.snapshot(); after != before {
			t.Fatalf("a dry run changed rows:\n%s\n%s", before, after)
		}
		for _, r := range f.kc.took() {
			if !strings.HasPrefix(r, "GET") && !strings.HasSuffix(r, " check") {
				t.Fatalf("a dry run wrote to Keycloak: %s", r)
			}
		}
		if len(f.kc.valuesOf(person(9))) != 0 || len(f.kc.valuesOf(person(10))) != 0 {
			t.Fatal("a dry run wrote a value")
		}
	})

	t.Run("a list Keycloak does not give fails the run and changes nothing; its Retry-After is waited", func(t *testing.T) {
		before := f.snapshot()
		f.kc.answer("500")
		if _, err := on.Reconcile(ctx, f.clock); err == nil || strings.Contains(err.Error(), "@") {
			t.Fatalf("err %v", err)
		}
		if after := f.snapshot(); after != before {
			t.Fatal("a failed run changed rows")
		}
		var slept []time.Duration
		f.kc.answer("429 rate_limited 7")
		if _, err := f.job(clubemail.Config{Mode: clubemail.ModeDryRun}, nil, &slept).Reconcile(ctx, f.clock); err != nil || len(slept) != 1 || slept[0] != 7*time.Second {
			t.Fatalf("%v, slept %v", err, slept)
		}
	})

	t.Run("the list is read page by page to its end", func(t *testing.T) {
		for n := 1000; n < 1520; n++ {
			f.kc.set(person(n), fmt.Sprintf("cok.%d@yildizskylab.com", n))
		}
		f.kc.took()
		report := f.reconcile(t, on)
		if !report.Held || report.Accounts < 520 {
			t.Fatalf("report %+v", report)
		}
		gets := 0
		for _, r := range f.kc.took() {
			if strings.HasPrefix(r, "GET") {
				gets++
			}
		}
		if gets != 3 {
			t.Fatalf("%d pages asked", gets)
		}
		for n := 1000; n < 1520; n++ {
			f.kc.set(person(n))
		}
	})

	t.Run("Tick: once a day from 05:00 Turkey time; a dry run has its own day; off never", func(t *testing.T) {
		metrics := clubemail.NewMetrics(clubemail.ModeOn, f.db, f.now)
		job := f.job(clubemail.Config{Mode: clubemail.ModeOn}, metrics, nil)
		f.clock = time.Date(2026, 12, 5, 1, 30, 0, 0, time.UTC) // 04:30 in Turkey
		if ran, _, err := job.Tick(ctx); ran || err != nil {
			t.Fatalf("before 05:00: %v %v", ran, err)
		}
		f.clock = time.Date(2026, 12, 5, 2, 10, 0, 0, time.UTC)
		if ran, _, err := job.Tick(ctx); !ran || err != nil {
			t.Fatalf("due: %v %v", ran, err)
		}
		if ran, _, err := job.Tick(ctx); ran || err != nil {
			t.Fatalf("again: %v %v", ran, err)
		}
		if ran, _, err := f.job(clubemail.Config{Mode: clubemail.ModeDryRun}, nil, nil).Tick(ctx); !ran || err != nil {
			t.Fatalf("dry run the same day: %v %v", ran, err)
		}
		f.kc.took()
		if ran, _, err := f.job(clubemail.Config{Mode: clubemail.ModeOff}, nil, nil).Tick(ctx); ran || err != nil || len(f.kc.took()) != 0 {
			t.Fatalf("off: %v %v", ran, err)
		}
		var out strings.Builder
		metrics.Write(ctx, &out)
		for _, line := range []string{`skymail_club_email_sync_mode{mode="on"} 1`, `skymail_club_email_reconcile_runs_total{result="ok"} 1`,
			"skymail_club_email_sync_pending ", `skymail_club_email_sync_requests_total{op="list",result="ok"}`, "skymail_club_email_reconcile_change_limit 5"} {
			if !strings.Contains(out.String(), line) {
				t.Fatalf("no %q in\n%s", line, out.String())
			}
		}
		if strings.Contains(out.String(), "@") {
			t.Fatal("the metrics name an address")
		}
	})
}
