package addresses_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

// What core says of people in these tests.
var (
	ykMember    = addresses.Membership{Found: true, Member: true, YK: true, Enabled: true}
	plainMember = addresses.Membership{Found: true, Member: true, Enabled: true}
	notMember   = addresses.Membership{Found: true, Enabled: true}
	disabled    = addresses.Membership{Found: true, Member: true, YK: false, Enabled: false}
	erasing     = addresses.Membership{Found: true, Erasing: true}
	gone        = addresses.Membership{}
)

type notice struct {
	Key, Kind, Address, Owner string
}

func noticesOf(t *testing.T, db *pgxpool.Pool, address string) []notice {
	t.Helper()
	rows, err := db.Query(context.Background(), `SELECT idempotency_key, kind, address, owner_sub FROM address_notices WHERE address = $1 ORDER BY id`, address)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []notice
	for rows.Next() {
		var n notice
		if err := rows.Scan(&n.Key, &n.Kind, &n.Address, &n.Owner); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func kinds(list []notice) string {
	out := make([]string, len(list))
	for i, n := range list {
		out[i] = n.Kind
	}
	return strings.Join(out, ",")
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

// assignMember gives address to owner as core says m of them, active at at.
func assignMember(t *testing.T, store *addresses.Store, address, owner string, m addresses.Membership, at time.Time) {
	t.Helper()
	if _, err := store.AssignMember(context.Background(), yk1, address, owner, m, at); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConfirmExchange(context.Background(), yk1, address, at); err != nil {
		t.Fatal(err)
	}
}

func TestMembership(t *testing.T) {
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	store := addresses.NewStore(db.Pool)
	ctx := context.Background()
	night := func(n int) time.Time { return t0.Add(time.Duration(n) * 24 * time.Hour) }
	apply := func(t *testing.T, address, owner string, m addresses.Membership, at time.Time, want string) {
		t.Helper()
		got, err := store.ApplyMembership(ctx, addresses.Owner{Address: address, Sub: owner}, m, at)
		if err != nil || got != want {
			t.Fatalf("%s: %q %v, want %q", address, got, err, want)
		}
	}
	person := func(n int) string { return fmt.Sprintf("%08d-0000-4000-8000-000000000000", n) }

	t.Run("anyone a Member with an open account may be given one; core's answer is kept", func(t *testing.T) {
		for m, reason := range map[addresses.Membership]string{
			notMember: addresses.ReasonNotAMember,
			disabled:  addresses.ReasonDisabled,
			erasing:   addresses.ReasonErasing,
			gone:      addresses.ReasonAccountGone,
		} {
			_, err := store.AssignMember(ctx, yk1, "olmaz.uye@yildizskylab.com", person(1), m, t0)
			var appErr *apperrors.AppError
			if !errors.Is(err, addresses.ErrNotAMember) || !errors.As(err, &appErr) || appErr.Params["reason"] != reason || appErr.Status != 422 {
				t.Fatalf("%+v: %v", m, err)
			}
		}
		if found, _ := store.Lookup(ctx, []string{"olmaz.uye@yildizskylab.com"}); len(found) != 0 {
			t.Fatal("a refused assignment wrote a row")
		}
		// The placeholder of an erased account is nobody's.
		if _, err := store.Assign(ctx, yk1, "silinmis@yildizskylab.com", addresses.ErasedOwner, t0); !errors.Is(err, addresses.ErrNotAMember) {
			t.Fatalf("placeholder: %v", err)
		}
		a, err := store.AssignMember(ctx, yk1, "yk.disi@yildizskylab.com", person(2), plainMember, t0)
		if err != nil || a.State != addresses.StatePending || a.InYK == nil || *a.InYK || a.OwnerCheckedAt == nil || !a.OwnerCheckedAt.Equal(t0) {
			t.Fatalf("a Member outside YK: %+v %v", a, err)
		}
	})

	t.Run("the person is told when the address becomes active and when it is released, once each", func(t *testing.T) {
		const addr = "bildirim.kisi@yildizskylab.com"
		p := person(3)
		if _, err := store.AssignMember(ctx, yk1, addr, p, ykMember, t0); err != nil {
			t.Fatal(err)
		}
		if got := noticesOf(t, db.Pool, addr); len(got) != 0 {
			t.Fatalf("pending told: %+v", got)
		}
		if _, err := store.ConfirmExchange(ctx, yk1, addr, t0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Release(ctx, yk1, addr, night(1)); err != nil {
			t.Fatal(err)
		}
		// Back to the same person: active at once, told again.
		if _, err := store.AssignMember(ctx, yk1, addr, p, ykMember, night(2)); err != nil {
			t.Fatal(err)
		}
		got := noticesOf(t, db.Pool, addr)
		if kinds(got) != "active,released,active" {
			t.Fatalf("notices: %+v", got)
		}
		keys := map[string]bool{}
		for _, n := range got {
			if n.Owner != p || n.Address != addr || !strings.HasPrefix(n.Key, "skymail:"+addr+":"+n.Kind+":") || keys[n.Key] {
				t.Fatalf("notice %+v", n)
			}
			keys[n.Key] = true
		}
		// The active and released notices of one stretch share its version.
		if strings.TrimPrefix(got[0].Key, "skymail:"+addr+":active:") != strings.TrimPrefix(got[1].Key, "skymail:"+addr+":released:") {
			t.Fatalf("versions: %+v", got)
		}
	})

	t.Run("core says the owner is gone: released, nobody told", func(t *testing.T) {
		const addr = "hesap.yok@yildizskylab.com"
		p := person(4)
		assignMember(t, store, addr, p, plainMember, t0)
		apply(t, addr, p, gone, night(1), addresses.OutcomeAccountGone)
		a := get(t, store, addr)
		if a.State != addresses.StateReleased || a.QuarantineUntil == nil || !a.QuarantineUntil.Equal(addresses.QuarantineEnd(night(1))) || a.InYK != nil {
			t.Fatalf("%+v", a)
		}
		if kinds(noticesOf(t, db.Pool, addr)) != "active" {
			t.Fatalf("told: %+v", noticesOf(t, db.Pool, addr))
		}
		lines := auditOf(t, db.Pool, addr)
		if last := lines[len(lines)-1]; last.Action != addresses.ActionReleased || last.Actor != nil {
			t.Fatalf("audit %+v", lines)
		}
	})

	t.Run("not a Member any more: released and told; leaving YK alone is not", func(t *testing.T) {
		const addr = "uyelikten.cikan@yildizskylab.com"
		p := person(5)
		assignMember(t, store, addr, p, ykMember, t0)
		apply(t, addr, p, notMember, night(1), addresses.OutcomeNotAMember)
		if a := get(t, store, addr); a.State != addresses.StateReleased {
			t.Fatalf("%+v", a)
		}
		if kinds(noticesOf(t, db.Pool, addr)) != "active,released" {
			t.Fatalf("notices %+v", noticesOf(t, db.Pool, addr))
		}
	})

	t.Run("being erased: kept and marked, once", func(t *testing.T) {
		const addr = "siliniyor@yildizskylab.com"
		p := person(6)
		assignMember(t, store, addr, p, ykMember, t0)
		apply(t, addr, p, erasing, night(1), addresses.OutcomeErasing)
		apply(t, addr, p, erasing, night(2), addresses.OutcomeUnchanged)
		a := get(t, store, addr)
		if a.State != addresses.StateActive || !a.OwnerErasing || !a.OwnerCheckedAt.Equal(night(2)) {
			t.Fatalf("%+v", a)
		}
		marks := 0
		for _, l := range auditOf(t, db.Pool, addr) {
			if l.Action == addresses.ActionOwnerErasing {
				marks++
			}
		}
		if marks != 1 {
			t.Fatalf("marked %d times", marks)
		}
		// The deletion request was withdrawn: no longer marked.
		apply(t, addr, p, ykMember, night(3), addresses.OutcomeUnchanged)
		if a := get(t, store, addr); a.OwnerErasing || a.State != addresses.StateActive {
			t.Fatalf("%+v", a)
		}
	})

	t.Run("an owner core is erasing is not told when the address is released", func(t *testing.T) {
		const addr = "silinmekte.birakilan@yildizskylab.com"
		p := person(21)
		assignMember(t, store, addr, p, ykMember, t0)
		apply(t, addr, p, erasing, night(1), addresses.OutcomeErasing)
		if _, err := store.Release(ctx, yk1, addr, night(2)); err != nil {
			t.Fatal(err)
		}
		if got := kinds(noticesOf(t, db.Pool, addr)); got != "active" {
			t.Fatalf("notices %q", got)
		}
	})

	t.Run("notices are kept 30 days once sent or given up", func(t *testing.T) {
		const addr = "eski.bildirim@yildizskylab.com"
		p := person(22)
		assignMember(t, store, addr, p, ykMember, t0)
		if _, err := store.Release(ctx, yk1, addr, t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		// The added notice sent at t0, the released one given up a day on.
		if _, err := db.Pool.Exec(ctx, `UPDATE address_notices SET sent_at = $2 WHERE address = $1 AND kind = 'active'`, addr, t0); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Pool.Exec(ctx, `UPDATE address_notices SET given_up_at = $2 WHERE address = $1 AND kind = 'released'`, addr, t0.Add(24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if n, err := store.PruneNotices(ctx, t0.Add(addresses.NoticesKept)); err != nil || len(noticesOf(t, db.Pool, addr)) != 2 {
			t.Fatalf("pruned too early: %d %v", n, err)
		}
		if _, err := store.PruneNotices(ctx, t0.Add(addresses.NoticesKept+time.Hour)); err != nil || kinds(noticesOf(t, db.Pool, addr)) != "released" {
			t.Fatalf("after the sent one's 30 days: %v %+v", err, noticesOf(t, db.Pool, addr))
		}
		if _, err := store.PruneNotices(ctx, t0.Add(addresses.NoticesKept+25*time.Hour)); err != nil || len(noticesOf(t, db.Pool, addr)) != 0 {
			t.Fatalf("after the given-up one's: %v", err)
		}
	})

	t.Run("sign-in off: not touched", func(t *testing.T) {
		const addr = "girisi.kapali@yildizskylab.com"
		p := person(7)
		assignMember(t, store, addr, p, ykMember, t0)
		before := get(t, store, addr)
		lines := len(auditOf(t, db.Pool, addr))
		// Disabled and outside YK, even outside UYELER: nothing changes,
		// not even what SkyMail keeps of the owner.
		for _, m := range []addresses.Membership{disabled, {Found: true}} {
			apply(t, addr, p, m, night(1), addresses.OutcomeDisabled)
		}
		after := get(t, store, addr)
		if after.State != addresses.StateActive || *after.InYK != *before.InYK || !after.OwnerCheckedAt.Equal(*before.OwnerCheckedAt) ||
			after.ReleaseQuestion != nil || len(auditOf(t, db.Pool, addr)) != lines {
			t.Fatalf("%+v", after)
		}
		// Open again and out of YK meanwhile: now YK is asked.
		apply(t, addr, p, plainMember, night(2), addresses.OutcomeQuestionOpened)
	})

	t.Run("left YK: YK is asked once; keep is not asked again until the person comes back and leaves again", func(t *testing.T) {
		const addr = "yk.den.cikan@yildizskylab.com"
		p := person(8)
		assignMember(t, store, addr, p, ykMember, t0)
		apply(t, addr, p, ykMember, night(1), addresses.OutcomeUnchanged)
		apply(t, addr, p, plainMember, night(2), addresses.OutcomeQuestionOpened)
		a := get(t, store, addr)
		if a.State != addresses.StateActive || a.InYK == nil || *a.InYK || a.ReleaseQuestion == nil || !a.ReleaseQuestion.OpenedAt.Equal(night(2)) {
			t.Fatalf("%+v", a)
		}
		// Unanswered: open, the address active, no second question.
		for n := 3; n <= 6; n++ {
			apply(t, addr, p, plainMember, night(n), addresses.OutcomeUnchanged)
		}
		a = get(t, store, addr)
		if a.State != addresses.StateActive || a.ReleaseQuestion == nil || !a.ReleaseQuestion.OpenedAt.Equal(night(2)) {
			t.Fatalf("unanswered: %+v", a)
		}
		// The lists: "YK'da değil" and "Karar bekleyen".
		no := false
		for _, f := range []addresses.Filter{{InYK: &no}, {OpenQuestion: true}} {
			list, err := store.List(ctx, f)
			if err != nil || !hasAddress(list, addr) || hasAddress(list, "bildirim.kisi@yildizskylab.com") {
				t.Fatalf("filter %+v: %v %v", f, list, err)
			}
		}
		kept, err := store.AnswerReleaseQuestion(ctx, yk2, addr, addresses.AnswerKeep, night(7))
		if err != nil || kept.State != addresses.StateActive || kept.ReleaseQuestion != nil {
			t.Fatalf("keep: %+v %v", kept, err)
		}
		if _, err := store.AnswerReleaseQuestion(ctx, yk2, addr, addresses.AnswerKeep, night(7)); !errors.Is(err, addresses.ErrNoReleaseQuestion) {
			t.Fatalf("answered twice: %v", err)
		}
		apply(t, addr, p, plainMember, night(8), addresses.OutcomeUnchanged)
		if a := get(t, store, addr); a.ReleaseQuestion != nil {
			t.Fatalf("asked again after keep: %+v", a)
		}
		// Back in YK, then out again: asked again.
		apply(t, addr, p, ykMember, night(9), addresses.OutcomeUnchanged)
		apply(t, addr, p, plainMember, night(10), addresses.OutcomeQuestionOpened)
		// Back in YK with the question open: SkyMail closes it.
		apply(t, addr, p, ykMember, night(11), addresses.OutcomeQuestionClosed)
		if a := get(t, store, addr); a.ReleaseQuestion != nil || a.State != addresses.StateActive || !*a.InYK {
			t.Fatalf("returned: %+v", a)
		}
		var answers []string
		rows, _ := db.Pool.Query(ctx, `SELECT answer || ':' || coalesce(answered_by, 'skymail') FROM release_questions WHERE address = $1 ORDER BY id`, addr)
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			answers = append(answers, s)
		}
		rows.Close()
		if strings.Join(answers, ",") != "keep:"+yk2+",returned_to_yk:skymail" {
			t.Fatalf("answers %v", answers)
		}
		want := []string{addresses.ActionQuestionOpened, addresses.ActionQuestionAnswered, addresses.ActionQuestionOpened, addresses.ActionQuestionClosed}
		var got []string
		for _, l := range auditOf(t, db.Pool, addr) {
			if strings.HasPrefix(l.Action, "address.release_question") {
				got = append(got, l.Action)
			}
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("audit %v", got)
		}
	})

	t.Run("release answers the question: released and told", func(t *testing.T) {
		const addr = "birakilsin@yildizskylab.com"
		p := person(9)
		assignMember(t, store, addr, p, ykMember, t0)
		apply(t, addr, p, plainMember, night(1), addresses.OutcomeQuestionOpened)
		if _, err := store.AnswerReleaseQuestion(ctx, yk1, addr, "maybe", night(2)); err == nil {
			t.Fatal("a bad answer was taken")
		}
		if a := get(t, store, addr); a.ReleaseQuestion == nil {
			t.Fatal("a bad answer closed the question")
		}
		a, err := store.AnswerReleaseQuestion(ctx, yk1, addr, addresses.AnswerRelease, night(2))
		if err != nil || a.State != addresses.StateReleased || a.ReleaseQuestion != nil || !a.QuarantineUntil.Equal(addresses.QuarantineEnd(night(2))) {
			t.Fatalf("%+v %v", a, err)
		}
		if kinds(noticesOf(t, db.Pool, addr)) != "active,released" {
			t.Fatalf("notices %+v", noticesOf(t, db.Pool, addr))
		}
		// The same person may take it back in its quarantine.
		if _, err := store.AssignMember(ctx, yk1, addr, p, plainMember, night(3)); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("an address released another way closes its question", func(t *testing.T) {
		for i, how := range []string{"yk", "not_a_member"} {
			addr := fmt.Sprintf("baska.yol%d@yildizskylab.com", i)
			p := person(10 + i)
			assignMember(t, store, addr, p, ykMember, t0)
			apply(t, addr, p, plainMember, night(1), addresses.OutcomeQuestionOpened)
			if how == "yk" {
				if _, err := store.Release(ctx, yk1, addr, night(2)); err != nil {
					t.Fatal(err)
				}
			} else {
				apply(t, addr, p, notMember, night(2), addresses.OutcomeNotAMember)
			}
			var answer string
			if err := db.Pool.QueryRow(ctx, `SELECT answer FROM release_questions WHERE address = $1`, addr).Scan(&answer); err != nil || answer != addresses.AnswerAddressReleased {
				t.Fatalf("%s: %q %v", how, answer, err)
			}
		}
	})

	t.Run("not in YK when given and since: never asked", func(t *testing.T) {
		const addr = "hic.yk.olmadi@yildizskylab.com"
		p := person(12)
		assignMember(t, store, addr, p, plainMember, t0)
		apply(t, addr, p, plainMember, night(1), addresses.OutcomeUnchanged)
		// An address given before core was asked (in_yk null) is not asked
		// about either: nobody knows the person was ever in YK.
		const old = "eski.atama@yildizskylab.com"
		mustAssignActive(t, store, old, person(13), t0)
		apply(t, old, person(13), plainMember, night(1), addresses.OutcomeUnchanged)
		if a := get(t, store, old); a.ReleaseQuestion != nil || a.InYK == nil || *a.InYK {
			t.Fatalf("%+v", a)
		}
	})

	t.Run("the address moved since it was listed: left alone", func(t *testing.T) {
		const addr = "tasindi@yildizskylab.com"
		p := person(14)
		assignMember(t, store, addr, p, ykMember, t0)
		apply(t, addr, person(15), notMember, night(1), addresses.OutcomeMoved)
		apply(t, "yok.boyle.adres@yildizskylab.com", p, notMember, night(1), addresses.OutcomeMoved)
		if _, err := store.Release(ctx, yk1, addr, night(1)); err != nil {
			t.Fatal(err)
		}
		apply(t, addr, p, notMember, night(2), addresses.OutcomeMoved)
		owners, err := store.ActiveOwners(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range owners {
			if o.Address == addr {
				t.Fatal("released address listed as active")
			}
		}
	})

	t.Run("a released owner's drafts are kept, and theirs again when the address comes back", func(t *testing.T) {
		const addr = "taslak.sahibi@yildizskylab.com"
		p := person(16)
		assignMember(t, store, addr, p, ykMember, t0)
		if _, err := db.Pool.Exec(ctx, `INSERT INTO drafts (graph_id, owner_sub, from_address, kind, created_at, updated_at)
			VALUES ('taslak-1', $1, $2, 'new', $3, $3)`, p, addr, t0); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Release(ctx, yk1, addr, night(1)); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM drafts WHERE owner_sub = $1`, p).Scan(&n); err != nil || n != 1 {
			t.Fatalf("drafts after release: %d %v", n, err)
		}
	})

	t.Run("account erasure: released untold, the rows name the placeholder, the person cannot take it back", func(t *testing.T) {
		p := person(17)
		const (
			active  = "silinen.etkin@yildizskylab.com"
			earlier = "silinen.eski@yildizskylab.com"
		)
		// An earlier address of theirs, released; their active one, with an
		// open question.
		assignMember(t, store, earlier, p, ykMember, t0)
		if _, err := store.Release(ctx, yk1, earlier, night(1)); err != nil {
			t.Fatal(err)
		}
		assignMember(t, store, active, p, ykMember, night(2))
		apply(t, active, p, plainMember, night(3), addresses.OutcomeQuestionOpened)
		var lastAudit int64
		if err := db.Pool.QueryRow(ctx, `SELECT max(id) FROM audit_log`).Scan(&lastAudit); err != nil {
			t.Fatal(err)
		}

		erased, err := store.EraseOwner(ctx, p, night(4))
		if err != nil {
			t.Fatal(err)
		}
		if len(erased.Released) != 1 || erased.Released[0] != active || len(erased.Cancelled) != 0 ||
			strings.Join(erased.Anonymized, ",") != earlier+","+active {
			t.Fatalf("erased %+v", erased)
		}
		for _, addr := range []string{active, earlier} {
			a := get(t, store, addr)
			if a.State != addresses.StateReleased || *a.OwnerSub != addresses.ErasedOwner || a.ReleaseQuestion != nil {
				t.Fatalf("%s: %+v", addr, a)
			}
			// Nobody, the person included, takes it in its quarantine.
			if _, err := store.AssignMember(ctx, yk1, addr, p, ykMember, night(5)); !errors.Is(err, addresses.ErrQuarantined) {
				t.Fatalf("%s back to the erased person: %v", addr, err)
			}
		}
		if a := get(t, store, active); !a.QuarantineUntil.Equal(addresses.QuarantineEnd(night(4))) {
			t.Fatalf("quarantine %+v", a)
		}
		var answer string
		if err := db.Pool.QueryRow(ctx, `SELECT answer FROM release_questions WHERE address = $1`, active).Scan(&answer); err != nil || answer != addresses.AnswerAddressReleased {
			t.Fatalf("question: %q %v", answer, err)
		}
		// Nobody is told, and nothing names the person any more: not the
		// rows, not the questions, not the notices, not the audit lines the
		// erasure wrote.
		var named, lines int
		if err := db.Pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM addresses WHERE owner_sub = $1 OR previous ->> 'owner_sub' = $1)
			+ (SELECT count(*) FROM release_questions WHERE owner_sub = $1)
			+ (SELECT count(*) FROM address_notices WHERE owner_sub = $1)
			+ (SELECT count(*) FROM audit_log WHERE id > $2 AND (actor_sub = $1 OR details::text LIKE '%' || $1 || '%')),
			(SELECT count(*) FROM audit_log WHERE id > $2)`,
			p, lastAudit).Scan(&named, &lines); err != nil || named != 0 || lines == 0 {
			t.Fatalf("still named %d times (%d lines): %v", named, lines, err)
		}
		// Done again (the Erasure command repeats): nothing more.
		again, err := store.EraseOwner(ctx, p, night(5))
		if err != nil || len(again.Released)+len(again.Cancelled)+len(again.Anonymized) != 0 {
			t.Fatalf("again: %+v %v", again, err)
		}
	})

	t.Run("account erasure: a pending address is taken back, a pending row's previous owner is the placeholder", func(t *testing.T) {
		p, q := person(19), person(20)
		const (
			fresh   = "yeni.bekleyen@yildizskylab.com"
			history = "gecmisli@yildizskylab.com"
		)
		// p had history@; it was released, its quarantine ended, its removal
		// was asked: given to q it is pending, p its previous owner.
		assignMember(t, store, history, p, ykMember, t0)
		if _, err := store.Release(ctx, yk1, history, night(1)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.EndQuarantines(ctx, night(1).AddDate(1, 0, 1)); err != nil {
			t.Fatal(err)
		}
		later := night(1).AddDate(1, 0, 2)
		if _, err := store.RequestRemoval(ctx, yk1, history, later); err != nil {
			t.Fatal(err)
		}
		if _, err := store.AssignMember(ctx, yk1, history, q, ykMember, later); err != nil {
			t.Fatal(err)
		}
		// p now gets a fresh address, pending.
		if _, err := store.AssignMember(ctx, yk1, fresh, p, ykMember, later); err != nil {
			t.Fatal(err)
		}
		erased, err := store.EraseOwner(ctx, p, later.Add(time.Hour))
		if err != nil || len(erased.Cancelled) != 1 || erased.Cancelled[0] != fresh {
			t.Fatalf("%+v %v", erased, err)
		}
		if found, _ := store.Lookup(ctx, []string{fresh}); len(found) != 0 {
			t.Fatalf("the fresh pending row stayed: %+v", found)
		}
		// q's assignment cancelled: the row comes back as it was, naming the
		// placeholder.
		if err := store.Cancel(ctx, yk1, history); err != nil {
			t.Fatal(err)
		}
		a := get(t, store, history)
		if a.State != addresses.StateAvailable || *a.OwnerSub != addresses.ErasedOwner || a.RemovalRequestedAt == nil {
			t.Fatalf("restored %+v", a)
		}
	})
}

func hasAddress(list []addresses.Address, address string) bool {
	for _, a := range list {
		if a.Address == address {
			return true
		}
	}
	return false
}
