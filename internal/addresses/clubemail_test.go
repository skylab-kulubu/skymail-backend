package addresses_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// syncRow is a person's club_email_sync row as the tests read it; "" for a
// null address.
type syncRow struct {
	Want    string
	Version int64
	Synced  string
	Erased  bool
}

func syncOf(t *testing.T, db *pgxpool.Pool, owner string) (syncRow, bool) {
	t.Helper()
	var r syncRow
	var want, synced *string
	err := db.QueryRow(context.Background(), `SELECT want_address, want_version, synced_address, owner_erased
		FROM club_email_sync WHERE owner_sub = $1`, owner).Scan(&want, &r.Version, &synced, &r.Erased)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false
	}
	if err != nil {
		t.Fatal(err)
	}
	if want != nil {
		r.Want = *want
	}
	if synced != nil {
		r.Synced = *synced
	}
	return r, true
}

// The club e-mail sync's outbox (ticket 32; the design §5): each transition
// of the address state machine writes, in its own transaction, what the
// owner's account should carry; pending never.
func TestClubEmailOutbox(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	store := addresses.NewStore(db.Pool).WithAccountSync()
	// The same database as a task whose sync does not write (off, dry-run).
	quiet := addresses.NewStore(db.Pool)
	ctx := context.Background()
	person := func(n int) string { return fmt.Sprintf("%08d-0000-4000-8c00-000000000000", n) }
	at := func(minutes int) time.Time { return t0.Add(time.Duration(minutes) * time.Minute) }
	expect := func(t *testing.T, owner string, want syncRow) {
		t.Helper()
		got, ok := syncOf(t, db.Pool, owner)
		if !ok || got != want {
			t.Fatalf("%s: %+v (row %v), want %+v", owner, got, ok, want)
		}
	}
	expectNone := func(t *testing.T, owner string) {
		t.Helper()
		if got, ok := syncOf(t, db.Pool, owner); ok {
			t.Fatalf("%s: a row %+v", owner, got)
		}
	}
	markSynced := func(t *testing.T, owner, address string) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, `UPDATE club_email_sync SET synced_address = $2, synced_version = want_version
			WHERE owner_sub = $1`, owner, address); err != nil {
			t.Fatal(err)
		}
	}
	syncState := func(t *testing.T, address string) *addresses.AccountSync {
		t.Helper()
		return get(t, store, address).AccountSync
	}

	t.Run("pending is never wanted; confirm-exchange wants the address", func(t *testing.T) {
		const addr = "esitleme.bir@yildizskylab.com"
		p := person(1)
		if _, err := store.AssignMember(ctx, yk1, addr, p, plainMember, at(0)); err != nil {
			t.Fatal(err)
		}
		expectNone(t, p)
		if s := syncState(t, addr); s != nil {
			t.Fatalf("a pending address has a sync state: %+v", s)
		}
		a, err := store.ConfirmMember(ctx, yk1, addr, p, plainMember, at(1))
		if err != nil {
			t.Fatal(err)
		}
		expect(t, p, syncRow{Want: addr, Version: 1})
		if a.AccountSync == nil || a.AccountSync.State != addresses.AccountPending || a.AccountSync.ErrorClass != nil {
			t.Fatalf("confirm's answer: %+v", a.AccountSync)
		}
		mine, err := store.Mine(ctx, p)
		if err != nil || mine.AccountSync == nil || mine.AccountSync.State != addresses.AccountPending {
			t.Fatalf("mine: %+v %v", mine.AccountSync, err)
		}
		// The sync off or a dry run: the outbox is written all the same, the
		// address says nothing of the account.
		if a := get(t, quiet, addr); a.AccountSync != nil {
			t.Fatalf("a quiet sync's list: %+v", a.AccountSync)
		}
		if mine, err := quiet.Mine(ctx, p); err != nil || mine.AccountSync != nil {
			t.Fatalf("a quiet sync's mine: %+v %v", mine.AccountSync, err)
		}
	})

	t.Run("the account sync state of an active address: synced, failed with its class", func(t *testing.T) {
		const addr = "esitleme.bir@yildizskylab.com"
		p := person(1)
		if _, err := db.Pool.Exec(ctx, `UPDATE club_email_sync SET last_error_class = 'address_taken' WHERE owner_sub = $1`, p); err != nil {
			t.Fatal(err)
		}
		if s := syncState(t, addr); s == nil || s.State != addresses.AccountFailed || s.ErrorClass == nil || *s.ErrorClass != "address_taken" {
			t.Fatalf("failed: %+v", s)
		}
		// The person sees it failed; why is YK's.
		if mine, err := store.Mine(ctx, p); err != nil || mine.AccountSync == nil || mine.AccountSync.State != addresses.AccountFailed || mine.AccountSync.ErrorClass != nil {
			t.Fatalf("mine: %+v %v", mine.AccountSync, err)
		}
		markSynced(t, p, addr)
		if _, err := db.Pool.Exec(ctx, `UPDATE club_email_sync SET last_error_class = NULL WHERE owner_sub = $1`, p); err != nil {
			t.Fatal(err)
		}
		if s := syncState(t, addr); s == nil || s.State != addresses.AccountSynced || s.ErrorClass != nil {
			t.Fatalf("synced: %+v", s)
		}
	})

	t.Run("release then the same address back in the same minute: the last request is wanted, written once more", func(t *testing.T) {
		const addr = "esitleme.bir@yildizskylab.com"
		p := person(1)
		if _, err := store.Release(ctx, yk1, addr, at(2)); err != nil {
			t.Fatal(err)
		}
		expect(t, p, syncRow{Want: "", Version: 2, Synced: addr})
		if s := syncState(t, addr); s != nil {
			t.Fatalf("a released address has a sync state: %+v", s)
		}
		a, err := store.AssignMember(ctx, yk1, addr, p, plainMember, at(2))
		if err != nil || a.State != addresses.StateActive {
			t.Fatalf("back: %+v %v", a, err)
		}
		// Wanted again: written once more (an idempotent PUT), whatever the
		// outbox thought was on the account.
		expect(t, p, syncRow{Want: addr, Version: 3})
		if a.AccountSync == nil || a.AccountSync.State != addresses.AccountPending {
			t.Fatalf("back: %+v", a.AccountSync)
		}
		markSynced(t, p, addr)
	})

	t.Run("let go, then another address: pending wants nothing, its confirmation the new one", func(t *testing.T) {
		const addr, other = "esitleme.bir@yildizskylab.com", "esitleme.yeni@yildizskylab.com"
		p := person(1)
		if _, err := store.Release(ctx, yk1, addr, at(3)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AssignMember(ctx, yk1, other, p, plainMember, at(3)); err != nil {
			t.Fatal(err)
		}
		expect(t, p, syncRow{Want: "", Version: 4, Synced: addr})
		if err := store.Cancel(ctx, yk1, other); err != nil {
			t.Fatal(err)
		}
		expect(t, p, syncRow{Want: "", Version: 4, Synced: addr})
		if _, err := store.AssignMember(ctx, yk1, other, p, plainMember, at(4)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmMember(ctx, yk1, other, p, plainMember, at(4)); err != nil {
			t.Fatal(err)
		}
		expect(t, p, syncRow{Want: other, Version: 5})
	})

	t.Run("the steps of a released address leave the want alone", func(t *testing.T) {
		const addr = "esitleme.bir@yildizskylab.com"
		p := person(1)
		before, _ := syncOf(t, db.Pool, p)
		if _, err := store.RequestRemoval(ctx, yk1, addr, at(5)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmRemoved(ctx, yk1, addr, at(6)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.EndQuarantines(ctx, addresses.QuarantineEnd(at(7))); err != nil {
			t.Fatal(err)
		}
		expect(t, p, before)
	})

	t.Run("a released address never written goes from the outbox", func(t *testing.T) {
		const addr = "hic.yazilmadi@yildizskylab.com"
		p := person(2)
		assignMember(t, store, addr, p, plainMember, at(0))
		expect(t, p, syncRow{Want: addr, Version: 1})
		if _, err := store.Release(ctx, yk1, addr, at(1)); err != nil {
			t.Fatal(err)
		}
		expectNone(t, p)
	})

	t.Run("the nightly check: not a Member or no account lets go; erasing, sign-in off and YK leave it", func(t *testing.T) {
		cases := []struct {
			n       int
			m       addresses.Membership
			outcome string
			want    bool
		}{
			{10, notMember, addresses.OutcomeNotAMember, false},
			{11, gone, addresses.OutcomeAccountGone, false},
			{12, erasing, addresses.OutcomeErasing, true},
			{13, disabled, addresses.OutcomeDisabled, true},
			{14, ykMember, addresses.OutcomeUnchanged, true},
		}
		for _, c := range cases {
			p, addr := person(c.n), fmt.Sprintf("gece.%d@yildizskylab.com", c.n)
			assignMember(t, store, addr, p, ykMember, at(0))
			markSynced(t, p, addr)
			got, err := store.ApplyMembership(ctx, addresses.Owner{Address: addr, Sub: p}, c.m, at(10))
			if err != nil || got != c.outcome {
				t.Fatalf("%d: %q %v", c.n, got, err)
			}
			if c.want {
				expect(t, p, syncRow{Want: addr, Version: 1, Synced: addr})
			} else {
				expect(t, p, syncRow{Want: "", Version: 2, Synced: addr})
			}
		}
	})

	t.Run("YK's answer release lets go; keep leaves it", func(t *testing.T) {
		for n, answer := range map[int]string{20: addresses.AnswerKeep, 21: addresses.AnswerRelease} {
			p, addr := person(n), fmt.Sprintf("soru.%d@yildizskylab.com", n)
			assignMember(t, store, addr, p, ykMember, at(0))
			markSynced(t, p, addr)
			if _, err := store.ApplyMembership(ctx, addresses.Owner{Address: addr, Sub: p}, plainMember, at(10)); err != nil {
				t.Fatal(err)
			}
			if _, err := store.AnswerReleaseQuestion(ctx, yk1, addr, answer, at(11)); err != nil {
				t.Fatal(err)
			}
			if answer == addresses.AnswerKeep {
				expect(t, p, syncRow{Want: addr, Version: 1, Synced: addr})
			} else {
				expect(t, p, syncRow{Want: "", Version: 2, Synced: addr})
			}
		}
	})

	t.Run("account erasure wants nothing and marks the row; one never written goes", func(t *testing.T) {
		p, addr := person(30), "silinen.kisi@yildizskylab.com"
		assignMember(t, store, addr, p, plainMember, at(0))
		markSynced(t, p, addr)
		if _, err := store.EraseOwner(ctx, p, at(20)); err != nil {
			t.Fatal(err)
		}
		expect(t, p, syncRow{Want: "", Version: 2, Synced: addr, Erased: true})

		q, other := person(31), "silinen.yazilmamis@yildizskylab.com"
		assignMember(t, store, other, q, plainMember, at(0))
		if _, err := store.EraseOwner(ctx, q, at(20)); err != nil {
			t.Fatal(err)
		}
		expectNone(t, q)

		// A pending address only: nothing was ever wanted.
		r := person(32)
		if _, err := store.AssignMember(ctx, yk1, "silinen.bekleyen@yildizskylab.com", r, plainMember, at(0)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.EraseOwner(ctx, r, at(20)); err != nil {
			t.Fatal(err)
		}
		expectNone(t, r)
	})

	t.Run("YK releasing the address of an owner core is erasing lets it go", func(t *testing.T) {
		p, addr := person(40), "silinmekte.yk@yildizskylab.com"
		assignMember(t, store, addr, p, plainMember, at(0))
		markSynced(t, p, addr)
		if _, err := store.ApplyMembership(ctx, addresses.Owner{Address: addr, Sub: p}, erasing, at(10)); err != nil {
			t.Fatal(err)
		}
		expect(t, p, syncRow{Want: addr, Version: 1, Synced: addr})
		if _, err := store.Release(ctx, yk1, addr, at(11)); err != nil {
			t.Fatal(err)
		}
		expect(t, p, syncRow{Want: "", Version: 2, Synced: addr})
	})
}
