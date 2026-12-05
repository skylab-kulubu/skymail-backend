package addresses_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

const (
	yk1   = "11111111-1111-4111-8111-111111111111"
	yk2   = "22222222-2222-4222-8222-222222222222"
	alice = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	bob   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
)

var t0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

type auditLine struct {
	Actor  *string
	Action string
	Target string
}

func auditOf(t *testing.T, db *pgxpool.Pool, target string) []auditLine {
	t.Helper()
	rows, err := db.Query(context.Background(), `SELECT actor_sub, action, target FROM audit_log WHERE target = $1 ORDER BY id`, target)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []auditLine
	for rows.Next() {
		var l auditLine
		if err := rows.Scan(&l.Actor, &l.Action, &l.Target); err != nil {
			t.Fatal(err)
		}
		out = append(out, l)
	}
	return out
}

func actions(lines []auditLine) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.Action
	}
	return out
}

// One database for the store's tests; each subtest uses its own addresses
// and people.
func TestStore(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	store := addresses.NewStore(db.Pool)
	ctx := context.Background()

	t.Run("lifecycle", func(t *testing.T) {
		const addr = "kagan.kivanc@yildizskylab.com"
		a, err := store.Assign(ctx, yk1, addr, alice, t0)
		if err != nil || a.State != addresses.StatePending || *a.OwnerSub != alice || a.AssignedBy != yk1 {
			t.Fatalf("assign: %+v %v", a, err)
		}
		if _, err := store.Release(ctx, yk1, addr, t0); !errors.Is(err, addresses.ErrWrongState) {
			t.Fatalf("release a pending address: %v", err)
		}
		if mine, err := store.Mine(ctx, alice); err != nil || mine.Address != addr {
			t.Fatalf("mine while pending: %+v %v", mine, err)
		}
		a, err = store.ConfirmExchange(ctx, yk2, addr, t0.Add(time.Hour))
		if err != nil || a.State != addresses.StateActive || !a.ExchangeConfirmedAt.Equal(t0.Add(time.Hour)) {
			t.Fatalf("confirm: %+v %v", a, err)
		}
		if _, err := store.ConfirmExchange(ctx, yk2, addr, t0); !errors.Is(err, addresses.ErrWrongState) {
			t.Fatalf("confirm twice: %v", err)
		}
		if _, err := store.RequestRemoval(ctx, yk1, addr, t0); !errors.Is(err, addresses.ErrWrongState) {
			t.Fatalf("removal of an active address: %v", err)
		}
		released := t0.Add(48 * time.Hour)
		a, err = store.Release(ctx, yk1, addr, released)
		if err != nil || a.State != addresses.StateReleased || !a.QuarantineUntil.Equal(addresses.QuarantineEnd(released)) || *a.OwnerSub != alice {
			t.Fatalf("release: %+v %v", a, err)
		}
		if _, err := store.Mine(ctx, alice); !errors.Is(err, addresses.ErrNotAssigned) {
			t.Fatalf("mine after release: %v", err)
		}
		// Somebody else during the quarantine: no.
		if _, err := store.Assign(ctx, yk1, addr, bob, released.Add(24*time.Hour)); !errors.Is(err, addresses.ErrQuarantined) {
			t.Fatalf("assign in quarantine: %v", err)
		}
		// The same person comes back: active at once, the alias never left.
		a, err = store.Assign(ctx, yk2, addr, alice, released.Add(24*time.Hour))
		if err != nil || a.State != addresses.StateActive || a.QuarantineUntil != nil || a.ReleasedAt != nil || !a.ExchangeConfirmedAt.Equal(t0.Add(time.Hour)) {
			t.Fatalf("take back: %+v %v", a, err)
		}
		want := []string{addresses.ActionAssigned, addresses.ActionExchangeConfirmed, addresses.ActionReleased, addresses.ActionAssigned}
		lines := auditOf(t, db.Pool, addr)
		if got := actions(lines); !slices.Equal(got, want) {
			t.Fatalf("audit: %v, want %v", got, want)
		}
		if *lines[1].Actor != yk2 {
			t.Fatalf("confirm's actor: %v", *lines[1].Actor)
		}
	})

	t.Run("quarantine ends, someone else gets it, removal", func(t *testing.T) {
		const addr = "ayse.sahin@yildizskylab.com"
		const owner, next = "33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444"
		mustAssignActive(t, store, addr, owner, t0)
		if _, err := store.Release(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		end := addresses.QuarantineEnd(t0)
		if ended, err := store.EndQuarantines(ctx, end.Add(-time.Second)); err != nil || slices.Contains(ended, addr) {
			t.Fatalf("a second early: %v %v", ended, err)
		}
		ended, err := store.EndQuarantines(ctx, end)
		if err != nil || !slices.Contains(ended, addr) {
			t.Fatalf("at the end: %v %v", ended, err)
		}
		if again, err := store.EndQuarantines(ctx, end); err != nil || slices.Contains(again, addr) {
			t.Fatalf("again: %v %v", again, err)
		}
		lines := auditOf(t, db.Pool, addr)
		if last := lines[len(lines)-1]; last.Action != addresses.ActionQuarantineEnded || last.Actor != nil {
			t.Fatalf("the nightly line: %+v", last)
		}
		// Available, its alias still in Exchange: active for the next person.
		a, err := store.Assign(ctx, yk1, addr, next, end.Add(time.Hour))
		if err != nil || a.State != addresses.StateActive || *a.OwnerSub != next {
			t.Fatalf("assign available: %+v %v", a, err)
		}
		if _, err := store.Release(ctx, yk1, addr, end.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmRemoved(ctx, yk1, addr, end); !errors.Is(err, addresses.ErrWrongState) {
			t.Fatalf("confirm-removed without a request: %v", err)
		}
		a, err = store.RequestRemoval(ctx, yk2, addr, end.Add(3*time.Hour))
		if err != nil || a.RemovalRequestedAt == nil || *a.RemovalRequestedBy != yk2 || a.State != addresses.StateReleased {
			t.Fatalf("request removal: %+v %v", a, err)
		}
		if again, err := store.RequestRemoval(ctx, yk1, addr, end.Add(4*time.Hour)); err != nil || !again.RemovalRequestedAt.Equal(*a.RemovalRequestedAt) {
			t.Fatalf("request removal again: %+v %v", again, err)
		}
		plan, err := store.Plan(ctx, end)
		if err != nil || !planRemoves(plan, addr) || plan.ExchangeMode != addresses.ExchangeManual {
			t.Fatalf("plan: %+v %v", plan, err)
		}
		// The plan says the mode, so YK's screen need not guess it.
		addresses.SetExchangeMode(addresses.ExchangeAuto)
		plan, err = store.Plan(ctx, end)
		addresses.SetExchangeMode(addresses.ExchangeManual)
		if err != nil || plan.ExchangeMode != addresses.ExchangeAuto {
			t.Fatalf("plan in auto mode: %+v %v", plan, err)
		}
		a, err = store.ConfirmRemoved(ctx, yk1, addr, end.Add(5*time.Hour))
		if err != nil || a.State != addresses.StateRemoved || a.QuarantineUntil == nil {
			t.Fatalf("confirm removed: %+v %v", a, err)
		}
		if plan, _ := store.Plan(ctx, end); planRemoves(plan, addr) {
			t.Fatal("a removed address is still in the plan")
		}
		// Removed, quarantine running: only the last owner, and pending
		// (the alias must be added again).
		if _, err := store.Assign(ctx, yk1, addr, owner, end.Add(6*time.Hour)); !errors.Is(err, addresses.ErrQuarantined) {
			t.Fatalf("removed, quarantine running: %v", err)
		}
		a, err = store.Assign(ctx, yk1, addr, next, end.Add(6*time.Hour))
		if err != nil || a.State != addresses.StatePending || a.RemovedAt != nil || a.RemovalRequestedAt != nil || a.ExchangeConfirmedAt != nil {
			t.Fatalf("removed, back to its owner: %+v %v", a, err)
		}
		got := actions(auditOf(t, db.Pool, addr))
		want := []string{
			addresses.ActionAssigned, addresses.ActionExchangeConfirmed, addresses.ActionReleased, addresses.ActionQuarantineEnded,
			addresses.ActionAssigned, addresses.ActionReleased, addresses.ActionRemovalRequested, addresses.ActionRemoved, addresses.ActionAssigned,
		}
		if !slices.Equal(got, want) {
			t.Fatalf("audit: %v, want %v", got, want)
		}
	})

	t.Run("one live address per person; one person per address", func(t *testing.T) {
		const person = "55555555-5555-4555-8555-555555555555"
		if _, err := store.Assign(ctx, yk1, "ali.veli@yildizskylab.com", person, t0); err != nil {
			t.Fatal(err)
		}
		_, err := store.Assign(ctx, yk1, "ali.veli2@yildizskylab.com", person, t0)
		if !errors.Is(err, addresses.ErrOwnerHasAddress) {
			t.Fatalf("second address: %v", err)
		}
		if _, err := store.Assign(ctx, yk1, "ali.veli@yildizskylab.com", "66666666-6666-4666-8666-666666666666", t0); !errors.Is(err, addresses.ErrTaken) {
			t.Fatalf("someone else's pending address: %v", err)
		}
		if lines := auditOf(t, db.Pool, "ali.veli2@yildizskylab.com"); len(lines) != 0 {
			t.Fatalf("a refused change was audited: %v", lines)
		}
		// The database says so too, whatever the code checks.
		_, err = db.Pool.Exec(ctx, `INSERT INTO addresses (address, owner_sub, state, assigned_by, assigned_at) VALUES ('x.y@yildizskylab.com', $1, 'pending', $2, now())`, person, yk1)
		if err == nil {
			t.Fatal("the unique index let a second live address in")
		}
	})

	t.Run("cancel a pending assignment", func(t *testing.T) {
		const addr, person = "yazim.hatasi@yildizskylab.com", "77777777-7777-4777-8777-777777777777"
		if _, err := store.Assign(ctx, yk1, addr, person, t0); err != nil {
			t.Fatal(err)
		}
		if plan, _ := store.Plan(ctx, t0); !planAdds(plan, addr) {
			t.Fatal("a pending address is not in the plan")
		}
		if err := store.Cancel(ctx, yk2, addr); err != nil {
			t.Fatal(err)
		}
		if err := store.Cancel(ctx, yk2, addr); !errors.Is(err, addresses.ErrNotFound) {
			t.Fatalf("cancel twice: %v", err)
		}
		// Free at once, no quarantine.
		if _, err := store.Assign(ctx, yk1, addr, "88888888-8888-4888-8888-888888888888", t0); err != nil {
			t.Fatal(err)
		}
		if got := actions(auditOf(t, db.Pool, addr)); !slices.Equal(got, []string{addresses.ActionAssigned, addresses.ActionCancelled, addresses.ActionAssigned}) {
			t.Fatalf("audit: %v", got)
		}
		mustAssignActive(t, store, "aktif.kisi@yildizskylab.com", "99999999-9999-4999-8999-999999999999", t0)
		if err := store.Cancel(ctx, yk1, "aktif.kisi@yildizskylab.com"); !errors.Is(err, addresses.ErrWrongState) {
			t.Fatalf("cancel an active address: %v", err)
		}
	})

	t.Run("cancelling a reassignment restores the quarantine", func(t *testing.T) {
		const addr = "geri.donen@yildizskylab.com"
		const a, b = "a0a0a0a0-a0a0-4a0a-8a0a-a0a0a0a0a0a0", "b0b0b0b0-b0b0-4b0b-8b0b-b0b0b0b0b0b0"
		mustAssignActive(t, store, addr, a, t0)
		released, err := store.Release(ctx, yk1, addr, t0)
		if err != nil {
			t.Fatal(err)
		}
		asked, err := store.RequestRemoval(ctx, yk2, addr, t0.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		// A comes back while removal was asked: pending, the alias may be gone.
		back, err := store.Assign(ctx, yk1, addr, a, t0.Add(2*time.Hour))
		if err != nil || back.State != addresses.StatePending || back.QuarantineUntil != nil {
			t.Fatalf("take back: %+v %v", back, err)
		}
		if err := store.Cancel(ctx, yk1, addr); err != nil {
			t.Fatal(err)
		}
		found, err := store.Lookup(ctx, []string{addr})
		row := found[addr]
		if err != nil || row.State != addresses.StateReleased || *row.OwnerSub != a ||
			!row.QuarantineUntil.Equal(*released.QuarantineUntil) || !row.ReleasedAt.Equal(*released.ReleasedAt) ||
			!row.RemovalRequestedAt.Equal(*asked.RemovalRequestedAt) || *row.RemovalRequestedBy != yk2 ||
			!row.ExchangeConfirmedAt.Equal(t0) {
			t.Fatalf("restored: %+v %v", row, err)
		}
		// The quarantine still holds: B cannot have A's mail.
		if _, err := store.Assign(ctx, yk1, addr, b, t0.Add(3*time.Hour)); !errors.Is(err, addresses.ErrQuarantined) {
			t.Fatalf("B during A's quarantine: %v", err)
		}
		if plan, _ := store.Plan(ctx, t0); !planRemoves(plan, addr) || planAdds(plan, addr) {
			t.Fatalf("the removal request is not back in the plan: %+v", plan)
		}
		// Removed, then A again and cancelled: removed again.
		if _, err := store.ConfirmRemoved(ctx, yk1, addr, t0.Add(4*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Assign(ctx, yk1, addr, a, t0.Add(5*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := store.Cancel(ctx, yk1, addr); err != nil {
			t.Fatal(err)
		}
		found, _ = store.Lookup(ctx, []string{addr})
		if row := found[addr]; row.State != addresses.StateRemoved || row.QuarantineUntil == nil || row.RemovedAt == nil {
			t.Fatalf("restored removed: %+v", row)
		}
		if _, err := store.Assign(ctx, yk1, addr, b, t0.Add(6*time.Hour)); !errors.Is(err, addresses.ErrQuarantined) {
			t.Fatalf("B after the second cancel: %v", err)
		}
		// Confirmed in Exchange, the history is dropped.
		if _, err := store.Assign(ctx, yk1, addr, a, t0.Add(7*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmExchange(ctx, yk1, addr, t0.Add(8*time.Hour)); err != nil {
			t.Fatal(err)
		}
		var previous *string
		if err := db.Pool.QueryRow(ctx, `SELECT previous::text FROM addresses WHERE address = $1`, addr).Scan(&previous); err != nil || previous != nil {
			t.Fatalf("previous after confirm: %v %v", previous, err)
		}
	})

	t.Run("refused addresses", func(t *testing.T) {
		for addr, want := range map[string]error{
			"info@yildizskylab.com":         addresses.ErrReserved,
			"yk@yildizskylab.com":           addresses.ErrReserved,
			"kagan.kivanc@gmail.com":        addresses.ErrInvalid,
			"kağan.kıvanç@yildizskylab.com": addresses.ErrInvalid,
		} {
			if _, err := store.Assign(ctx, yk1, addr, "abababab-abab-4bab-8bab-abababababab", t0); !errors.Is(err, want) {
				t.Errorf("%s: %v, want %v", addr, err, want)
			}
		}
		// The database refuses another domain or upper case too.
		for _, raw := range []string{"x@gmail.com", "UPPER@yildizskylab.com", "a..b@yildizskylab.com"} {
			if _, err := db.Pool.Exec(ctx, `INSERT INTO addresses (address, owner_sub, state, assigned_by, assigned_at) VALUES ($1, 'p', 'pending', 'a', now())`, raw); err == nil {
				t.Errorf("%s: the domain CHECK let it in", raw)
			}
		}
	})

	t.Run("not found", func(t *testing.T) {
		if _, err := store.ConfirmExchange(ctx, yk1, "yok.boyle@yildizskylab.com", t0); !errors.Is(err, addresses.ErrNotFound) {
			t.Fatalf("%v", err)
		}
	})

	t.Run("list and lookup", func(t *testing.T) {
		all, err := store.List(ctx, addresses.Filter{})
		if err != nil || len(all) == 0 {
			t.Fatalf("%v %v", all, err)
		}
		for i := 1; i < len(all); i++ {
			if all[i-1].Address >= all[i].Address {
				t.Fatal("not by address")
			}
		}
		pending, err := store.List(ctx, addresses.Filter{States: []string{addresses.StatePending}})
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range pending {
			if a.State != addresses.StatePending {
				t.Fatalf("filter: %+v", a)
			}
		}
		found, err := store.Lookup(ctx, []string{"kagan.kivanc@yildizskylab.com", "hic.yok@yildizskylab.com"})
		if err != nil || len(found) != 1 || found["kagan.kivanc@yildizskylab.com"].State != addresses.StateActive {
			t.Fatalf("lookup: %v %v", found, err)
		}
	})

	t.Run("sweep runs at once and stops with its context", func(t *testing.T) {
		sweepCtx, cancel := context.WithCancel(ctx)
		runs := make(chan error, 4)
		done := make(chan struct{})
		go func() {
			addresses.Sweep(sweepCtx, store, time.Hour, func() time.Time { return t0 }, func(_ []string, err error) { runs <- err })
			close(done)
		}()
		if err := <-runs; err != nil {
			t.Fatal(err)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Sweep did not stop")
		}
	})

	// Mail is classified by the owner an address had when it arrived
	// (ticket 13): the stretches start when the address becomes active and
	// end when it is released; pending, quarantine and cancel make none.
	t.Run("ownership periods", func(t *testing.T) {
		const addr = "donem.sahip@yildizskylab.com"
		const (
			dave  = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
			carol = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
		)
		day := func(n int) time.Time { return t0.Add(time.Duration(n) * 24 * time.Hour) }
		if _, err := store.Assign(ctx, yk1, addr, dave, day(0)); err != nil {
			t.Fatal(err)
		}
		periods, err := store.Periods(ctx, []string{addr})
		if err != nil || len(periods[addr]) != 0 {
			t.Fatalf("pending made a period: %v %v", periods, err)
		}
		if _, err := store.ConfirmExchange(ctx, yk1, addr, day(1)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Release(ctx, yk1, addr, day(10)); err != nil {
			t.Fatal(err)
		}
		// Alice takes it back during her quarantine: straight to active.
		if _, err := store.Assign(ctx, yk1, addr, dave, day(20)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Release(ctx, yk1, addr, day(30)); err != nil {
			t.Fatal(err)
		}
		// After the quarantine, someone else; YK asked for removal first, so
		// it is pending again, and cancelling makes no period.
		if _, err := store.EndQuarantines(ctx, day(30).AddDate(1, 0, 1)); err != nil {
			t.Fatal(err)
		}
		late := day(30).AddDate(1, 0, 2)
		if _, err := store.RequestRemoval(ctx, yk1, addr, late); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Assign(ctx, yk1, addr, carol, late); err != nil {
			t.Fatal(err)
		}
		if err := store.Cancel(ctx, yk1, addr); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Assign(ctx, yk1, addr, carol, late.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmExchange(ctx, yk1, addr, late.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		periods, err = store.Periods(ctx, []string{addr, "nobody@yildizskylab.com"})
		if err != nil {
			t.Fatal(err)
		}
		got := periods[addr]
		if len(periods) != 1 || len(got) != 3 {
			t.Fatalf("periods: %+v", periods)
		}
		type want struct {
			owner       string
			from, until time.Time
		}
		for i, w := range []want{{dave, day(1), day(10)}, {dave, day(20), day(30)}, {carol, late.Add(2 * time.Hour), time.Time{}}} {
			p := got[i]
			if *p.OwnerSub != w.owner || !p.From.Equal(w.from) || (w.until.IsZero() != (p.Until == nil)) || (p.Until != nil && !p.Until.Equal(w.until)) {
				t.Fatalf("period %d: %+v, want %+v", i, p, w)
			}
		}
		for _, c := range []struct {
			at    time.Time
			owner string
		}{
			{day(0), ""}, {day(1), dave}, {day(9), dave}, {day(10), ""}, {day(15), ""},
			{day(25), dave}, {day(31), ""}, {late.Add(time.Hour), ""}, {late.Add(3 * time.Hour), carol},
		} {
			owner := ""
			for _, p := range got {
				if p.Covers(c.at) {
					owner = *p.OwnerSub
				}
			}
			if owner != c.owner {
				t.Fatalf("owner at %s: %q, want %q", c.at, owner, c.owner)
			}
		}
	})
}

func mustAssignActive(t *testing.T, store *addresses.Store, addr, owner string, at time.Time) {
	t.Helper()
	if _, err := store.Assign(context.Background(), yk1, addr, owner, at); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConfirmExchange(context.Background(), yk1, addr, at); err != nil {
		t.Fatal(err)
	}
}

func planAdds(plan addresses.ExchangePlan, addr string) bool {
	for _, a := range plan.Add {
		if a.Address == addr {
			return true
		}
	}
	return false
}

func planRemoves(plan addresses.ExchangePlan, addr string) bool {
	for _, a := range plan.Remove {
		if a.Address == addr {
			return true
		}
	}
	return false
}
