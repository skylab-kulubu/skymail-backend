package addresses_test

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// command is a row of exchange_commands.
type command struct {
	ID        uuid.UUID
	Operation string
	Version   int64
	State     string
	Attempts  int
}

func commandsOf(t *testing.T, db *pgxpool.Pool, address string) []command {
	t.Helper()
	rows, err := db.Query(context.Background(), `SELECT id, operation, version, state, attempts FROM exchange_commands
		WHERE address = $1 ORDER BY version`, address)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[command])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// shape is the commands as "op version state" lines.
func shape(list []command) []string {
	out := make([]string, len(list))
	for i, c := range list {
		out[i] = c.Operation + " " + strconv.FormatInt(c.Version, 10) + " " + c.State
	}
	return out
}

func sameShape(t *testing.T, db *pgxpool.Pool, address string, want ...string) []command {
	t.Helper()
	list := commandsOf(t, db, address)
	got := shape(list)
	if len(got) != len(want) {
		t.Fatalf("%s: commands %v, want %v", address, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s: commands %v, want %v", address, got, want)
		}
	}
	return list
}

func exec(t *testing.T, db *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// result applies the worker's result in a transaction of its own, as the
// consumer does.
func result(t *testing.T, db *pgxpool.Pool, r exchangecmd.Result, ask addresses.MembershipOf, now time.Time) (string, error) {
	t.Helper()
	var outcome string
	err := pgx.BeginFunc(context.Background(), db, func(tx pgx.Tx) error {
		var err error
		outcome, err = addresses.ApplyExchangeResult(context.Background(), tx, r, ask, now)
		return err
	})
	return outcome, err
}

func done(c command, already bool) exchangecmd.Result {
	cmd := exchangecmd.Command{ID: c.ID, Operation: exchangecmd.Operation(c.Operation), Version: c.Version}
	return exchangecmd.Done(cmd, already, t0)
}

func failed(c command, reason string) exchangecmd.Result {
	cmd := exchangecmd.Command{ID: c.ID, Operation: exchangecmd.Operation(c.Operation), Version: c.Version}
	return exchangecmd.Failed(cmd, reason, t0)
}

var member = addresses.Membership{Found: true, Member: true, Enabled: true}

func eligible(context.Context, string) (addresses.Membership, error) { return member, nil }

func TestExchangeCommands(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	store := addresses.NewStore(db.Pool)
	ctx := context.Background()
	auto := func(t *testing.T) {
		addresses.SetExchangeMode(addresses.ExchangeAuto)
		t.Cleanup(func() { addresses.SetExchangeMode(addresses.ExchangeManual) })
	}

	t.Run("manual: no command, whatever happens", func(t *testing.T) {
		const addr = "manual.one@yildizskylab.com"
		if _, err := store.Assign(ctx, yk1, addr, alice, t0); err != nil {
			t.Fatal(err)
		}
		if err := store.Cancel(ctx, yk1, addr); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Assign(ctx, yk1, addr, alice, t0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmExchange(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Release(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RequestRemoval(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmRemoved(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		if n, err := store.EnqueueMissing(ctx, t0); err != nil || n != 0 {
			t.Fatalf("%d %v", n, err)
		}
		if _, err := store.RetryExchange(ctx, yk1, addr, t0); !errors.Is(err, addresses.ErrExchangeManual) {
			t.Fatalf("%v", err)
		}
		sameShape(t, db.Pool, addr)
		list, err := store.List(ctx, addresses.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range list {
			if a.Exchange != nil {
				t.Fatalf("exchange in manual mode: %+v", a)
			}
		}
	})

	t.Run("assigned, added by the worker, active by confirm-exchange's code", func(t *testing.T) {
		auto(t)
		const addr = "auto.added@yildizskylab.com"
		if _, err := store.Assign(ctx, yk1, addr, bob, t0); err != nil {
			t.Fatal(err)
		}
		c := sameShape(t, db.Pool, addr, "add 1 pending")[0]
		var expires time.Time
		if err := db.Pool.QueryRow(ctx, `SELECT expires_at FROM exchange_commands WHERE id = $1`, c.ID).Scan(&expires); err != nil ||
			!expires.Equal(t0.Add(3*time.Hour)) {
			t.Fatalf("expires %v %v", expires, err)
		}
		exec(t, db.Pool, `UPDATE exchange_commands SET state = 'published', attempts = 1 WHERE id = $1`, c.ID)
		var asked []string
		ask := func(_ context.Context, owner string) (addresses.Membership, error) {
			asked = append(asked, owner)
			return member, nil
		}
		outcome, err := result(t, db.Pool, done(c, false), ask, t0.Add(time.Minute))
		if err != nil || outcome != addresses.ResultConfirmed || len(asked) != 1 || asked[0] != bob {
			t.Fatalf("%s %v %v", outcome, err, asked)
		}
		sameShape(t, db.Pool, addr, "add 1 succeeded")
		a := lookup(t, store, addr)
		if a.State != addresses.StateActive || a.Exchange == nil || a.Exchange.State != "succeeded" {
			t.Fatalf("%+v %+v", a, a.Exchange)
		}
		// confirm-exchange's effects: the stretch, the owner's notice, the
		// club e-mail sync, the audit line naming the command.
		var periods, notices, want int
		_ = db.Pool.QueryRow(ctx, `SELECT count(*) FROM address_periods WHERE address = $1 AND owner_sub = $2`, addr, bob).Scan(&periods)
		_ = db.Pool.QueryRow(ctx, `SELECT count(*) FROM address_notices WHERE address = $1 AND kind = 'active'`, addr).Scan(&notices)
		_ = db.Pool.QueryRow(ctx, `SELECT count(*) FROM club_email_sync WHERE owner_sub = $1 AND want_address = $2`, bob, addr).Scan(&want)
		if periods != 1 || notices != 1 || want != 1 {
			t.Fatalf("periods %d notices %d want %d", periods, notices, want)
		}
		var by string
		if err := db.Pool.QueryRow(ctx, `SELECT details->>'command' FROM audit_log WHERE target = $1 AND action = $2`, addr,
			addresses.ActionExchangeConfirmed).Scan(&by); err != nil || by != c.ID.String() {
			t.Fatalf("%q %v", by, err)
		}
		// The same result again (the consumer drops repeats, but a second
		// apply changes nothing either).
		if outcome, err := result(t, db.Pool, done(c, true), ask, t0.Add(2*time.Minute)); err != nil || outcome != addresses.ResultRecorded {
			t.Fatalf("%s %v", outcome, err)
		}
	})

	t.Run("added, but core no longer lets the owner have it", func(t *testing.T) {
		auto(t)
		const addr = "auto.refused@yildizskylab.com"
		owner := uuid.NewString()
		if _, err := store.Assign(ctx, yk1, addr, owner, t0); err != nil {
			t.Fatal(err)
		}
		c := sameShape(t, db.Pool, addr, "add 1 pending")[0]
		outcome, err := result(t, db.Pool, done(c, false), func(context.Context, string) (addresses.Membership, error) {
			return addresses.Membership{Found: true}, nil
		}, t0)
		if err != nil || outcome != addresses.ResultNotConfirmed || lookup(t, store, addr).State != addresses.StatePending {
			t.Fatalf("%s %v", outcome, err)
		}
		// Not sent again: the alias is there; YK cancels (and the remove
		// follows).
		if n, err := store.EnqueueMissing(ctx, t0.Add(time.Hour)); err != nil || n != 0 {
			t.Fatalf("%d %v", n, err)
		}
		if err := store.Cancel(ctx, yk1, addr); err != nil {
			t.Fatal(err)
		}
		sameShape(t, db.Pool, addr, "add 1 succeeded", "remove 2 pending")
	})

	t.Run("core not answering: nothing written", func(t *testing.T) {
		auto(t)
		const addr = "auto.coredown@yildizskylab.com"
		if _, err := store.Assign(ctx, yk1, addr, uuid.NewString(), t0); err != nil {
			t.Fatal(err)
		}
		c := sameShape(t, db.Pool, addr, "add 1 pending")[0]
		_, err := result(t, db.Pool, done(c, false), func(context.Context, string) (addresses.Membership, error) {
			return addresses.Membership{}, errors.New("core 503")
		}, t0)
		if err == nil {
			t.Fatal("no error")
		}
		sameShape(t, db.Pool, addr, "add 1 pending")
	})

	t.Run("failed for good: recorded, not sent again until YK retries", func(t *testing.T) {
		auto(t)
		const addr = "auto.inuse@yildizskylab.com"
		if _, err := store.Assign(ctx, yk1, addr, uuid.NewString(), t0); err != nil {
			t.Fatal(err)
		}
		c := sameShape(t, db.Pool, addr, "add 1 pending")[0]
		if outcome, err := result(t, db.Pool, failed(c, exchangecmd.ReasonAddressInUse), eligible, t0); err != nil || outcome != addresses.ResultFailed {
			t.Fatalf("%s %v", outcome, err)
		}
		a := lookup(t, store, addr)
		if a.State != addresses.StatePending || a.Exchange == nil || a.Exchange.State != "failed" || *a.Exchange.Reason != "address_in_use" {
			t.Fatalf("%+v %+v", a, a.Exchange)
		}
		if n, _ := store.EnqueueMissing(ctx, t0.Add(time.Hour)); n != 0 {
			t.Fatal("sent again after a failure")
		}
		if _, err := store.RetryExchange(ctx, yk2, addr, t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RetryExchange(ctx, yk2, addr, t0.Add(time.Hour)); !errors.Is(err, addresses.ErrExchangeInProgress) {
			t.Fatalf("%v", err)
		}
		sameShape(t, db.Pool, addr, "add 1 failed", "add 2 pending")
		if got := actions(auditOf(t, db.Pool, addr)); got[len(got)-2] != addresses.ActionExchangeFailed || got[len(got)-1] != addresses.ActionExchangeRetried {
			t.Fatalf("%v", got)
		}
	})

	t.Run("taking back a pending address", func(t *testing.T) {
		auto(t)
		const addr = "auto.cancel@yildizskylab.com"
		owner := uuid.NewString()
		// Never sent: superseded, nothing follows.
		if _, err := store.Assign(ctx, yk1, addr, owner, t0); err != nil {
			t.Fatal(err)
		}
		if err := store.Cancel(ctx, yk1, addr); err != nil {
			t.Fatal(err)
		}
		sameShape(t, db.Pool, addr, "add 1 superseded")
		// Tried, the broker's confirm lost: it may be on its way; a remove
		// follows it.
		if _, err := store.Assign(ctx, yk1, addr, owner, t0); err != nil {
			t.Fatal(err)
		}
		exec(t, db.Pool, `UPDATE exchange_commands SET attempts = 1, last_error = 'timeout' WHERE address = $1 AND version = 2`, addr)
		if err := store.Cancel(ctx, yk1, addr); err != nil {
			t.Fatal(err)
		}
		list := sameShape(t, db.Pool, addr, "add 1 superseded", "add 2 pending", "remove 3 pending")
		// The late result of the add is only recorded; the remove's, once
		// the row is gone, too.
		exec(t, db.Pool, `UPDATE exchange_commands SET state = 'published' WHERE address = $1 AND version IN (2, 3)`, addr)
		if outcome, err := result(t, db.Pool, done(list[1], false), eligible, t0); err != nil || outcome != addresses.ResultRecorded {
			t.Fatalf("%s %v", outcome, err)
		}
		if outcome, err := result(t, db.Pool, done(list[2], false), eligible, t0); err != nil || outcome != addresses.ResultRecorded {
			t.Fatalf("%s %v", outcome, err)
		}
		sameShape(t, db.Pool, addr, "add 1 superseded", "add 2 succeeded", "remove 3 succeeded")
		if _, err := store.Lookup(ctx, []string{addr}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("an erasure takes back a pending address the same way", func(t *testing.T) {
		auto(t)
		const addr = "auto.erased@yildizskylab.com"
		owner := uuid.NewString()
		if _, err := store.Assign(ctx, yk1, addr, owner, t0); err != nil {
			t.Fatal(err)
		}
		exec(t, db.Pool, `UPDATE exchange_commands SET state = 'published', attempts = 1 WHERE address = $1`, addr)
		if _, err := store.EraseOwner(ctx, owner, t0); err != nil {
			t.Fatal(err)
		}
		sameShape(t, db.Pool, addr, "add 1 published", "remove 2 pending")
	})

	t.Run("removal asked, removed by the worker", func(t *testing.T) {
		auto(t)
		const addr = "auto.removed@yildizskylab.com"
		owner := uuid.NewString()
		if _, err := store.Assign(ctx, yk1, addr, owner, t0); err != nil {
			t.Fatal(err)
		}
		// Confirmed by hand while its add is on its way: superseded.
		exec(t, db.Pool, `UPDATE exchange_commands SET state = 'published', attempts = 1 WHERE address = $1`, addr)
		if _, err := store.ConfirmExchange(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		list := sameShape(t, db.Pool, addr, "add 1 superseded")
		if outcome, err := result(t, db.Pool, done(list[0], false), eligible, t0); err != nil || outcome != addresses.ResultRecorded {
			t.Fatalf("%s %v", outcome, err)
		}
		if _, err := store.Release(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		sameShape(t, db.Pool, addr, "add 1 superseded")
		if _, err := store.RequestRemoval(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		list = sameShape(t, db.Pool, addr, "add 1 superseded", "remove 2 pending")
		// A result that is not its command's: never applied.
		wrong := done(list[1], false)
		wrong.Version = 9
		if _, err := result(t, db.Pool, wrong, eligible, t0); !errors.Is(err, addresses.ErrResultMismatch) {
			t.Fatalf("%v", err)
		}
		added := done(list[1], false)
		added.Outcome = exchangecmd.OutcomeAdded
		if _, err := result(t, db.Pool, added, eligible, t0); !errors.Is(err, addresses.ErrResultMismatch) {
			t.Fatalf("%v", err)
		}
		if outcome, err := result(t, db.Pool, done(list[1], true), eligible, t0); err != nil || outcome != addresses.ResultRemoved {
			t.Fatalf("%s %v", outcome, err)
		}
		if a := lookup(t, store, addr); a.State != addresses.StateRemoved {
			t.Fatalf("%+v", a)
		}
		// Given again: added again.
		if _, err := store.Assign(ctx, yk1, addr, owner, t0); err != nil {
			t.Fatal(err)
		}
		sameShape(t, db.Pool, addr, "add 1 superseded", "remove 2 succeeded", "add 3 pending")
	})

	t.Run("confirmed by hand while the other operation is on its way: the same follows it", func(t *testing.T) {
		auto(t)
		const addr = "auto.handconfirm@yildizskylab.com"
		owner := uuid.NewString()
		if _, err := store.Assign(ctx, yk1, addr, owner, t0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmExchange(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Release(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RequestRemoval(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		// The remove reached the broker; YK gives the address back and
		// confirms it by hand before the worker's result.
		exec(t, db.Pool, `UPDATE exchange_commands SET state = 'published', attempts = 1 WHERE address = $1 AND operation = 'remove'`, addr)
		if _, err := store.Assign(ctx, yk1, addr, owner, t0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ConfirmExchange(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		sameShape(t, db.Pool, addr, "add 1 superseded", "remove 2 published", "add 3 superseded", "add 4 pending")
	})

	t.Run("a result of an unknown command", func(t *testing.T) {
		outcome, err := result(t, db.Pool, done(command{ID: uuid.New(), Operation: "add", Version: 1}, false), eligible, t0)
		if err != nil || outcome != addresses.ResultUnknownCommand {
			t.Fatalf("%s %v", outcome, err)
		}
	})

	t.Run("the sweeper: expired, then written again; an address switched from manual", func(t *testing.T) {
		const addr, before = "auto.expired@yildizskylab.com", "auto.before@yildizskylab.com"
		if _, err := store.Assign(ctx, yk1, before, uuid.NewString(), t0); err != nil {
			t.Fatal(err)
		}
		auto(t)
		if _, err := store.Assign(ctx, yk1, addr, uuid.NewString(), t0); err != nil {
			t.Fatal(err)
		}
		exec(t, db.Pool, `UPDATE exchange_commands SET state = 'published', attempts = 1 WHERE address = $1`, addr)
		if n, err := store.ExpireCommands(ctx, t0.Add(3*time.Hour-time.Second)); err != nil || n != 0 {
			t.Fatalf("%d %v", n, err)
		}
		if n, err := store.ExpireCommands(ctx, t0.Add(3*time.Hour)); err != nil || n < 1 {
			t.Fatalf("%d %v", n, err)
		}
		if _, err := store.EnqueueMissing(ctx, t0.Add(3*time.Hour)); err != nil {
			t.Fatal(err)
		}
		sameShape(t, db.Pool, addr, "add 1 expired", "add 2 pending")
		sameShape(t, db.Pool, before, "add 1 pending")
		// A late result of the expired one is only recorded.
		list := commandsOf(t, db.Pool, addr)
		if outcome, err := result(t, db.Pool, done(list[0], false), eligible, t0); err != nil || outcome != addresses.ResultRecorded {
			t.Fatalf("%s %v", outcome, err)
		}
		// Finished commands go after 90 days, an address's last stays.
		exec(t, db.Pool, `UPDATE exchange_commands SET state = 'succeeded', finished_at = $2 WHERE address = $1`, addr, t0)
		if _, err := store.CleanupCommands(ctx, t0.Add(91*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		sameShape(t, db.Pool, addr, "add 2 succeeded")
	})
}

func lookup(t *testing.T, store *addresses.Store, address string) addresses.Address {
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
	t.Fatalf("no %s", address)
	return addresses.Address{}
}
