package membership_test

import (
	"context"
	"errors"
	"fmt"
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
	// 04:00 in Turkey is 01:00 UTC.
	for at, want := range map[time.Time]time.Time{
		time.Date(2026, 12, 4, 0, 59, 0, 0, time.UTC): {},
		time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC):  time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC),
		// 20:00 UTC is 23:00 in Turkey: the day's run is due since 04:00.
		time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC): time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC),
		// 23:30 UTC is 02:30 the next day in Turkey: not yet due.
		time.Date(2026, 12, 4, 23, 30, 0, 0, time.UTC): {},
	} {
		if got := membership.DueSince(at); !got.Equal(want) {
			t.Errorf("%s: %s, want %s", at, got, want)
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
	job := membership.NewJob(db.Pool, store, f, func() time.Time { return clock }, zerolog.Nop())

	// Four owners: one stays in YK, one leaves YK, one leaves UYELER, one
	// is gone; and a hundred more Members, so core is asked twice.
	give := func(address, owner string, m core.Member) {
		t.Helper()
		f.set(owner, m)
		if _, err := store.AssignMember(ctx, yk, address, owner, membership.Of(m), clock); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmExchange(ctx, yk, address, clock); err != nil {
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

	t.Run("not before 04:00 in Turkey", func(t *testing.T) {
		if ran, _, err := job.Tick(ctx); ran || err != nil || len(f.asked) != 0 {
			t.Fatalf("ran %v %v, asked %d", ran, err, len(f.asked))
		}
	})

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
		want := map[string]int{addresses.OutcomeUnchanged: 101, addresses.OutcomeQuestionOpened: 1,
			addresses.OutcomeNotAMember: 1, addresses.OutcomeAccountGone: 1}
		if fmt.Sprint(report.Outcomes) != fmt.Sprint(want) {
			t.Fatalf("outcomes %v", report.Outcomes)
		}
		if state("uyelikten.cikan@yildizskylab.com") != addresses.StateReleased || state("hesabi.giden@yildizskylab.com") != addresses.StateReleased ||
			state("yk.den.cikan@yildizskylab.com") != addresses.StateActive {
			t.Fatal("states")
		}
	})

	t.Run("once a day", func(t *testing.T) {
		f.asked = nil
		clock = clock.Add(10 * time.Hour)
		if ran, _, err := job.Tick(ctx); ran || err != nil || len(f.asked) != 0 {
			t.Fatalf("ran again the same day: %v %v", ran, err)
		}
		clock = time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)
		if ran, _, err := job.Tick(ctx); !ran || err != nil {
			t.Fatalf("next day: %v %v", ran, err)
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
		clock = time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC)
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
