package membership_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/membership"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// One person's check, for core's member events: the hourly check's rule on
// that person's addresses alone, core asked only for an owner; a dry run
// counts; off does nothing; core down changes nothing; the brake holds a
// release past the check's limit, counting the releases SkyMail made in the
// check's window (24 hours).
func TestPerson(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store := addresses.NewStore(db.Pool)
	f := &fakeCore{said: map[string]core.Member{}}
	clock := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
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
	give("yk.den.cikan@yildizskylab.com", person(1), inYK)
	give("uyelikten.cikan@yildizskylab.com", person(2), member)
	for i := 0; i < 6; i++ {
		give("uye"+string(rune('a'+i))+"@yildizskylab.com", person(10+i), member)
	}
	state := func(address string) string {
		var s string
		if err := db.Pool.QueryRow(ctx, `SELECT state FROM addresses WHERE address = $1`, address).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	job := func(mode membership.Mode) *membership.Job {
		return membership.NewJob(db.Pool, store, f, func() time.Time { return clock }, zerolog.Nop(), membership.Config{Mode: mode}, nil)
	}

	// Not an owner: core is not asked.
	f.asked = nil
	r, err := job(membership.ModeOn).Person(ctx, person(99), clock)
	if err != nil || r.Owner || len(f.asked) != 0 {
		t.Fatalf("not an owner: %+v %v asked %v", r, err, f.asked)
	}
	// Off: nothing.
	if _, err := job(membership.ModeOff).Person(ctx, person(1), clock); !errors.Is(err, membership.ErrOff) {
		t.Fatalf("off: %v", err)
	}
	// Left YK, dry run: counted, nothing changes.
	f.set(person(1), member)
	r, err = job(membership.ModeDryRun).Person(ctx, person(1), clock)
	if err != nil || !r.Owner || r.Outcomes[addresses.OutcomeQuestionOpened] != 1 {
		t.Fatalf("dry run: %+v %v", r, err)
	}
	var questions int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM release_questions`).Scan(&questions); err != nil || questions != 0 {
		t.Fatalf("a dry run opened %d questions (%v)", questions, err)
	}
	// On: YK is asked.
	r, err = job(membership.ModeOn).Person(ctx, person(1), clock)
	if err != nil || r.Outcomes[addresses.OutcomeQuestionOpened] != 1 {
		t.Fatalf("left YK: %+v %v", r, err)
	}
	// core down: an error, nothing changes.
	f.set(person(2), outsider)
	f.down = true
	if _, err := job(membership.ModeOn).Person(ctx, person(2), clock); err == nil || state("uyelikten.cikan@yildizskylab.com") != addresses.StateActive {
		t.Fatalf("core down: %v %s", err, state("uyelikten.cikan@yildizskylab.com"))
	}
	f.down = false
	// Left the club: released.
	r, err = job(membership.ModeOn).Person(ctx, person(2), clock)
	if err != nil || r.Outcomes[addresses.OutcomeNotAMember] != 1 || state("uyelikten.cikan@yildizskylab.com") != addresses.StateReleased {
		t.Fatalf("left the club: %+v %v", r, err)
	}
	// The brake: 8 owners, limit max(5, 10%) = 5; one release made in the
	// window, four more go, the fifth and sixth are held.
	for i := 0; i < 6; i++ {
		f.set(person(10+i), outsider)
	}
	held := 0
	for i := 0; i < 6; i++ {
		r, err := job(membership.ModeOn).Person(ctx, person(10+i), clock.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		held += r.Outcomes[membership.OutcomeHeld]
	}
	if held != 2 {
		t.Fatalf("held %d, want 2 (5 releases in the window)", held)
	}
}

// Events handled at once cannot pass the limit together: the count and the
// release are made under the release lock. Eight owners (limit 5), six
// leave the club at once: five are released, one is held.
func TestPersonConcurrentBrake(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store := addresses.NewStore(db.Pool)
	f := &fakeCore{said: map[string]core.Member{}}
	clock := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 8; i++ {
		owner := person(20 + i)
		f.set(owner, member)
		address := "es" + string(rune('a'+i)) + "@yildizskylab.com"
		if _, err := store.AssignMember(ctx, yk, address, owner, membership.Of(member), clock); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmMember(ctx, yk, address, owner, membership.Of(member), clock); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 6; i++ {
		f.set(person(20+i), outsider)
	}
	job := membership.NewJob(db.Pool, store, f, func() time.Time { return clock }, zerolog.Nop(), membership.Config{Mode: membership.ModeOn}, nil)
	start := make(chan struct{})
	type result struct {
		r   membership.PersonReport
		err error
	}
	results := make(chan result, 6)
	for i := 0; i < 6; i++ {
		go func(sub string) {
			<-start
			r, err := job.Person(ctx, sub, clock)
			results <- result{r, err}
		}(person(20 + i))
	}
	close(start)
	released, held := 0, 0
	for i := 0; i < 6; i++ {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		released += got.r.Outcomes[addresses.OutcomeNotAMember]
		held += got.r.Outcomes[membership.OutcomeHeld]
	}
	if released != 5 || held != 1 {
		t.Fatalf("released %d, held %d; want 5 and 1", released, held)
	}
}
