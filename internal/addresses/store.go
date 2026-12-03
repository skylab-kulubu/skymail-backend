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
)

// Store is the mapping in PostgreSQL. Every change takes the row's lock and
// writes its audit line in the same transaction.
type Store struct {
	db *pgxpool.Pool
}

// NewStore keeps the mapping in db.
func NewStore(db *pgxpool.Pool) *Store {
	return &Store{db: db}
}

const columns = `address, owner_sub, state, assigned_by, assigned_at, exchange_confirmed_at,
	released_at, quarantine_until, removal_requested_at, removal_requested_by, removed_at`

func scan(row pgx.Row) (Address, error) {
	var a Address
	err := row.Scan(&a.Address, &a.OwnerSub, &a.State, &a.AssignedBy, &a.AssignedAt, &a.ExchangeConfirmedAt,
		&a.ReleasedAt, &a.QuarantineUntil, &a.RemovalRequestedAt, &a.RemovalRequestedBy, &a.RemovedAt)
	// Served in UTC, whatever the session's time zone.
	a.AssignedAt = a.AssignedAt.UTC()
	for _, t := range []**time.Time{&a.ExchangeConfirmedAt, &a.ReleasedAt, &a.QuarantineUntil, &a.RemovalRequestedAt, &a.RemovedAt} {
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

// List is every address in one of states (all of them when states is
// empty), by address.
func (s *Store) List(ctx context.Context, states []string) ([]Address, error) {
	if len(states) == 0 {
		states = States
	}
	rows, err := s.db.Query(ctx, `SELECT `+columns+` FROM addresses WHERE state = ANY($1) ORDER BY address`, states)
	if err != nil {
		return nil, err
	}
	return collect(rows)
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
	return a, err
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

// Assign gives address to owner for actor at now (see assignment for the
// state it takes). The person must not already have a pending or active
// address.
func (s *Store) Assign(ctx context.Context, actor, address, owner string, now time.Time) (Address, error) {
	if err := Validate(address); err != nil {
		return Address{}, err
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
				INSERT INTO addresses (address, owner_sub, state, assigned_by, assigned_at)
				VALUES ($1, $2, $3, $4, $5)
				RETURNING `+columns, address, owner, state, actor, now))
		} else {
			// Back to active keeps when Exchange was confirmed; back to
			// pending waits for a new confirmation and keeps the row as it
			// was in previous, for Cancel to restore.
			out, err = scan(tx.QueryRow(ctx, `
				UPDATE addresses a SET owner_sub = $2, state = $3, assigned_by = $4, assigned_at = $5,
					exchange_confirmed_at = CASE WHEN $3 = 'active' THEN coalesce(a.exchange_confirmed_at, $5) END,
					released_at = NULL, quarantine_until = NULL,
					removal_requested_at = NULL, removal_requested_by = NULL, removed_at = NULL,
					previous = CASE WHEN $3 = 'pending' THEN to_jsonb(a) - 'previous' END
				WHERE address = $1
				RETURNING `+columns, address, owner, state, actor, now))
		}
		if err != nil {
			return err
		}
		if state == StateActive {
			if err := openPeriod(ctx, tx, address, owner, now); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: ActionAssigned, Target: address,
			Details: map[string]any{"owner_sub": owner, "from": from, "state": state}})
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		// Another request got there first.
		if pgErr.ConstraintName == "addresses_one_live_per_owner" {
			return Address{}, ErrOwnerHasAddress
		}
		return Address{}, ErrTaken
	}
	return out, err
}

// ConfirmExchange marks a pending address active: a YK member says the alias
// is in Exchange.
func (s *Store) ConfirmExchange(ctx context.Context, actor, address string, now time.Time) (Address, error) {
	return s.step(ctx, actor, address, []string{StatePending}, ActionExchangeConfirmed, func(tx pgx.Tx, _ Address) (Address, map[string]any, error) {
		a, err := scan(tx.QueryRow(ctx, `
			UPDATE addresses SET state = 'active', exchange_confirmed_at = $2, previous = NULL
			WHERE address = $1 RETURNING `+columns, address, now))
		if err != nil {
			return a, nil, err
		}
		return a, nil, openPeriod(ctx, tx, address, *a.OwnerSub, now)
	})
}

// Cancel takes back a pending assignment. An address SkyMail never had
// before goes (its alias was never confirmed in Exchange, so a typo is not
// quarantined); one given again from released, available or removed goes
// back to that row as it was, quarantine and removal request included.
func (s *Store) Cancel(ctx context.Context, actor, address string) error {
	_, err := s.step(ctx, actor, address, []string{StatePending}, ActionCancelled, func(tx pgx.Tx, current Address) (Address, map[string]any, error) {
		details := map[string]any{"owner_sub": current.OwnerSub}
		var restored *string
		err := tx.QueryRow(ctx, `
			UPDATE addresses a SET (owner_sub, state, assigned_by, assigned_at, exchange_confirmed_at, released_at,
					quarantine_until, removal_requested_at, removal_requested_by, removed_at, previous) =
				(SELECT p.owner_sub, p.state, p.assigned_by, p.assigned_at, p.exchange_confirmed_at, p.released_at,
					p.quarantine_until, p.removal_requested_at, p.removal_requested_by, p.removed_at, NULL::jsonb
				 FROM jsonb_populate_record(NULL::addresses, a.previous) p)
			WHERE address = $1 AND previous IS NOT NULL
			RETURNING state`, address).Scan(&restored)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			_, err = tx.Exec(ctx, `DELETE FROM addresses WHERE address = $1`, address)
		case err == nil:
			details["restored"] = *restored
		}
		return current, details, err
	})
	return err
}

// Release lets an active address go: its owner left YK, or YK let it go. The
// alias stays in Exchange; nobody else is given it until QuarantineEnd(now).
// actor is audit.System for the nightly YK check.
func (s *Store) Release(ctx context.Context, actor, address string, now time.Time) (Address, error) {
	return s.step(ctx, actor, address, []string{StateActive}, ActionReleased, func(tx pgx.Tx, current Address) (Address, map[string]any, error) {
		until := QuarantineEnd(now)
		a, err := scan(tx.QueryRow(ctx, `
			UPDATE addresses SET state = 'released', released_at = $2, quarantine_until = $3
			WHERE address = $1 RETURNING `+columns, address, now, until))
		if err != nil {
			return a, nil, err
		}
		if err := closePeriod(ctx, tx, address, now); err != nil {
			return a, nil, err
		}
		return a, map[string]any{"owner_sub": current.OwnerSub, "quarantine_until": until.UTC()}, nil
	})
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
		return a, nil, err
	})
}

// ConfirmRemoved marks an address whose removal was asked for removed: a YK
// member says the alias is off Exchange. A quarantine still running is kept.
func (s *Store) ConfirmRemoved(ctx context.Context, actor, address string, now time.Time) (Address, error) {
	return s.step(ctx, actor, address, []string{StateReleased, StateAvailable}, ActionRemoved, func(tx pgx.Tx, current Address) (Address, map[string]any, error) {
		if current.RemovalRequestedAt == nil {
			return Address{}, nil, wrongState(current, "removal not requested")
		}
		a, err := scan(tx.QueryRow(ctx, `
			UPDATE addresses SET state = 'removed', removed_at = $2
			WHERE address = $1 RETURNING `+columns, address, now))
		return a, map[string]any{"from": current.State}, err
	})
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
	Mailbox     string       `json:"mailbox" example:"info@yildizskylab.com"`
	GeneratedAt time.Time    `json:"generated_at"`
	Add         []PlanAdd    `json:"add"`
	Remove      []PlanRemove `json:"remove"`
}

// Plan is the exchange plan at now.
func (s *Store) Plan(ctx context.Context, now time.Time) (ExchangePlan, error) {
	plan := ExchangePlan{Mailbox: Mailbox, GeneratedAt: now.UTC(), Add: []PlanAdd{}, Remove: []PlanRemove{}}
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

// openPeriod starts the stretch an address is active for owner, at now.
func openPeriod(ctx context.Context, tx pgx.Tx, address, owner string, now time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO address_periods (address, owner_sub, active_from) VALUES ($1, $2, $3)`,
		address, owner, now)
	return err
}

// closePeriod ends the address's open stretch at now.
func closePeriod(ctx context.Context, tx pgx.Tx, address string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE address_periods SET active_until = greatest($2, active_from)
		WHERE address = $1 AND active_until IS NULL`, address, now)
	return err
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
		current, err := lockRow(ctx, tx, address)
		if err != nil {
			return err
		}
		if !slices.Contains(from, current.State) {
			return wrongState(current, "")
		}
		var details map[string]any
		out, details, err = change(tx, current)
		if errors.Is(err, errUnchanged) {
			out = current
			return nil
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Actor: actor, Action: action, Target: address, Details: details})
	})
	return out, err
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
