package addresses

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
)

// The audit log's actions for an address; the target is the address.
const (
	ActionAssigned          = "address.assigned"
	ActionCancelled         = "address.cancelled"
	ActionExchangeConfirmed = "address.exchange_confirmed"
	ActionReleased          = "address.released"
	ActionRemovalRequested  = "address.removal_requested"
	ActionRemoved           = "address.removed"
	ActionQuarantineEnded   = "address.quarantine_ended"
	// The release question (ticket 35): opened by the nightly check when the
	// owner left YK, answered by YK, closed by SkyMail when the owner came
	// back to YK or the address was released another way.
	ActionQuestionOpened   = "address.release_question_opened"
	ActionQuestionAnswered = "address.release_question_answered"
	ActionQuestionClosed   = "address.release_question_closed"
	// The nightly check found core erasing the owner: the address is marked,
	// not released.
	ActionOwnerErasing = "address.owner_erasing"
	// The owner's account was erased: the row names ErasedOwner from now on.
	ActionOwnerErased = "address.owner_erased"
)

// Why an active address was released (the audit line's details.reason).
const (
	// YK released it (POST /v1/addresses/{address}/release).
	ReleasedByYK = "yk"
	// YK answered the release question with release.
	ReleasedByQuestion = "release_question"
	// The nightly check: the owner is no longer a Member.
	ReleasedNotAMember = "not_a_member"
	// The nightly check: core has no account for the owner any more.
	ReleasedAccountGone = "account_gone"
	// The owner's account erasure (the Erasure command).
	ReleasedAccountErased = "account_erased"
)

// Store is the mapping in PostgreSQL. Every change takes the row's lock and
// writes its audit line in the same transaction.
type Store struct {
	db *pgxpool.Pool
	// accountSync: the club e-mail sync writes (SKYMAIL_CLUB_EMAIL_SYNC=on),
	// so an active address says how far it is written (account_sync).
	accountSync bool
}

// NewStore keeps the mapping in db. Its addresses carry no account_sync
// until WithAccountSync.
func NewStore(db *pgxpool.Pool) *Store {
	return &Store{db: db}
}

// WithAccountSync makes the active addresses say how far they are written
// to their owners' accounts: only while the club e-mail sync writes
// (SKYMAIL_CLUB_EMAIL_SYNC=on). Off or a dry run writes nothing, and an
// address would say "Hesaba yazılıyor" for ever. Call it before serving.
func (s *Store) WithAccountSync() *Store {
	s.accountSync = true
	return s
}

const columns = `address, owner_sub, state, assigned_by, assigned_at, exchange_confirmed_at,
	released_at, quarantine_until, removal_requested_at, removal_requested_by, removed_at,
	in_yk, owner_erasing, owner_checked_at`

func scan(row pgx.Row) (Address, error) {
	var a Address
	err := row.Scan(&a.Address, &a.OwnerSub, &a.State, &a.AssignedBy, &a.AssignedAt, &a.ExchangeConfirmedAt,
		&a.ReleasedAt, &a.QuarantineUntil, &a.RemovalRequestedAt, &a.RemovalRequestedBy, &a.RemovedAt,
		&a.InYK, &a.OwnerErasing, &a.OwnerCheckedAt)
	// Served in UTC, whatever the session's time zone.
	a.AssignedAt = a.AssignedAt.UTC()
	for _, t := range []**time.Time{&a.ExchangeConfirmedAt, &a.ReleasedAt, &a.QuarantineUntil, &a.RemovalRequestedAt, &a.RemovedAt, &a.OwnerCheckedAt} {
		if *t != nil {
			u := (*t).UTC()
			*t = &u
		}
	}
	return a, err
}

func collect(rows pgx.Rows) ([]Address, error) {
	defer rows.Close()
	out := []Address{}
	for rows.Next() {
		a, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Filter is which addresses List answers; the zero Filter is all of them.
type Filter struct {
	// States keeps the addresses in one of them; empty: every state.
	States []string
	// InYK keeps the pending and active addresses whose owner core last
	// said is (true) or is not (false) in YK; nil: no such filter.
	InYK *bool
	// OpenQuestion keeps the addresses with an open release question.
	OpenQuestion bool
}

// List is every address f keeps, by address, with its open release
// question.
func (s *Store) List(ctx context.Context, f Filter) ([]Address, error) {
	return s.ListIn(ctx, s.db, f)
}

// ListIn is List read through q: a transaction that must not wait for a
// second pooled connection (core's member events, read in the consumed
// event's transaction).
func (s *Store) ListIn(ctx context.Context, q Querier, f Filter) ([]Address, error) {
	states := f.States
	if len(states) == 0 {
		states = States
	}
	rows, err := q.Query(ctx, `SELECT `+columns+` FROM addresses a
		WHERE state = ANY($1)
			AND ($2::boolean IS NULL OR in_yk = $2)
			AND (NOT $3 OR EXISTS (SELECT 1 FROM release_questions q WHERE q.address = a.address AND q.answered_at IS NULL))
		ORDER BY address`, states, f.InYK, f.OpenQuestion)
	if err != nil {
		return nil, err
	}
	list, err := collect(rows)
	if err != nil {
		return nil, err
	}
	return list, s.decorateIn(ctx, q, list)
}

// decorate puts on each of list its open release question and, when it is
// active and the sync writes, how far it is written to its owner's account.
func (s *Store) decorate(ctx context.Context, list []Address) error {
	return s.decorateIn(ctx, s.db, list)
}

func (s *Store) decorateIn(ctx context.Context, q Querier, list []Address) error {
	if err := withQuestions(ctx, q, list); err != nil {
		return err
	}
	if ExchangeAutoOn() {
		if err := withExchange(ctx, q, list); err != nil {
			return err
		}
	}
	if !s.accountSync {
		return nil
	}
	return withSync(ctx, q, list)
}

// withQuestions puts on each of list its open release question.
func withQuestions(ctx context.Context, q Querier, list []Address) error {
	if len(list) == 0 {
		return nil
	}
	addrs := make([]string, len(list))
	for i, a := range list {
		addrs[i] = a.Address
	}
	rows, err := q.Query(ctx, `SELECT address, id, opened_at FROM release_questions
		WHERE answered_at IS NULL AND address = ANY($1)`, addrs)
	if err != nil {
		return err
	}
	defer rows.Close()
	open := map[string]*ReleaseQuestion{}
	for rows.Next() {
		var address string
		var question ReleaseQuestion
		if err := rows.Scan(&address, &question.ID, &question.OpenedAt); err != nil {
			return err
		}
		question.OpenedAt = question.OpenedAt.UTC()
		open[address] = &question
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range list {
		list[i].ReleaseQuestion = open[list[i].Address]
	}
	return nil
}

// withQuestion is a with its open release question and its account sync.
func (s *Store) withQuestion(ctx context.Context, a Address) (Address, error) {
	list := []Address{a}
	err := s.decorate(ctx, list)
	return list[0], err
}

// Lookup is the rows SkyMail has of addresses; an address it has never had is
// missing from the map.
func (s *Store) Lookup(ctx context.Context, addresses []string) (map[string]Address, error) {
	rows, err := s.db.Query(ctx, `SELECT `+columns+` FROM addresses WHERE address = ANY($1)`, addresses)
	if err != nil {
		return nil, err
	}
	list, err := collect(rows)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Address, len(list))
	for _, a := range list {
		out[a.Address] = a
	}
	return out, nil
}

// Mine is owner's pending or active address; ErrNotAssigned when there is
// none.
func (s *Store) Mine(ctx context.Context, owner string) (Address, error) {
	a, err := scan(s.db.QueryRow(ctx,
		`SELECT `+columns+` FROM addresses WHERE owner_sub = $1 AND state IN ('pending', 'active')`, owner))
	if errors.Is(err, pgx.ErrNoRows) {
		return Address{}, ErrNotAssigned
	}
	if err != nil || !s.accountSync {
		return a, err
	}
	list := []Address{a}
	if err := withSync(ctx, s.db, list); err != nil {
		return a, err
	}
	// The person sees whether it is on their account; why a write failed
	// is the Adresler screen's (YK).
	if list[0].AccountSync != nil {
		list[0].AccountSync.ErrorClass = nil
	}
	return list[0], nil
}

// Availability is whether address may be given to owner at now: nil, or the
// reason it may not (ErrTaken, ErrQuarantined, ErrReserved, ErrInvalid).
// row is SkyMail's row of it, nil when there is none.
func Availability(address string, row *Address, owner string, now time.Time) error {
	if err := Validate(address); err != nil {
		return err
	}
	_, err := assignment(row, owner, now)
	return err
}

// AssignMember gives address to owner for actor at now (see assignment for
// the state it takes), m being what core has just said of the person: they
// must be a Member who may be given one (Membership.Ineligible is "", else
// ErrNotAMember), and what core said is kept with the address (in_yk). The
// person must not already have a pending or active address. There is no
// assignment without core's answer (the tests' Assign aside).
func (s *Store) AssignMember(ctx context.Context, actor, address, owner string, m Membership, now time.Time) (Address, error) {
	if reason := m.Ineligible(); reason != "" {
		return Address{}, ErrNotAMember.WithParams(map[string]any{"reason": reason})
	}
	return s.assign(ctx, actor, address, owner, &m, now)
}

// assign is AssignMember; m nil (the tests alone) keeps no answer of core's.
func (s *Store) assign(ctx context.Context, actor, address, owner string, m *Membership, now time.Time) (Address, error) {
	if err := Validate(address); err != nil {
		return Address{}, err
	}
	if owner == ErasedOwner {
		return Address{}, ErrNotAMember.WithParams(map[string]any{"reason": ReasonAccountGone})
	}
	var inYK *bool
	var checkedAt *time.Time
	if m != nil {
		inYK, checkedAt = &m.YK, &now
	}
	var out Address
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		current, err := lockRow(ctx, tx, address)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		var row *Address
		from := "none"
		if err == nil {
			row, from = &current, current.State
		}
		state, err := assignment(row, owner, now)
		if err != nil {
			return err
		}
		var other string
		err = tx.QueryRow(ctx,
			`SELECT address FROM addresses WHERE owner_sub = $1 AND state IN ('pending', 'active')`, owner).Scan(&other)
		if err == nil {
			return ErrOwnerHasAddress.WithParams(map[string]any{"address": other})
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if row == nil {
			out, err = scan(tx.QueryRow(ctx, `
				INSERT INTO addresses (address, owner_sub, state, assigned_by, assigned_at, in_yk, owner_checked_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				RETURNING `+columns, address, owner, state, actor, now, inYK, checkedAt))
		} else {
			// Back to active keeps when Exchange was confirmed; back to
			// pending waits for a new confirmation and keeps the row as it
			// was in previous, for Cancel to restore.
			out, err = scan(tx.QueryRow(ctx, `
				UPDATE addresses a SET owner_sub = $2, state = $3, assigned_by = $4, assigned_at = $5,
					exchange_confirmed_at = CASE WHEN $3 = 'active' THEN coalesce(a.exchange_confirmed_at, $5) END,
					released_at = NULL, quarantine_until = NULL,
					removal_requested_at = NULL, removal_requested_by = NULL, removed_at = NULL,
					in_yk = $6, owner_erasing = false, owner_checked_at = $7,
					previous = CASE WHEN $3 = 'pending' THEN to_jsonb(a) - 'previous' END
				WHERE address = $1
				RETURNING `+columns, address, owner, state, actor, now, inYK, checkedAt))
		}
		if err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: ActionAssigned, Target: address,
			Details: map[string]any{"owner_sub": owner, "from": from, "state": state}}); err != nil {
			return err
		}
		if state == StateActive {
			return becameActive(ctx, tx, address, owner, now)
		}
		return becamePending(ctx, tx, address, now)
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		// Another request got there first.
		if pgErr.ConstraintName == "addresses_one_live_per_owner" {
			return Address{}, ErrOwnerHasAddress
		}
		return Address{}, ErrTaken
	}
	if err != nil {
		return Address{}, err
	}
	return s.withQuestion(ctx, out)
}

// ConfirmMember marks a pending address active: a YK member says the alias
// is in Exchange. owner is the person core was just asked about and m what
// it said: the address must still be pending for owner (else
// ErrWrongState), and the person still a Member who may have it (else
// ErrNotAMember; YK cancels it). What core said is kept (in_yk).
func (s *Store) ConfirmMember(ctx context.Context, actor, address, owner string, m Membership, now time.Time) (Address, error) {
	if reason := m.Ineligible(); reason != "" {
		return Address{}, ErrNotAMember.WithParams(map[string]any{"reason": reason})
	}
	return s.confirm(ctx, actor, address, owner, &m, now)
}

// confirm is ConfirmMember; m nil (the tests alone) keeps no answer of
// core's and owner "" takes the row's.
func (s *Store) confirm(ctx context.Context, actor, address, owner string, m *Membership, now time.Time) (Address, error) {
	return s.step(ctx, actor, address, []string{StatePending}, ActionExchangeConfirmed, confirmChange(ctx, address, owner, m, nil, now))
}

// confirmChange is confirm-exchange's transition, by hand or by the Exchange
// worker's result (details names the command): the address becomes active
// (becameActive: its stretch, the owner's notice, the club e-mail sync), and
// the commands still on its way are settled (settleLive): the alias is in
// Exchange.
func confirmChange(ctx context.Context, address, owner string, m *Membership, details map[string]any, now time.Time) func(pgx.Tx, Address) (Address, map[string]any, error) {
	return func(tx pgx.Tx, current Address) (Address, map[string]any, error) {
		if owner != "" && (current.OwnerSub == nil || *current.OwnerSub != owner) {
			return Address{}, nil, wrongState(current, "owner changed")
		}
		var inYK *bool
		var checkedAt *time.Time
		if m != nil {
			inYK, checkedAt = &m.YK, &now
		}
		a, err := scan(tx.QueryRow(ctx, `
			UPDATE addresses SET state = 'active', exchange_confirmed_at = $2, previous = NULL,
				in_yk = coalesce($3, in_yk), owner_checked_at = coalesce($4, owner_checked_at), owner_erasing = false
			WHERE address = $1 RETURNING `+columns, address, now, inYK, checkedAt))
		if err != nil {
			return a, nil, err
		}
		if err := confirmedIn(ctx, tx, address, now); err != nil {
			return a, nil, err
		}
		return a, details, becameActive(ctx, tx, address, *a.OwnerSub, now)
	}
}

// Cancel takes back a pending assignment. An address SkyMail never had
// before goes (its alias was never confirmed in Exchange, so a typo is not
// quarantined); one given again from released, available or removed goes
// back to that row as it was, quarantine and removal request included.
func (s *Store) Cancel(ctx context.Context, actor, address string) error {
	_, err := s.step(ctx, actor, address, []string{StatePending}, ActionCancelled, func(tx pgx.Tx, current Address) (Address, map[string]any, error) {
		details := map[string]any{"owner_sub": current.OwnerSub}
		restored, err := cancel(ctx, tx, address, time.Now())
		if err == nil && restored != "" {
			details["restored"] = restored
		}
		return current, details, err
	})
	return err
}

// cancel takes back the pending assignment of address, its row locked: the
// row it was before (previous) comes back, owner and all, or the row goes.
// It answers the state restored, "" when the row went. The restored state
// is never pending or active, so it keeps nothing core said of an owner.
func cancel(ctx context.Context, tx pgx.Tx, address string, now time.Time) (string, error) {
	if err := pendingTakenBack(ctx, tx, address, now); err != nil {
		return "", err
	}
	var restored string
	err := tx.QueryRow(ctx, `
		UPDATE addresses a SET (owner_sub, state, assigned_by, assigned_at, exchange_confirmed_at, released_at,
				quarantine_until, removal_requested_at, removal_requested_by, removed_at, previous,
				in_yk, owner_erasing, owner_checked_at) =
			(SELECT p.owner_sub, p.state, p.assigned_by, p.assigned_at, p.exchange_confirmed_at, p.released_at,
				p.quarantine_until, p.removal_requested_at, p.removal_requested_by, p.removed_at, NULL::jsonb,
				NULL::boolean, false, NULL::timestamptz
			 FROM jsonb_populate_record(NULL::addresses, a.previous) p)
		WHERE address = $1 AND previous IS NOT NULL
		RETURNING state`, address).Scan(&restored)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = tx.Exec(ctx, `DELETE FROM addresses WHERE address = $1`, address)
		return "", err
	}
	return restored, err
}

// Release lets an active address go: YK let it go. The alias stays in
// Exchange; nobody else is given it until QuarantineEnd(now). The owner is
// told (a notice), an open release question is closed.
func (s *Store) Release(ctx context.Context, actor, address string, now time.Time) (Address, error) {
	return s.step(ctx, actor, address, []string{StateActive}, ActionReleased, func(tx pgx.Tx, current Address) (Address, map[string]any, error) {
		return release(ctx, tx, current, ReleasedByYK, now)
	})
}

// release lets current, active and locked, go at now for reason (one of
// the Released… reasons) and answers the row and its audit line's details.
func release(ctx context.Context, tx pgx.Tx, current Address, reason string, now time.Time) (Address, map[string]any, error) {
	until := QuarantineEnd(now)
	a, err := scan(tx.QueryRow(ctx, `
		UPDATE addresses SET state = 'released', released_at = $2, quarantine_until = $3,
			in_yk = NULL, owner_erasing = false, owner_checked_at = NULL
		WHERE address = $1 RETURNING `+columns, current.Address, now, until))
	if err != nil {
		return a, nil, err
	}
	if err := wasReleased(ctx, tx, current, reason, now); err != nil {
		return a, nil, err
	}
	details := map[string]any{"owner_sub": current.OwnerSub, "quarantine_until": until.UTC(), "reason": reason}
	if reason == ReleasedAccountErased {
		// The person is being erased: the line does not name them.
		delete(details, "owner_sub")
	}
	return a, details, nil
}

// RequestRemoval asks for the alias of a released or available address to be
// taken off Exchange; the exchange plan lists it until ConfirmRemoved. Asking
// again changes nothing.
func (s *Store) RequestRemoval(ctx context.Context, actor, address string, now time.Time) (Address, error) {
	return s.step(ctx, actor, address, []string{StateReleased, StateAvailable}, ActionRemovalRequested, func(tx pgx.Tx, current Address) (Address, map[string]any, error) {
		if current.RemovalRequestedAt != nil {
			return current, nil, errUnchanged
		}
		a, err := scan(tx.QueryRow(ctx, `
			UPDATE addresses SET removal_requested_at = $2, removal_requested_by = $3
			WHERE address = $1 RETURNING `+columns, address, now, actor))
		if err != nil {
			return a, nil, err
		}
		return a, nil, removalAsked(ctx, tx, address, now)
	})
}

// ConfirmRemoved marks an address whose removal was asked for removed: a YK
// member says the alias is off Exchange. A quarantine still running is kept.
func (s *Store) ConfirmRemoved(ctx context.Context, actor, address string, now time.Time) (Address, error) {
	return s.step(ctx, actor, address, []string{StateReleased, StateAvailable}, ActionRemoved, removedChange(ctx, address, nil, now))
}

// removedChange is confirm-removed's transition, by hand or by the Exchange
// worker's result (details names the command): the address becomes removed,
// and the commands still on its way are settled (settleLive): the alias is
// off Exchange.
func removedChange(ctx context.Context, address string, details map[string]any, now time.Time) func(pgx.Tx, Address) (Address, map[string]any, error) {
	return func(tx pgx.Tx, current Address) (Address, map[string]any, error) {
		if current.RemovalRequestedAt == nil {
			return Address{}, nil, wrongState(current, "removal not requested")
		}
		a, err := scan(tx.QueryRow(ctx, `
			UPDATE addresses SET state = 'removed', removed_at = $2
			WHERE address = $1 RETURNING `+columns, address, now))
		if err != nil {
			return a, nil, err
		}
		if err := confirmedOff(ctx, tx, address, now); err != nil {
			return a, nil, err
		}
		out := map[string]any{"from": current.State}
		for k, v := range details {
			out[k] = v
		}
		return a, out, nil
	}
}

// EndQuarantines makes every released address whose quarantine is over at now
// available, and says which.
func (s *Store) EndQuarantines(ctx context.Context, now time.Time) ([]string, error) {
	var ended []string
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			UPDATE addresses SET state = 'available'
			WHERE state = 'released' AND quarantine_until <= $1
			RETURNING address`, now)
		if err != nil {
			return err
		}
		ended, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, address := range ended {
			if err := audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionQuarantineEnded, Target: address}); err != nil {
				return err
			}
		}
		return nil
	})
	return ended, err
}

// PlanAdd is an alias to add to info@ in Exchange.
type PlanAdd struct {
	Address    string    `json:"address"`
	OwnerSub   *string   `json:"owner_sub"`
	AssignedAt time.Time `json:"assigned_at"`
}

// PlanRemove is an alias to take off info@ in Exchange.
type PlanRemove struct {
	Address            string    `json:"address"`
	State              string    `json:"state" enums:"released,available"`
	RemovalRequestedAt time.Time `json:"removal_requested_at"`
}

// ExchangePlan is what the alias wizard (hub ticket 10) does in Exchange: the
// pending addresses to add to Mailbox, the ones YK asked to take off. A
// released or available address is never taken off unless asked.
type ExchangePlan struct {
	Mailbox string `json:"mailbox" example:"info@yildizskylab.com"`
	// How the aliases reach Exchange now (EXCHANGE_ALIAS_MODE): manual, YK
	// adds and takes them off by hand from this plan and confirms each line;
	// auto, the Exchange worker does it and its result takes the step.
	ExchangeMode string       `json:"exchange_mode" enums:"manual,auto" example:"manual"`
	GeneratedAt  time.Time    `json:"generated_at"`
	Add          []PlanAdd    `json:"add"`
	Remove       []PlanRemove `json:"remove"`
}

// Plan is the exchange plan at now.
func (s *Store) Plan(ctx context.Context, now time.Time) (ExchangePlan, error) {
	mode := ExchangeManual
	if ExchangeAutoOn() {
		mode = ExchangeAuto
	}
	plan := ExchangePlan{Mailbox: Mailbox, ExchangeMode: mode, GeneratedAt: now.UTC(), Add: []PlanAdd{}, Remove: []PlanRemove{}}
	rows, err := s.db.Query(ctx, `SELECT `+columns+` FROM addresses
		WHERE state = 'pending' OR (removal_requested_at IS NOT NULL AND state <> 'removed')
		ORDER BY address`)
	if err != nil {
		return plan, err
	}
	list, err := collect(rows)
	if err != nil {
		return plan, err
	}
	for _, a := range list {
		if a.State == StatePending {
			plan.Add = append(plan.Add, PlanAdd{Address: a.Address, OwnerSub: a.OwnerSub, AssignedAt: a.AssignedAt})
		} else {
			plan.Remove = append(plan.Remove, PlanRemove{Address: a.Address, State: a.State, RemovalRequestedAt: *a.RemovalRequestedAt})
		}
	}
	return plan, nil
}

// Period is a stretch an address was active for an owner: from From until
// Until (nil while it still is). Mail is classified by the owner its address
// had when it arrived (SPEC §6.2; ticket 13), so mail of a pending, released
// or quarantined stretch, or of an earlier owner, never moves to whoever has
// the address now.
type Period struct {
	Address string
	// The owner's Keycloak subject; nil only after their account erasure.
	OwnerSub *string
	From     time.Time
	Until    *time.Time
}

// Covers says whether the address was the period's owner's at t.
func (p Period) Covers(t time.Time) bool {
	return !t.Before(p.From) && (p.Until == nil || t.Before(*p.Until))
}

// Periods are the stretches of the given addresses, by address, oldest
// first; an address never active is missing from the map.
func (s *Store) Periods(ctx context.Context, list []string) (map[string][]Period, error) {
	return PeriodsOf(ctx, s.db, list)
}

// Querier is a pool, a connection or a transaction.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// PeriodsOf are the stretches of the given addresses read through q, by
// address, oldest first.
func PeriodsOf(ctx context.Context, q Querier, list []string) (map[string][]Period, error) {
	periods, err := queryPeriods(ctx, q, `address = ANY($1)`, list)
	if err != nil {
		return nil, err
	}
	out := map[string][]Period{}
	for _, p := range periods {
		out[p.Address] = append(out[p.Address], p)
	}
	return out, nil
}

// PeriodsOfOwners are the stretches the given people had any address for,
// by owner, oldest first.
func PeriodsOfOwners(ctx context.Context, q Querier, owners []string) (map[string][]Period, error) {
	periods, err := queryPeriods(ctx, q, `owner_sub = ANY($1)`, owners)
	if err != nil {
		return nil, err
	}
	out := map[string][]Period{}
	for _, p := range periods {
		if p.OwnerSub != nil {
			out[*p.OwnerSub] = append(out[*p.OwnerSub], p)
		}
	}
	return out, nil
}

func queryPeriods(ctx context.Context, q Querier, where string, arg []string) ([]Period, error) {
	rows, err := q.Query(ctx, `
		SELECT address, owner_sub, active_from, active_until FROM address_periods
		WHERE `+where+` ORDER BY address, active_from, id`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Period
	for rows.Next() {
		var p Period
		if err := rows.Scan(&p.Address, &p.OwnerSub, &p.From, &p.Until); err != nil {
			return nil, err
		}
		p.From = p.From.UTC()
		if p.Until != nil {
			u := p.Until.UTC()
			p.Until = &u
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// openPeriod starts the stretch an address is active for owner, at now,
// and answers its id.
func openPeriod(ctx context.Context, tx pgx.Tx, address, owner string, now time.Time) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO address_periods (address, owner_sub, active_from) VALUES ($1, $2, $3) RETURNING id`,
		address, owner, now).Scan(&id)
	return id, err
}

// closePeriod ends the address's open stretch at now and answers its id;
// 0 when none was open.
func closePeriod(ctx context.Context, tx pgx.Tx, address string, now time.Time) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `UPDATE address_periods SET active_until = greatest($2, active_from)
		WHERE address = $1 AND active_until IS NULL RETURNING id`, address, now).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// errUnchanged ends a step that has nothing to do: the row is answered as it
// is and no audit line is written.
var errUnchanged = errors.New("unchanged")

// step locks address, checks its state is one of from, runs change and
// writes the audit line with the details change returns.
func (s *Store) step(ctx context.Context, actor, address string, from []string, action string,
	change func(pgx.Tx, Address) (Address, map[string]any, error)) (Address, error) {
	var out Address
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = stepIn(ctx, tx, actor, address, from, action, change)
		return err
	})
	if err != nil {
		return out, err
	}
	return s.withQuestion(ctx, out)
}

// stepIn is step in tx: the Exchange worker's results take the same steps
// in the transaction that records the result as consumed.
func stepIn(ctx context.Context, tx pgx.Tx, actor, address string, from []string, action string,
	change func(pgx.Tx, Address) (Address, map[string]any, error)) (Address, error) {
	current, err := lockRow(ctx, tx, address)
	if err != nil {
		return Address{}, err
	}
	if !slices.Contains(from, current.State) {
		return Address{}, wrongState(current, "")
	}
	out, details, err := change(tx, current)
	if errors.Is(err, errUnchanged) {
		return current, nil
	}
	if err != nil {
		return Address{}, err
	}
	return out, audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: action, Target: address, Details: details})
}

func wrongState(current Address, why string) error {
	params := map[string]any{"state": current.State}
	if why != "" {
		params["reason"] = why
	}
	return ErrWrongState.WithParams(params)
}

func lockRow(ctx context.Context, tx pgx.Tx, address string) (Address, error) {
	a, err := scan(tx.QueryRow(ctx, `SELECT `+columns+` FROM addresses WHERE address = $1 FOR UPDATE`, address))
	if errors.Is(err, pgx.ErrNoRows) {
		return Address{}, ErrNotFound
	}
	return a, err
}

func (s *Store) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.db, fn)
}
