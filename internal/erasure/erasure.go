// Package erasure is SkyMail's part of an account erasure (ticket 20;
// ADR 0051, ADR 0100; core
// docs/account-erasure-command.md): core's Erasure command (HTTP or
// core.account.erasure_requested) takes the person out of SkyMail.
//
//   - Their club addresses: released (active), taken back (pending), every row
//     naming them names Silinmiş kullanıcı (addresses.EraseOwnerTx, ticket 35);
//     their Club e-mail is wanted off their account (ticket 32), the erasure
//     does not wait for it. Nobody is told.
//   - Their mail stays in info@: no message is ever deleted (ADR 0100).
//     Their view of it goes (access rows, and with them their
//     read, star, archive and trash state); the stretches their addresses
//     were theirs keep their dates and name nobody (address_periods.owner_sub
//     null), so the mail of those stretches is nobody's. A message no person
//     sees any more goes to the team, "info@ / Sahipsiz", as unowned, in the
//     team's archive: the person's old mail is history, not new work for YK.
//   - Their drafts: deleted from info@ through Graph (send.EraseDrafts), and
//     the team's drafts written from their address with them; a draft whose
//     send may have gone out is a sent copy and stays in info@, its row goes.
//   - Their signature, their assignments and the reassignments they were the
//     leaver or the successor of, their send limits' rows: deleted.
//   - Their sends' records stay (counts and audit) without them: sender_sub
//     null (as classification reads an erased sender), no idempotency key or
//     request hash.
//   - Where another row names them as who did something (assigned_by,
//     updated_by, revoked_by, answered_by, removal_requested_by, the audit
//     log's actor, target and details), it names Silinmiş kullanıcı (core's
//     placeholder subject; null means SkyMail itself in those columns).
//
// Only the HTTP command carries school, personal and primary addresses:
// SkyMail keeps nothing by them (its rows go by the subject; info@'s mail is
// never deleted), so they are taken and not used.
//
// Idempotent on the request id: the work and its receipt are one
// transaction under the request's lock. A repeat answers the receipt. The
// access block and draft progress commit independently so they survive a
// retry (HTTP 202, or an event returned to a wait queue).
package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/accessgate"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
)

// Command is one Erasure command: core's deletion request and the person.
type Command struct {
	RequestID uuid.UUID
	// Subject is the person's Keycloak subject (lower-case UUID).
	Subject string
	// Deadline is when the answer is due: RequestBudget from when the
	// request came in (the route sets it); the zero time is RequestBudget
	// from Erase.
	Deadline time.Time
}

// Receipt is a completed erasure: the 200 answer, the first and every
// repeat.
type Receipt struct {
	RequestID   uuid.UUID
	CompletedAt time.Time
	Counts      map[string]int64
}

var (
	// ErrSubjectNotBlocked: core does not say it is erasing the person (a
	// live account): nothing is erased (409 subject_not_blocked).
	ErrSubjectNotBlocked = errors.New("erasure: core is not erasing the subject")
	// ErrSubjectUnverifiable: core could not be asked (503).
	ErrSubjectUnverifiable = errors.New("erasure: core could not say whether it is erasing the subject")
	// ErrCoreNotConfigured is ErrSubjectUnverifiable without CORE_URL:
	// nothing is erased until SkyMail can ask core.
	ErrCoreNotConfigured = fmt.Errorf("%w: CORE_URL is not set", ErrSubjectUnverifiable)
	// ErrInProgress: drafts are left in info@ to delete; what was done is
	// done (202, the same command again later).
	ErrInProgress = errors.New("erasure: in progress")
	// ErrMailboxUnavailable: Graph did not take a draft's deletion, or there
	// is no Graph client and there are drafts to delete (503).
	ErrMailboxUnavailable = errors.New("erasure: info@ could not be reached")
)

// Resolver is core's POST /v1/members/resolve (core.Client).
type Resolver interface {
	Resolve(ctx context.Context, subs []string) ([]core.Member, error)
}

// Drafts deletes the person's drafts from info@ (send.Service).
type Drafts interface {
	EraseDraftsWithProgress(ctx context.Context, sub string, addresses []string, deadline time.Time, record send.RecordDrafts) (send.ErasedDrafts, error)
}

// The command's time (spec §6: a service answers within 10 s, core waits
// 15): RequestBudget from the request's arrival, the token's check and
// core's answer included. The drafts in info@ stop txReserve before it,
// leaving the transaction its time; then the answer is 202.
const (
	RequestBudget = 8 * time.Second
	txReserve     = time.Second
	// askTimeout bounds core's answer about the person.
	askTimeout = 5 * time.Second
)

// Forgetter drops what is kept in memory of a person (core.Names: their
// name, kept for the lists).
type Forgetter interface {
	Forget(sub string)
}

// Service carries out Erasure commands.
type Service struct {
	transactions *pgxpool.Pool
	preparing    atomic.Bool
	db           *pgxpool.Pool
	core         Resolver
	drafts       Drafts
	now          func() time.Time
	logger       zerolog.Logger
	forget       []Forgetter
}

// WithForget makes an erasure drop what each of forget keeps of the person
// in memory (core.Names): their name is not shown again from it.
func (s *Service) WithForget(forget ...Forgetter) *Service {
	s.forget = append(s.forget, forget...)
	return s
}

// NewService erases in db, asking core (nil: CORE_URL is not set, nothing
// can be erased) whether the person is being erased and deleting drafts
// through drafts (nil: none are deleted from info@; tests).
func NewService(db *pgxpool.Pool, core Resolver, drafts Drafts, now func() time.Time, logger zerolog.Logger) *Service {
	return &Service{db: db, core: core, drafts: drafts, now: now, logger: logger}
}

// WithEventTransactions makes HTTP and the consumer serialize the entire
// command. The main pool owns the final transaction. s.db and the draft
// store share a separate two-connection pool for the gate and drafts.
func (s *Service) WithEventTransactions(main *pgxpool.Pool) *Service {
	s.transactions = main
	return s
}

// Erase carries out c: the receipt of a completed one at once; otherwise
// the person must be one core is erasing (or no longer knows: the account
// is gone), their drafts go from info@, then everything else in one
// transaction with the receipt.
func (s *Service) Erase(ctx context.Context, c Command) (Receipt, error) {
	if c.Deadline.IsZero() {
		c.Deadline = time.Now().Add(RequestBudget)
	}
	db := s.transactions
	if db != nil {
		attempt, cancel := context.WithDeadline(ctx, c.Deadline)
		defer cancel()
		ctx = attempt
	}
	// HTTP repeats and backup replay may answer an existing receipt
	// immediately. An event always takes the fresh check in EraseIn.
	if r, ok, err := s.completed(ctx, s.db, c.RequestID); err != nil || ok {
		return r, err
	}
	if db != nil && s.preparing.Load() {
		return Receipt{}, ErrInProgress
	}
	if db == nil {
		// Keep HTTP's original connection budget while events are off.
		if err := s.confirm(ctx, c); err != nil {
			return Receipt{}, err
		}
		if err := s.eraseDrafts(ctx, c); err != nil {
			return Receipt{}, err
		}
		db = s.db
	}
	var receipt Receipt
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var err error
		if s.transactions != nil {
			receipt, err = s.EraseIn(ctx, tx, c)
		} else {
			if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('skymail account erasure ' || $1, 0))`, c.RequestID.String()); err != nil {
				return err
			}
			var ok bool
			if receipt, ok, err = s.completed(ctx, tx, c.RequestID); err != nil || ok {
				return err
			}
			receipt, err = s.finish(ctx, tx, c)
		}
		return err
	})
	if err != nil {
		return Receipt{}, err
	}
	return receipt, nil
}

// EraseIn runs in the delivery's transaction. Never hold a main-pool slot
// waiting for another attempt's preparation or request lock. In particular,
// LockDraft holds a connection while the local draft transaction uses a second.
func (s *Service) EraseIn(ctx context.Context, tx pgx.Tx, c Command) (Receipt, error) {
	if !time.Now().Before(c.Deadline.Add(-txReserve)) || !s.preparing.CompareAndSwap(false, true) {
		return Receipt{}, ErrInProgress
	}
	defer s.preparing.Store(false)
	ctx, cancel := context.WithDeadline(ctx, c.Deadline)
	defer cancel()
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('skymail account erasure ' || $1, 0))`, c.RequestID.String()).Scan(&locked); err != nil {
		return Receipt{}, err
	}
	if !locked {
		return Receipt{}, ErrInProgress
	}
	if err := s.confirm(ctx, c); err != nil {
		return Receipt{}, err
	}
	if r, ok, err := s.completed(ctx, tx, c.RequestID); err != nil || ok {
		return r, err
	}
	if err := s.eraseDrafts(ctx, c); err != nil {
		return Receipt{}, err
	}
	return s.finish(ctx, tx, c)
}

func (s *Service) confirm(ctx context.Context, c Command) error {
	if err := s.blocked(ctx, c.Subject, c.Deadline.Add(-txReserve)); err != nil {
		return err
	}
	for _, f := range s.forget {
		f.Forget(c.Subject)
	}
	// Commit the access block before the first draft in every mode. It
	// survives incomplete work and rolled-back deliveries.
	return accessgate.Block(ctx, s.db, c.Subject, accessgate.SourceErasureCommand, s.now())
}

func (s *Service) finish(ctx context.Context, tx pgx.Tx, c Command) (Receipt, error) {
	counts, err := progress(ctx, tx, c.RequestID)
	if err != nil {
		return Receipt{}, err
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	done, err := EraseTx(ctx, tx, c.Subject, now)
	if err != nil {
		return Receipt{}, err
	}
	for k, v := range done {
		counts[k] += v
	}
	if err := completeCounts(counts); err != nil {
		return Receipt{}, err
	}
	raw, err := json.Marshal(counts)
	if err != nil {
		return Receipt{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO account_erasure_receipts (request_id, completed_at, counts) VALUES ($1, $2, $3)
		ON CONFLICT (request_id) DO UPDATE SET completed_at = EXCLUDED.completed_at, counts = EXCLUDED.counts`,
		c.RequestID, now, raw); err != nil {
		return Receipt{}, err
	}
	return Receipt{RequestID: c.RequestID, CompletedAt: now, Counts: counts}, nil
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// completed is the receipt of request id, ok when it is complete.
func (s *Service) completed(ctx context.Context, q querier, id uuid.UUID) (Receipt, bool, error) {
	var at *time.Time
	var raw []byte
	err := q.QueryRow(ctx, `SELECT completed_at, counts FROM account_erasure_receipts WHERE request_id = $1`, id).Scan(&at, &raw)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && at == nil) {
		return Receipt{}, false, nil
	}
	if err != nil {
		return Receipt{}, false, err
	}
	counts, err := readCounts(raw)
	if err != nil {
		return Receipt{}, false, err
	}
	if err := completeCounts(counts); err != nil {
		return Receipt{}, false, err
	}
	return Receipt{RequestID: id, CompletedAt: at.UTC(), Counts: counts}, true, nil
}

// progress are the counts an unfinished erasure kept (its drafts), locked.
func progress(ctx context.Context, tx pgx.Tx, id uuid.UUID) (map[string]int64, error) {
	counts := map[string]int64{}
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT counts FROM account_erasure_receipts WHERE request_id = $1 FOR UPDATE`, id).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return counts, nil
	}
	if err != nil {
		return nil, err
	}
	return readCounts(raw)
}

// blocked asks core whether it is erasing sub (a deletion request is open)
// or knows them no more (erased already, or never an account): only then is
// anything erased. A compromised caller cannot have a live person's data
// erased: core blocks the person before it sends the command, and SkyMail
// asks core with its own service account (core has no account access
// marker SkyMail reads; core's answer is that marker's source).
func (s *Service) blocked(ctx context.Context, sub string, deadline time.Time) error {
	if s.core == nil {
		return ErrCoreNotConfigured
	}
	if !time.Now().Before(deadline) {
		// The request's time went on the token (a slow key fetch): nothing
		// is done, the same command comes again.
		return ErrInProgress
	}
	actx, cancel := context.WithDeadline(ctx, earliest(time.Now().Add(askTimeout), deadline))
	defer cancel()
	answers, err := s.core.Resolve(actx, []string{sub})
	if err != nil || len(answers) != 1 || answers[0].Sub != sub {
		return ErrSubjectUnverifiable
	}
	if m := answers[0]; m.Found && !m.Erasing {
		return ErrSubjectNotBlocked
	}
	return nil
}

// eraseDrafts deletes the person's drafts from info@ by the command's
// deadline (txReserve before it), the counts kept on the receipt's row
// (which is not complete yet).
func (s *Service) eraseDrafts(ctx context.Context, c Command) error {
	if s.drafts == nil {
		return nil
	}
	rows, err := s.db.Query(ctx, `SELECT address FROM addresses WHERE owner_sub = $1 ORDER BY address`, c.Subject)
	if err != nil {
		return err
	}
	owned, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	// A time budget: the wall clock's, not the records' (s.now).
	_, err = s.drafts.EraseDraftsWithProgress(ctx, c.Subject, owned, c.Deadline.Add(-txReserve), func(ctx context.Context, tx pgx.Tx, done send.ErasedDrafts) error {
		return keep(ctx, tx, c.RequestID, done)
	})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, send.ErrDraftsLeft):
		return ErrInProgress
	case errors.Is(err, send.ErrNoGraph), errors.Is(err, send.ErrDraftGraph):
		return fmt.Errorf("%w: %w", ErrMailboxUnavailable, err)
	}
	return err
}

// keep is part of the transaction that removes one local draft. A failed
// count therefore cannot turn a lost draft into an uncounted completion.
func keep(ctx context.Context, tx pgx.Tx, id uuid.UUID, done send.ErasedDrafts) error {
	if _, err := tx.Exec(ctx, `INSERT INTO account_erasure_receipts (request_id) VALUES ($1) ON CONFLICT DO NOTHING`, id); err != nil {
		return err
	}
	counts, err := progress(ctx, tx, id)
	if err != nil {
		return err
	}
	counts["drafts_deleted_from_mailbox"] += int64(done.Deleted)
	counts["drafts_forgotten"] += int64(done.Forgotten)
	raw, err := json.Marshal(counts)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE account_erasure_receipts SET counts = $2 WHERE request_id = $1 AND completed_at IS NULL`, id, raw)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrInProgress
	}
	return nil
}

// EraseTx takes sub out of SkyMail's rows in tx at now (everything but the
// drafts in info@, which go first) and answers its counts. A second run
// finds nothing to change.
func EraseTx(ctx context.Context, tx pgx.Tx, sub string, now time.Time) (map[string]int64, error) {
	counts := map[string]int64{}
	view := reader.PersonView(sub)
	rows, err := tx.Query(ctx, `SELECT address FROM addresses WHERE owner_sub = $1 ORDER BY address`, sub)
	if err != nil {
		return nil, err
	}
	owned, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}

	erased, err := addresses.EraseOwnerTx(ctx, tx, sub, now)
	if err != nil {
		return nil, err
	}
	counts["addresses_released"] = int64(len(erased.Released))
	counts["addresses_cancelled"] = int64(len(erased.Cancelled))
	counts["addresses_anonymized"] = int64(len(erased.Anonymized))

	n := func(key string, sql string, args ...any) error {
		tag, err := tx.Exec(ctx, sql, args...)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		counts[key] += tag.RowsAffected()
		return nil
	}

	// The stretches keep their dates and name nobody: the mail of them is
	// nobody's (classification reads a null owner so).
	if err := n("address_periods_cleared", `UPDATE address_periods SET owner_sub = NULL WHERE owner_sub = $1`, sub); err != nil {
		return nil, err
	}

	// Their view goes, its state with it (message_states cascades); a
	// message no person sees any more goes to the team, archived.
	rows, err = tx.Query(ctx, `DELETE FROM access WHERE view = $1 RETURNING message_id`, view)
	if err != nil {
		return nil, err
	}
	seen, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, err
	}
	counts["access_rows_deleted"] = int64(len(seen))
	moved := []int64{}
	if len(seen) > 0 {
		rows, err = tx.Query(ctx, `
			INSERT INTO access (message_id, view, via, created_at)
			SELECT m.id, 'team', 'unowned', $2 FROM messages m
			WHERE m.id = ANY($1) AND m.duplicate_of IS NULL
				AND NOT EXISTS (SELECT 1 FROM access a WHERE a.message_id = m.id
					AND (a.view = 'team' OR (a.view LIKE 'person:%' AND `+reader.AccessOpens+`)))
			ON CONFLICT DO NOTHING
			RETURNING message_id`, seen, now)
		if err != nil {
			return nil, err
		}
		if moved, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
			return nil, err
		}
		if len(moved) > 0 {
			if _, err := tx.Exec(ctx, `
				INSERT INTO message_states (message_id, view, read_at, archived_at, updated_at)
				SELECT id, 'team', $2, $2, $2 FROM unnest($1::bigint[]) AS id
				ON CONFLICT DO NOTHING`, moved, now); err != nil {
				return nil, err
			}
		}
	}
	counts["messages_given_to_team"] = int64(len(moved))

	// What was given to them, and the reassignments they were the leaver or
	// the successor of (the assignments of the ones they left stay, plain).
	if err := n("assignments_deleted", `DELETE FROM assignments WHERE assignee_sub = $1`, sub); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE assignments SET reassignment_id = NULL
		WHERE reassignment_id IN (SELECT id FROM reassignments WHERE from_sub = $1 OR to_sub = $1)`, sub); err != nil {
		return nil, err
	}
	if err := n("reassignments_deleted", `DELETE FROM reassignments WHERE from_sub = $1 OR to_sub = $1`, sub); err != nil {
		return nil, err
	}

	// Their signature; their drafts' rows (those still here are sent
	// copies in info@, or the team's written from their address).
	if err := n("signatures_deleted", `DELETE FROM signatures WHERE owner = $1`, view); err != nil {
		return nil, err
	}
	if err := n("drafts_forgotten", `DELETE FROM drafts WHERE (owner_sub = $1 AND NOT team) OR (team AND from_address = ANY($2))`,
		sub, owned); err != nil {
		return nil, err
	}

	// Their sends' records stay without them; the rows of their limits go
	// (the mailbox's uploads of the last minutes count on, as nobody's).
	if err := n("sends_cleared", `UPDATE sends SET sender_sub = NULL, idempotency_key = NULL, request_hash = NULL
		WHERE sender_sub = $1`, sub); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM send_requests WHERE sender_sub = $1`, sub); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE send_attempts SET sender_sub = $2 WHERE sender_sub = $1`, sub, addresses.ErasedOwner); err != nil {
		return nil, err
	}

	// Where they did something to someone else's row, Silinmiş kullanıcı did.
	for _, q := range []string{
		`UPDATE assignments SET assigned_by = $2 WHERE assigned_by = $1`,
		`UPDATE reassignments SET assigned_by = $2 WHERE assigned_by = $1`,
		`UPDATE reassignments SET revoked_by = $2 WHERE revoked_by = $1`,
		`UPDATE message_states SET updated_by = $2 WHERE updated_by = $1`,
		`UPDATE signatures SET updated_by = $2 WHERE updated_by = $1`,
		`UPDATE drafts SET updated_by = $2 WHERE updated_by = $1`,
		`UPDATE release_questions SET answered_by = $2 WHERE answered_by = $1`,
		`UPDATE addresses SET assigned_by = $2 WHERE assigned_by = $1`,
		`UPDATE addresses SET removal_requested_by = $2 WHERE removal_requested_by = $1`,
		`UPDATE addresses SET previous = jsonb_set(previous, '{assigned_by}', to_jsonb($2::text))
			WHERE previous ->> 'assigned_by' = $1`,
		`UPDATE addresses SET previous = jsonb_set(previous, '{removal_requested_by}', to_jsonb($2::text))
			WHERE previous ->> 'removal_requested_by' = $1`,
	} {
		if err := n("actor_columns_replaced", q, sub, addresses.ErasedOwner); err != nil {
			return nil, err
		}
	}

	// The audit log keeps its lines (3 years): who, what and the details
	// name Silinmiş kullanıcı instead of them (their view: its placeholder).
	if err := n("audit_lines_changed", `
		UPDATE audit_log SET
			actor_sub = CASE WHEN actor_sub = $1 THEN $3 ELSE actor_sub END,
			target = CASE target WHEN $1 THEN $3 WHEN $2 THEN $4 ELSE target END,
			details = CASE WHEN jsonb_typeof(details) = 'object' THEN (
				SELECT coalesce(jsonb_object_agg(e.key, CASE e.value
					WHEN to_jsonb($1::text) THEN to_jsonb($3::text)
					WHEN to_jsonb($2::text) THEN to_jsonb($4::text)
					ELSE e.value END), '{}'::jsonb)
				FROM jsonb_each(details) AS e) ELSE details END
		WHERE actor_sub = $1 OR target IN ($1, $2)
			OR (strpos(details::text, $1) > 0 AND jsonb_typeof(details) = 'object' AND EXISTS (
				SELECT 1 FROM jsonb_each(details) AS e WHERE e.value IN (to_jsonb($1::text), to_jsonb($2::text))))`,
		sub, view, addresses.ErasedOwner, reader.PersonView(addresses.ErasedOwner)); err != nil {
		return nil, err
	}

	for k := range counts {
		if !slices.Contains(CountKeys, k) {
			return nil, fmt.Errorf("erasure: count %q is not one of CountKeys", k)
		}
	}
	return counts, nil
}

// CountKeys are every count an erasure answers (at most 32, snake_case).
var CountKeys = []string{
	"addresses_released", "addresses_cancelled", "addresses_anonymized", "address_periods_cleared",
	"access_rows_deleted", "messages_given_to_team", "assignments_deleted", "reassignments_deleted",
	"signatures_deleted", "drafts_deleted_from_mailbox", "drafts_forgotten", "sends_cleared",
	"actor_columns_replaced", "audit_lines_changed",
}

// earliest is the earlier of a and b.
func earliest(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
