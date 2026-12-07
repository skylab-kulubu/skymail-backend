package addresses

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/skylab-kulubu/skykit-go/obs"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
)

// The Exchange side of an address (hub ticket 10, e-skylab ADR 0104): with
// EXCHANGE_ALIAS_MODE=auto every transition that needs the alias added to
// info@ or taken off writes a command to exchange_commands in its own
// transaction; the relay (internal/exchangesync) publishes it, the Exchange
// worker applies it, and its result comes back to take the address's next
// step by the same code a YK member's confirm-exchange or confirm-removed
// takes. manual (the default) writes no command: YK adds the alias by hand
// from the exchange plan and confirms, as before; both kinds of confirmation
// work in both modes.

// The modes (EXCHANGE_ALIAS_MODE).
const (
	ExchangeManual = "manual"
	ExchangeAuto   = "auto"
)

// exchangeAuto is the process's mode: set once at startup, before serving
// (SetExchangeMode). Package-wide rather than the Store's, so the
// transitions other packages run in their own transactions (the Erasure
// command's EraseOwnerTx) follow it too.
var exchangeAuto atomic.Bool

// SetExchangeMode sets the mode: ExchangeAuto writes commands, anything else
// (ExchangeManual) none.
func SetExchangeMode(mode string) { exchangeAuto.Store(mode == ExchangeAuto) }

// ExchangeAutoOn says whether the transitions write commands.
func ExchangeAutoOn() bool { return exchangeAuto.Load() }

// The states of a command (exchange_commands.state).
const (
	CommandPending    = "pending"
	CommandPublished  = "published"
	CommandSucceeded  = "succeeded"
	CommandFailed     = "failed"
	CommandExpired    = "expired"
	CommandSuperseded = "superseded"
)

// The audit log's actions of the Exchange worker's results; the target is the
// address. A result that makes the address active or removed writes
// ActionExchangeConfirmed or ActionRemoved, as a YK member's confirmation
// does, with the command in its details.
const (
	// ActionExchangeFailed: the worker could not apply the command for good
	// (details: command, operation, reason).
	ActionExchangeFailed = "address.exchange_failed"
	// ActionExchangeNotConfirmed: the alias was added but core no longer says
	// the owner may have the address (details.reason): it stays pending, YK
	// cancels it.
	ActionExchangeNotConfirmed = "address.exchange_not_confirmed"
	// ActionExchangeRetried: YK asked for a new command after a failure.
	ActionExchangeRetried = "address.exchange_retried"
)

// Exchange is an address's last command as GET /v1/addresses shows it (auto
// mode; null in manual): on its way (pending, published), done (succeeded),
// failed for good with its reason, or expired with no result.
type Exchange struct {
	State  string  `json:"state" enums:"pending,published,succeeded,failed,expired"`
	Reason *string `json:"reason" enums:"address_in_use,primary_address,invalid_alias,rejected"`
}

var (
	// ErrExchangeManual: the step needs EXCHANGE_ALIAS_MODE=auto.
	ErrExchangeManual = apperrors.New("address.exchange_manual",
		"Exchange is updated by hand (EXCHANGE_ALIAS_MODE=manual): use the exchange plan and confirm-exchange or confirm-removed.", fiber.StatusConflict)
	// ErrExchangeInProgress: a command of the address is on its way.
	ErrExchangeInProgress = apperrors.New("address.exchange_in_progress",
		"A command of the address is on its way to Exchange; wait for its result.", fiber.StatusConflict)
	// ErrNoExchangeWork: the address needs nothing in Exchange.
	ErrNoExchangeWork = apperrors.New("address.no_exchange_work",
		"The address needs nothing in Exchange: it is not pending and its removal was not asked for.", fiber.StatusConflict)
)

// enqueueCommand writes a command of op for address (its row locked by the
// caller) at now, as the address's next version, with the traceparent of
// ctx's span (the request that caused it; the relay carries it); nothing in
// manual mode.
func enqueueCommand(ctx context.Context, tx pgx.Tx, address string, op exchangecmd.Operation, now time.Time) error {
	if !ExchangeAutoOn() {
		return nil
	}
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO exchange_commands (id, address, operation, version, state, created_at, expires_at, next_attempt_at, traceparent)
		SELECT $1, $2, $3, coalesce(max(version), 0) + 1, 'pending', $4, $5, $4, NULLIF($6, '')
		FROM exchange_commands WHERE address = $2`,
		id, address, string(op), now, now.Add(exchangecmd.CommandLifetime), obs.TraceParent(ctx))
	return err
}

// settleLive is what confirming the address by hand (or by a result) does to
// its commands still on their way, op being where the address now stands
// (add: the alias is in Exchange; remove: it is off):
//
//   - a command of op: superseded, its effect is the address's state;
//   - a command of the other operation never tried: superseded, it never
//     left SkyMail;
//   - one of the other operation that may have reached the broker: kept,
//     and a command of op follows it in the address's order, so whatever
//     the worker does last leaves Exchange as the address says.
func settleLive(ctx context.Context, tx pgx.Tx, address string, op exchangecmd.Operation, now time.Time) error {
	var follow bool
	err := tx.QueryRow(ctx, `WITH settled AS (
			UPDATE exchange_commands SET state = 'superseded', finished_at = $3
			WHERE address = $1 AND state IN ('pending', 'published')
				AND (operation = $2 OR (state = 'pending' AND attempts = 0))
			RETURNING id)
		SELECT EXISTS (SELECT 1 FROM exchange_commands WHERE address = $1 AND state IN ('pending', 'published')
			AND id NOT IN (SELECT id FROM settled))`, address, string(op), now).Scan(&follow)
	if err != nil || !follow {
		return err
	}
	return enqueueCommand(ctx, tx, address, op, now)
}

// cancelExchange is what taking back a pending assignment does in Exchange
// (cancel; the Erasure command too), by the address's last command:
//
//   - an add never tried: superseded, nothing ever left SkyMail;
//   - an add the broker may have (published, succeeded, expired with no
//     result, or tried with no confirm): a remove follows it, behind it in
//     the address's order (the row goes back to its previous state, removed
//     or asked to be taken off, or goes: either way the alias must be off);
//   - an add that failed for good, or no add: nothing.
func cancelExchange(ctx context.Context, tx pgx.Tx, address string, now time.Time) error {
	var id uuid.UUID
	var op, state string
	var attempts int
	err := tx.QueryRow(ctx, `SELECT id, operation, state, attempts FROM exchange_commands
		WHERE address = $1 ORDER BY version DESC LIMIT 1 FOR UPDATE`, address).Scan(&id, &op, &state, &attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || op != string(exchangecmd.OperationAdd) {
		return err
	}
	switch state {
	case CommandPending:
		if attempts == 0 {
			_, err := tx.Exec(ctx, `UPDATE exchange_commands SET state = 'superseded', finished_at = $2 WHERE id = $1`, id, now)
			return err
		}
	case CommandPublished, CommandSucceeded, CommandExpired:
	default:
		return nil
	}
	return enqueueCommand(ctx, tx, address, exchangecmd.OperationRemove, now)
}

// withExchange puts on each of list its last command (auto mode).
func withExchange(ctx context.Context, q Querier, list []Address) error {
	if len(list) == 0 {
		return nil
	}
	addrs := make([]string, len(list))
	for i, a := range list {
		addrs[i] = a.Address
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT ON (address) address, state, reason FROM exchange_commands
		WHERE address = ANY($1) ORDER BY address, version DESC`, addrs)
	if err != nil {
		return err
	}
	defer rows.Close()
	last := map[string]*Exchange{}
	for rows.Next() {
		var address, state string
		var reason *string
		if err := rows.Scan(&address, &state, &reason); err != nil {
			return err
		}
		if state == CommandSuperseded {
			// Taken back or overtaken by hand: no work of the worker's.
			continue
		}
		last[address] = &Exchange{State: state, Reason: reason}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range list {
		list[i].Exchange = last[list[i].Address]
	}
	return nil
}

// The outcomes of a result (ApplyExchangeResult).
const (
	// ResultConfirmed: the address became active.
	ResultConfirmed = "confirmed"
	// ResultRemoved: the address became removed.
	ResultRemoved = "removed"
	// ResultFailed: the command failed for good; the address is as it was.
	ResultFailed = "failed"
	// ResultNotConfirmed: added, but core no longer lets the owner have it.
	ResultNotConfirmed = "not_confirmed"
	// ResultRecorded: the result of an older or superseded command, or one
	// whose address moved on meanwhile: recorded, nothing else.
	ResultRecorded = "recorded"
	// ResultUnknownCommand: no such command (it was cleaned up): nothing.
	ResultUnknownCommand = "unknown_command"
)

// ResultOutcomes are ApplyExchangeResult's outcomes, in a stable order.
var ResultOutcomes = []string{ResultConfirmed, ResultRemoved, ResultFailed, ResultNotConfirmed, ResultRecorded, ResultUnknownCommand}

// ErrResultMismatch is a result whose version or operation is not its
// command's: never applied (to the DLQ).
var ErrResultMismatch = errors.New("addresses: the result is not its command's")

// MembershipOf asks core whether owner may have an address (membership.Check).
type MembershipOf func(ctx context.Context, owner string) (Membership, error)

// ApplyExchangeResult takes the Exchange worker's result r in tx (the
// transaction that records it as consumed), at now:
//
//   - the command's row records it: succeeded or failed (unless it was
//     superseded), already, reason, when;
//   - the result of the address's last command moves the address by the
//     code of a YK member's confirmation: added and still pending →
//     confirm-exchange's transition (core is asked again: ask; it may say the
//     owner may no longer have it, and the address stays pending), removed
//     and its removal asked for → confirm-removed's; failed → an audit line,
//     the address as it was;
//   - an older command's result, or a superseded one's, is only recorded.
//
// ask failing is a transient error: nothing is written.
func ApplyExchangeResult(ctx context.Context, tx pgx.Tx, r exchangecmd.Result, ask MembershipOf, now time.Time) (string, error) {
	var address string
	err := tx.QueryRow(ctx, `SELECT address FROM exchange_commands WHERE id = $1`, r.CommandID).Scan(&address)
	if errors.Is(err, pgx.ErrNoRows) {
		return ResultUnknownCommand, nil
	}
	if err != nil {
		return "", err
	}
	// The address's row first, as every transition takes it; it may be gone
	// (a pending address that was never in Exchange, taken back).
	current, err := lockRow(ctx, tx, address)
	exists := err == nil
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}
	var op, state string
	var version int64
	if err := tx.QueryRow(ctx, `SELECT operation, state, version FROM exchange_commands WHERE id = $1 FOR UPDATE`, r.CommandID).
		Scan(&op, &state, &version); err != nil {
		return "", err
	}
	want := exchangecmd.OperationAdd
	if r.Outcome == exchangecmd.OutcomeRemoved || (r.Outcome == exchangecmd.OutcomeFailed && r.Operation == exchangecmd.OperationRemove) {
		want = exchangecmd.OperationRemove
	}
	if r.Version != version || op != string(want) {
		return "", fmt.Errorf("%w: command %s is %s version %d, the result %s version %d", ErrResultMismatch, r.CommandID, op, version, r.Outcome, r.Version)
	}
	next := CommandSucceeded
	var reason *string
	if r.Outcome == exchangecmd.OutcomeFailed {
		next, reason = CommandFailed, &r.Reason
	}
	superseded := state == CommandSuperseded
	if _, err := tx.Exec(ctx, `
		UPDATE exchange_commands SET
			state = CASE WHEN state IN ('pending', 'published', 'expired') THEN $2 ELSE state END,
			finished_at = coalesce(finished_at, $5),
			already = $3, reason = $4, result_at = coalesce(result_at, $5)
		WHERE id = $1`, r.CommandID, next, r.Already, reason, now); err != nil {
		return "", err
	}
	var last int64
	if err := tx.QueryRow(ctx, `SELECT max(version) FROM exchange_commands WHERE address = $1`, address).Scan(&last); err != nil {
		return "", err
	}
	if superseded || version < last || !exists {
		return ResultRecorded, nil
	}
	details := map[string]any{"by": "exchange_worker", "command": r.CommandID.String()}
	switch {
	case r.Outcome == exchangecmd.OutcomeFailed:
		return ResultFailed, audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionExchangeFailed, Target: address,
			Details: map[string]any{"command": r.CommandID.String(), "operation": string(r.Operation), "reason": r.Reason}})
	case r.Outcome == exchangecmd.OutcomeAdded && current.State == StatePending && current.OwnerSub != nil:
		owner := *current.OwnerSub
		m, err := ask(ctx, owner)
		if err != nil {
			return "", err
		}
		if why := m.Ineligible(); why != "" {
			return ResultNotConfirmed, audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: ActionExchangeNotConfirmed, Target: address,
				Details: map[string]any{"command": r.CommandID.String(), "reason": why}})
		}
		if _, err := stepIn(ctx, tx, audit.System, address, []string{StatePending}, ActionExchangeConfirmed,
			confirmChange(ctx, address, owner, &m, details, now)); err != nil {
			return "", err
		}
		return ResultConfirmed, nil
	case r.Outcome == exchangecmd.OutcomeRemoved && current.RemovalRequestedAt != nil &&
		(current.State == StateReleased || current.State == StateAvailable):
		if _, err := stepIn(ctx, tx, audit.System, address, []string{StateReleased, StateAvailable}, ActionRemoved,
			removedChange(ctx, address, details, now)); err != nil {
			return "", err
		}
		return ResultRemoved, nil
	}
	return ResultRecorded, nil
}

// ExpireCommands marks the commands past their expires_at with no result
// expired, at now: the worker no longer applies them. It answers how many.
func (s *Store) ExpireCommands(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.db.Exec(ctx, `UPDATE exchange_commands SET state = 'expired', finished_at = $1
		WHERE state IN ('pending', 'published') AND expires_at <= $1`, now)
	return tag.RowsAffected(), err
}

// needsWork is the SQL of an address row a that needs the alias added
// (pending) or taken off (released or available, its removal asked for),
// as the operation it needs, or NULL.
const needsWork = `CASE WHEN a.state = 'pending' THEN 'add'
	WHEN a.state IN ('released', 'available') AND a.removal_requested_at IS NOT NULL THEN 'remove' END`

// noCommandFor is the SQL that holds when the address a has no command on its
// way and its last command is not one of the same operation that ended
// (succeeded: done; failed: failed for good, YK retries) .
const noCommandFor = `NOT EXISTS (SELECT 1 FROM exchange_commands c WHERE c.address = a.address AND c.state IN ('pending', 'published'))
	AND NOT EXISTS (SELECT 1 FROM (SELECT operation, state FROM exchange_commands c WHERE c.address = a.address
		ORDER BY version DESC LIMIT 1) l WHERE l.operation = (` + needsWork + `) AND l.state IN ('succeeded', 'failed'))`

// EnqueueMissing writes a command for every address that needs Exchange
// work and has none on its way (auto mode; the sweeper): one switched from
// manual, one whose command expired. Not one whose last command of that
// operation failed for good (YK's retry) or succeeded (core refused the
// owner). It answers how many it wrote.
func (s *Store) EnqueueMissing(ctx context.Context, now time.Time) (int, error) {
	if !ExchangeAutoOn() {
		return 0, nil
	}
	rows, err := s.db.Query(ctx, `SELECT a.address FROM addresses a
		WHERE (`+needsWork+`) IS NOT NULL AND `+noCommandFor+` ORDER BY a.address LIMIT 500`)
	if err != nil {
		return 0, err
	}
	candidates, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	written := 0
	for _, address := range candidates {
		err := s.inTx(ctx, func(tx pgx.Tx) error {
			if _, err := lockRow(ctx, tx, address); err != nil {
				if errors.Is(err, ErrNotFound) {
					return nil
				}
				return err
			}
			// Again under the row's lock: a transition may have written
			// one meanwhile.
			var op *string
			if err := tx.QueryRow(ctx, `SELECT `+needsWork+` FROM addresses a WHERE a.address = $1 AND `+noCommandFor,
				address).Scan(&op); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				return err
			}
			if op == nil {
				return nil
			}
			written++
			return enqueueCommand(ctx, tx, address, exchangecmd.Operation(*op), now)
		})
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// CommandRetention is how long a finished command is kept; an address's last
// one always is.
const CommandRetention = 90 * 24 * time.Hour

// CleanupCommands deletes the finished commands older than CommandRetention
// at now, but no address's last one.
func (s *Store) CleanupCommands(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM exchange_commands c
		WHERE c.finished_at < $1
			AND c.version < (SELECT max(version) FROM exchange_commands l WHERE l.address = c.address)`, now.Add(-CommandRetention))
	return tag.RowsAffected(), err
}

// RetryExchange writes a new command for address at YK's request (actor) at
// now: auto mode, an address that needs Exchange work, none on its way.
// Its last command failed for good (or expired): the cause was put right.
func (s *Store) RetryExchange(ctx context.Context, actor, address string, now time.Time) (Address, error) {
	if !ExchangeAutoOn() {
		return Address{}, ErrExchangeManual
	}
	return s.step(ctx, actor, address, States, ActionExchangeRetried, func(tx pgx.Tx, current Address) (Address, map[string]any, error) {
		var op *string
		if err := tx.QueryRow(ctx, `SELECT `+needsWork+` FROM addresses a WHERE a.address = $1`, address).Scan(&op); err != nil {
			return Address{}, nil, err
		}
		if op == nil {
			return Address{}, nil, ErrNoExchangeWork.WithParams(map[string]any{"state": current.State})
		}
		var live bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM exchange_commands WHERE address = $1 AND state IN ('pending', 'published'))`,
			address).Scan(&live); err != nil {
			return Address{}, nil, err
		}
		if live {
			return Address{}, nil, ErrExchangeInProgress
		}
		return current, map[string]any{"operation": *op}, enqueueCommand(ctx, tx, address, exchangecmd.Operation(*op), now)
	})
}
