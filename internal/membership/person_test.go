package membership_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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
	r, err := personInTx(t, db.Pool, job(membership.ModeOn), person(99), clock)
	if err != nil || r.Owner || len(f.asked) != 0 {
		t.Fatalf("not an owner: %+v %v asked %v", r, err, f.asked)
	}
	// Off: nothing.
	if _, err := personInTx(t, db.Pool, job(membership.ModeOff), person(1), clock); !errors.Is(err, membership.ErrOff) {
		t.Fatalf("off: %v", err)
	}
	// Left YK, dry run: counted, nothing changes.
	f.set(person(1), member)
	r, err = personInTx(t, db.Pool, job(membership.ModeDryRun), person(1), clock)
	if err != nil || !r.Owner || r.Outcomes[addresses.OutcomeQuestionOpened] != 1 {
		t.Fatalf("dry run: %+v %v", r, err)
	}
	var questions int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM release_questions`).Scan(&questions); err != nil || questions != 0 {
		t.Fatalf("a dry run opened %d questions (%v)", questions, err)
	}
	// On: YK is asked.
	r, err = personInTx(t, db.Pool, job(membership.ModeOn), person(1), clock)
	if err != nil || r.Outcomes[addresses.OutcomeQuestionOpened] != 1 {
		t.Fatalf("left YK: %+v %v", r, err)
	}
	// core down: an error, nothing changes.
	f.set(person(2), outsider)
	f.down = true
	if _, err := personInTx(t, db.Pool, job(membership.ModeOn), person(2), clock); err == nil || state("uyelikten.cikan@yildizskylab.com") != addresses.StateActive {
		t.Fatalf("core down: %v %s", err, state("uyelikten.cikan@yildizskylab.com"))
	}
	f.down = false
	// The check is the event's transaction's: rolled back, nothing changed.
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := job(membership.ModeOn).Person(ctx, tx, person(2), clock); err != nil || r.Outcomes[addresses.OutcomeNotAMember] != 1 {
		t.Fatalf("in a transaction: %+v %v", r, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if state("uyelikten.cikan@yildizskylab.com") != addresses.StateActive {
		t.Fatal("a rolled-back event released the address")
	}
	// Left the club: released.
	r, err = personInTx(t, db.Pool, job(membership.ModeOn), person(2), clock)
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
		r, err := personInTx(t, db.Pool, job(membership.ModeOn), person(10+i), clock.Add(time.Minute))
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
	// A pool smaller than the events at once (as on a small task): each
	// check uses only its event's connection, so none waits for another.
	cfg, err := pgxpool.ParseConfig(db.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 3
	small, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(small.Close)
	store = addresses.NewStore(small)
	job := membership.NewJob(small, store, f, func() time.Time { return clock }, zerolog.Nop(), membership.Config{Mode: membership.ModeOn}, nil)
	start := make(chan struct{})
	type result struct {
		r   membership.PersonReport
		err error
	}
	results := make(chan result, 6)
	for i := 0; i < 6; i++ {
		go func(sub string) {
			<-start
			r, err := personInTx(t, small, job, sub, clock)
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

// The hourly check and an event share the release lock. While the check
// holds it, the event fails as transient (ErrReleaseLockBusy) and changes
// nothing; tried again once the check let it go, it releases. While an
// event holds it (its transaction not committed), the check waits, and
// counts the event's release once it is committed: neither slips between
// the other's count and its releases.
func TestPersonAndCheckShareTheReleaseLock(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store := addresses.NewStore(db.Pool)
	f := &fakeCore{said: map[string]core.Member{}}
	clock := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 8; i++ {
		owner := person(30 + i)
		f.set(owner, member)
		address := "kilit" + string(rune('a'+i)) + "@yildizskylab.com"
		if _, err := store.AssignMember(ctx, yk, address, owner, membership.Of(member), clock); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmMember(ctx, yk, address, owner, membership.Of(member), clock); err != nil {
			t.Fatal(err)
		}
	}
	state := func(address string) string {
		var s string
		if err := db.Pool.QueryRow(ctx, `SELECT state FROM addresses WHERE address = $1`, address).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	job := membership.NewJob(db.Pool, store, f, func() time.Time { return clock }, zerolog.Nop(), membership.Config{Mode: membership.ModeOn}, nil)

	// The check holds the lock (its transaction, as withReleaseLock
	// takes it): the event waits for nothing and changes nothing.
	f.set(person(30), outsider)
	check, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := check.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, membership.ReleaseLockName); err != nil {
		t.Fatal(err)
	}
	event, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err := job.Person(ctx, event, person(30), clock); !errors.Is(err, membership.ErrReleaseLockBusy) {
		t.Fatalf("while the check holds the lock: %v", err)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("the event waited %s for the lock", took)
	}
	_ = event.Rollback(ctx)
	if state("kilita@yildizskylab.com") != addresses.StateActive {
		t.Fatal("the event released while the check held the lock")
	}
	if err := check.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if r, err := personInTx(t, db.Pool, job, person(30), clock); err != nil || r.Outcomes[addresses.OutcomeNotAMember] != 1 ||
		state("kilita@yildizskylab.com") != addresses.StateReleased {
		t.Fatalf("tried again after the check: %+v %v", r, err)
	}

	// An event holds the lock: the check waits for its commit and counts
	// its release.
	f.set(person(31), outsider)
	event, err = db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := job.Person(ctx, event, person(31), clock); err != nil || r.Outcomes[addresses.OutcomeNotAMember] != 1 {
		t.Fatalf("the event: %+v %v", r, err)
	}
	type result struct {
		r   membership.Report
		err error
	}
	done := make(chan result, 1)
	go func() {
		r, err := job.Check(ctx, clock)
		done <- result{r, err}
	}()
	select {
	case got := <-done:
		t.Fatalf("the check did not wait for the event's lock: %+v %v", got.r, got.err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := event.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil || got.r.Recent != 2 || got.r.Held {
			t.Fatalf("the check after the event: %+v %v (want the event's release counted: recent 2)", got.r, got.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the check never ran after the event committed")
	}
	if state("kilitb@yildizskylab.com") != addresses.StateReleased {
		t.Fatal("the event's release was lost")
	}
}

// personInTx runs j.Person in a transaction of its own, as the consumer
// does: committed when it answers, rolled back otherwise; a release lock
// another holds is tried again, as the consumer tries the event again.
func personInTx(t *testing.T, pool *pgxpool.Pool, j *membership.Job, sub string, now time.Time) (membership.PersonReport, error) {
	t.Helper()
	ctx := context.Background()
	for {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return membership.PersonReport{}, err
		}
		r, err := j.Person(ctx, tx, sub, now)
		if err != nil {
			_ = tx.Rollback(ctx)
			if errors.Is(err, membership.ErrReleaseLockBusy) {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			return r, err
		}
		return r, tx.Commit(ctx)
	}
}
