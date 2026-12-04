package membership_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/membership"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

const yk = "11111111-1111-4111-8111-111111111111"

// fakeCore answers resolve from said; down refuses every question as core
// does when Keycloak is down.
type fakeCore struct {
	mu    sync.Mutex
	said  map[string]core.Member
	down  bool
	asked [][]string
}

func (f *fakeCore) Resolve(_ context.Context, subs []string) ([]core.Member, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, append([]string(nil), subs...))
	if f.down {
		return nil, fmt.Errorf("members resolve: %w", &core.StatusError{Status: 503, Code: "members_directory_unavailable", RetryAfter: 30 * time.Second})
	}
	out := make([]core.Member, len(subs))
	for i, sub := range subs {
		m, ok := f.said[sub]
		if !ok {
			m = core.Member{Found: false}
		}
		m.Sub = sub
		out[i] = m
	}
	return out, nil
}

func (f *fakeCore) set(sub string, m core.Member) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.said[sub] = m
}

var (
	inYK     = core.Member{Found: true, Member: true, YK: true, Enabled: true}
	member   = core.Member{Found: true, Member: true, Enabled: true}
	outsider = core.Member{Found: true, Enabled: true}
)

func person(n int) string { return fmt.Sprintf("%08d-1111-4111-8111-111111111111", n) }

func TestDueSince(t *testing.T) {
	// Every hour, day and night: the hour's start.
	turkey := time.FixedZone("TRT", 3*60*60)
	for at, want := range map[time.Time]time.Time{
		time.Date(2026, 12, 4, 0, 59, 59, 0, time.UTC): time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC):   time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 4, 13, 45, 0, 0, time.UTC): time.Date(2026, 12, 4, 13, 0, 0, 0, time.UTC),
		// Turkey's hours start with UTC's.
		time.Date(2026, 12, 5, 2, 30, 0, 0, turkey): time.Date(2026, 12, 4, 23, 0, 0, 0, time.UTC),
	} {
		if got := membership.DueSince(at); !got.Equal(want) {
			t.Errorf("%s: %s, want %s", at, got, want)
		}
	}
}

func TestConfig(t *testing.T) {
	env := map[string]string{}
	value := func(key string) string { return env[key] }
	cfg, err := membership.ConfigFromEnv(value)
	if err != nil || cfg.Mode != membership.ModeDryRun || cfg.MaxReleases != nil {
		t.Fatalf("default: %+v %v", cfg, err)
	}
	for asked, limit := range map[int]int{0: 5, 20: 5, 59: 5, 60: 6, 104: 10, 1000: 100} {
		if got := cfg.ReleaseLimit(asked); got != limit {
			t.Errorf("limit for %d: %d, want %d", asked, got, limit)
		}
	}
	env["SKYMAIL_MEMBERSHIP_CHECK"], env["SKYMAIL_MEMBERSHIP_MAX_RELEASES"] = "on", "0"
	if cfg, err := membership.ConfigFromEnv(value); err != nil || cfg.Mode != membership.ModeOn || cfg.ReleaseLimit(1000) != 0 {
		t.Fatalf("set: %+v %v", cfg, err)
	}
	for key, bad := range map[string]string{"SKYMAIL_MEMBERSHIP_CHECK": "yes", "SKYMAIL_MEMBERSHIP_MAX_RELEASES": "-1"} {
		env := map[string]string{key: bad}
		if _, err := membership.ConfigFromEnv(func(k string) string { return env[k] }); err == nil {
			t.Errorf("%s=%s taken", key, bad)
		}
	}
}

func TestCheck(t *testing.T) {
	ctx := context.Background()
	unavailable := []struct {
		name string
		r    membership.Resolver
	}{{"no core", nil}, {"core down", &fakeCore{down: true}}}
	for _, c := range unavailable {
		_, err := membership.Check(ctx, c.r, person(1))
		var appErr *apperrors.AppError
		if err == nil || !errors.As(membership.Unavailable(err), &appErr) || appErr.Code != "address.membership_unavailable" || appErr.Status != 503 || appErr.RetryAfter != 30 {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	f := &fakeCore{said: map[string]core.Member{person(1): member}}
	if m, err := membership.Check(ctx, f, person(1)); err != nil || m.Ineligible() != "" || m.YK {
		t.Fatalf("%+v %v", m, err)
	}
}

func TestJob(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store := addresses.NewStore(db.Pool)
	f := &fakeCore{said: map[string]core.Member{}}
	clock := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC) // 03:00 in Turkey
	now := func() time.Time { return clock }
	on := membership.Config{Mode: membership.ModeOn}
	metrics := membership.NewMetrics(membership.ModeOn)
	job := membership.NewJob(db.Pool, store, f, now, zerolog.Nop(), on, metrics)
	countQuestions := func() int {
		var n int
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM release_questions`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Four owners: one stays in YK, one leaves YK, one leaves UYELER, one
	// is gone; and a hundred more Members, so core is asked twice.
	give := func(address, owner string, m core.Member) {
		t.Helper()
		f.set(owner, m)
		if _, err := store.AssignMember(ctx, yk, address, owner, membership.Of(m), clock); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmMember(ctx, yk, address, owner, membership.Of(m), clock); err != nil {
			t.Fatal(err)
		}
	}
	give("kalan.yk@yildizskylab.com", person(1), inYK)
	give("yk.den.cikan@yildizskylab.com", person(2), inYK)
	give("uyelikten.cikan@yildizskylab.com", person(3), inYK)
	give("hesabi.giden@yildizskylab.com", person(4), member)
	for i := 0; i < 100; i++ {
		give(fmt.Sprintf("uye%d@yildizskylab.com", i), person(100+i), member)
	}
	f.set(person(2), member)
	f.set(person(3), outsider)
	f.set(person(4), core.Member{})
	state := func(address string) string {
		var s string
		if err := db.Pool.QueryRow(ctx, `SELECT state FROM addresses WHERE address = $1`, address).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	t.Run("core down: nothing changes, and the run is tried again", func(t *testing.T) {
		clock = time.Date(2026, 12, 4, 1, 5, 0, 0, time.UTC)
		f.down = true
		ran, _, err := job.Tick(ctx)
		if !ran || err == nil {
			t.Fatalf("ran %v %v", ran, err)
		}
		for _, a := range []string{"yk.den.cikan@yildizskylab.com", "uyelikten.cikan@yildizskylab.com", "hesabi.giden@yildizskylab.com"} {
			if state(a) != addresses.StateActive {
				t.Fatalf("%s changed", a)
			}
		}
		var questions int
		_ = db.Pool.QueryRow(ctx, `SELECT count(*) FROM release_questions`).Scan(&questions)
		if questions != 0 {
			t.Fatal("a question was opened")
		}
	})

	want := map[string]int{addresses.OutcomeUnchanged: 101, addresses.OutcomeQuestionOpened: 1,
		addresses.OutcomeNotAMember: 1, addresses.OutcomeAccountGone: 1}

	t.Run("a dry run asks core and counts what it would do; nothing changes", func(t *testing.T) {
		f.down = false
		dry := membership.NewJob(db.Pool, store, f, now, zerolog.Nop(), membership.Config{Mode: membership.ModeDryRun}, nil)
		clock = clock.Add(time.Minute)
		ran, report, err := dry.Tick(ctx)
		if !ran || err != nil || report.Mode != membership.ModeDryRun || report.Asked != 104 || report.Releases != 2 || report.Limit != 10 || report.Held {
			t.Fatalf("ran %v %v %+v", ran, err, report)
		}
		if fmt.Sprint(report.Outcomes) != fmt.Sprint(want) {
			t.Fatalf("outcomes %v", report.Outcomes)
		}
		for _, a := range []string{"yk.den.cikan@yildizskylab.com", "uyelikten.cikan@yildizskylab.com", "hesabi.giden@yildizskylab.com"} {
			if state(a) != addresses.StateActive {
				t.Fatalf("%s changed in a dry run", a)
			}
		}
		if countQuestions() != 0 {
			t.Fatal("a dry run opened a question")
		}
		if ran, _, _ := dry.Tick(ctx); ran {
			t.Fatal("a dry run ran twice in an hour")
		}
		// Off: never runs.
		off := membership.NewJob(db.Pool, store, f, now, zerolog.Nop(), membership.Config{Mode: membership.ModeOff}, nil)
		if ran, _, err := off.Tick(ctx); ran || err != nil {
			t.Fatalf("off ran: %v", err)
		}
	})

	t.Run("core answers for everyone first, then each address takes what it said", func(t *testing.T) {
		f.down = false
		f.asked = nil
		clock = clock.Add(membership.TickInterval)
		ran, report, err := job.Tick(ctx)
		if !ran || err != nil {
			t.Fatalf("ran %v %v", ran, err)
		}
		if len(f.asked) != 2 || len(f.asked[0]) != core.MaxResolve || len(f.asked[1]) != 4 || report.Asked != 104 {
			t.Fatalf("asked %d times (%v), report %+v", len(f.asked), len(f.asked[0]), report)
		}
		if fmt.Sprint(report.Outcomes) != fmt.Sprint(want) {
			t.Fatalf("outcomes %v", report.Outcomes)
		}
		if state("uyelikten.cikan@yildizskylab.com") != addresses.StateReleased || state("hesabi.giden@yildizskylab.com") != addresses.StateReleased ||
			state("yk.den.cikan@yildizskylab.com") != addresses.StateActive {
			t.Fatal("states")
		}
	})

	t.Run("once an hour, day and night", func(t *testing.T) {
		f.asked = nil
		clock = clock.Add(membership.TickInterval)
		if ran, _, err := job.Tick(ctx); ran || err != nil || len(f.asked) != 0 {
			t.Fatalf("ran again the same hour: %v %v", ran, err)
		}
		// 13:00 UTC is 16:00 in Turkey: the afternoon's hour runs too, every
		// owner again (a whole round each time).
		clock = time.Date(2026, 12, 4, 13, 0, 0, 0, time.UTC)
		if ran, report, err := job.Tick(ctx); !ran || err != nil || report.Asked != 102 {
			t.Fatalf("next hour: %v %v %+v", ran, err, report)
		}
		clock = clock.Add(time.Hour)
		if ran, _, err := job.Tick(ctx); !ran || err != nil {
			t.Fatalf("the hour after: %v %v", ran, err)
		}
	})

	t.Run("more releases than the brake allows: none is applied, the rest is, and the hour is done", func(t *testing.T) {
		// 102 owners left: the limit is max(5, 10) = 10; eleven leave UYELER
		// (UYELER renamed, a bad answer), one leaves YK.
		for i := 0; i < 11; i++ {
			f.set(person(100+i), outsider)
		}
		f.set(person(1), member)
		clock = time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
		ran, report, err := job.Tick(ctx)
		if !ran || err != nil || !report.Held || report.Releases != 11 || report.Limit != 10 || report.Outcomes[membership.OutcomeHeld] != 11 ||
			report.Outcomes[addresses.OutcomeQuestionOpened] != 1 {
			t.Fatalf("ran %v %v %+v", ran, err, report)
		}
		for i := 0; i < 11; i++ {
			if state(fmt.Sprintf("uye%d@yildizskylab.com", i)) != addresses.StateActive {
				t.Fatalf("uye%d released past the brake", i)
			}
		}
		if state("kalan.yk@yildizskylab.com") != addresses.StateActive || countQuestions() != 2 {
			t.Fatal("what is not a release was not applied")
		}
		// The hour counts as run: not tried again every tick.
		clock = clock.Add(membership.TickInterval)
		if ran, _, _ := job.Tick(ctx); ran {
			t.Fatal("a held run ran again the same hour")
		}
		var b strings.Builder
		_, _ = metrics.WriteTo(&b)
		for _, line := range []string{`skymail_membership_check_runs_total{result="held"} 1`, `skymail_membership_check_runs_total{result="failed"} 1`,
			"skymail_membership_check_releases 11", "skymail_membership_check_release_limit 10", `skymail_membership_check_mode{mode="on"} 1`} {
			if !strings.Contains(b.String(), line+"\n") {
				t.Fatalf("metrics lack %q:\n%s", line, b.String())
			}
		}
		// YK means it: SKYMAIL_MEMBERSHIP_MAX_RELEASES lets the next run through.
		allow := 20
		meant := membership.NewJob(db.Pool, store, f, now, zerolog.Nop(), membership.Config{Mode: membership.ModeOn, MaxReleases: &allow}, nil)
		clock = time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
		ran, report, err = meant.Tick(ctx)
		if !ran || err != nil || report.Held || report.Outcomes[addresses.OutcomeNotAMember] != 11 {
			t.Fatalf("ran %v %v %+v", ran, err, report)
		}
		if state("uye0@yildizskylab.com") != addresses.StateReleased {
			t.Fatal("not released")
		}
	})

	t.Run("the limit is a day's: the releases of the 24 hours before count", func(t *testing.T) {
		// 13 released already today (2, then the meant 11); one more leaves
		// UYELER: within the limit alone, over it with the day's.
		f.set(person(150), outsider)
		clock = time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC)
		ran, report, err := job.Tick(ctx)
		if !ran || err != nil || !report.Held || report.Releases != 1 || report.Recent != 13 || report.Limit != 9 {
			t.Fatalf("ran %v %v %+v", ran, err, report)
		}
		if state("uye50@yildizskylab.com") != addresses.StateActive {
			t.Fatal("released past the day's limit")
		}
		// A day on (the releases older than the window): it goes.
		if _, err := db.Pool.Exec(ctx, `UPDATE audit_log SET at = at - interval '25 hours'`); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(time.Hour)
		ran, report, err = job.Tick(ctx)
		if !ran || err != nil || report.Held || report.Recent != 0 || report.Outcomes[addresses.OutcomeNotAMember] != 1 {
			t.Fatalf("ran %v %v %+v", ran, err, report)
		}
		if state("uye50@yildizskylab.com") != addresses.StateReleased {
			t.Fatal("not released")
		}
	})

	t.Run("another task holding the lock: this one does not run", func(t *testing.T) {
		conn, err := db.Pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, membership.LockName); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = conn.Exec(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, membership.LockName)
		}()
		clock = time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
		f.asked = nil
		if ran, _, err := job.Tick(ctx); ran || err != nil || len(f.asked) != 0 {
			t.Fatalf("ran beside another task: %v %v", ran, err)
		}
	})

	t.Run("run stops with its context", func(t *testing.T) {
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			job.Run(runCtx, time.Hour)
			close(done)
		}()
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not stop")
		}
	})
}
