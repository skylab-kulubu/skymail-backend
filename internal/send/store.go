package send

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
)

// The states of a send (sends.state; the migration says what each means).
const (
	StateSending      = "sending"
	StateSent         = "sent"
	StateUnknown      = "unknown"
	StateFailed       = "failed"
	StateConfirmed    = "confirmed"
	StateFromMismatch = "from_mismatch"
)

// States are every state, in the order the API lists them.
var States = []string{StateSending, StateSent, StateUnknown, StateFailed, StateConfirmed, StateFromMismatch}

// Errors of the send record.
var (
	// ErrRateLimited is a limit reached; its params name the limit, its
	// Retry-After when the send fits again.
	ErrRateLimited = apperrors.New("mail.rate_limited", "Gönderim sınırına ulaştın.", fiber.StatusTooManyRequests)
	// ErrKeyReused is an Idempotency-Key the sender used for another
	// message.
	ErrKeyReused = apperrors.New("mail.idempotency_key_reused",
		"Bu Idempotency-Key başka bir ileti için kullanıldı.", fiber.StatusUnprocessableEntity)
	// ErrNotFound is a send that is not the caller's or does not exist.
	ErrNotFound = apperrors.New("mail.send_not_found", "Gönderim bulunamadı.", fiber.StatusNotFound)
)

// Send is a send's record, as its sender sees it. It holds no content.
type Send struct {
	ID    uuid.UUID `json:"id" example:"6f0e5c9a-1b2c-4d3e-8f90-a1b2c3d4e5f6"`
	State string    `json:"state" enums:"sending,sent,unknown,failed,confirmed,from_mismatch"`
	// From is the address asked for.
	From        string `json:"from" example:"kagan.kivanc@yildizskylab.com"`
	Recipients  int    `json:"recipients" example:"2"`
	Attachments int    `json:"attachments" example:"1"`
	SizeBytes   int64  `json:"size_bytes" example:"48213"`
	// Error is why it failed: Graph's status and error code, or a class
	// of failure.
	Error     string     `json:"error,omitempty" example:"graph: 403 ErrorSendAsDenied"`
	CreatedAt time.Time  `json:"created_at"`
	SentAt    *time.Time `json:"sent_at,omitempty"`
	// CheckedAt is when the reader found the sent copy and compared its
	// from (confirmed or from_mismatch).
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	// MessageID is the sent copy in the index (GET /v1/me/messages/{id}),
	// once the reader found it.
	MessageID *int64 `json:"message_id,omitempty" example:"42"`
	// Attempts are the tries Graph was asked to send it in (a passing
	// failure is tried again by the same request, at most MaxAttempts).
	Attempts int `json:"attempts" example:"1"`
	// Retryable: it failed passingly (Graph busy or down, a timeout, the
	// network) and the same request may try it again (after RetryGap,
	// while Attempts < MaxAttempts).
	Retryable bool `json:"retryable,omitempty"`

	hash        []byte
	draftID     string
	lastAttempt time.Time
}

// A failed send whose failure was passing is tried again by the same
// request (the same Idempotency-Key and message): at most MaxAttempts in
// all, RetryGap apart. Any other failure (Graph refusing the message or
// the address, the address gone) is only answered again: nothing goes to
// Graph.
const (
	MaxAttempts = 3
	RetryGap    = 30 * time.Second
)

// SendPage is a page of a sender's sends, newest first.
type SendPage struct {
	Items    []Send `json:"items"`
	Page     int    `json:"page"`
	PageSize int    `json:"page_size"`
	HasMore  bool   `json:"has_more"`
}

// Store keeps the sends in PostgreSQL.
type Store struct {
	db *pgxpool.Pool
}

// NewStore keeps the sends in db.
func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

const sendColumns = `id, state, from_address, recipients, attachments, size_bytes, coalesce(error, ''),
	created_at, sent_at, checked_at, message_id, request_hash, coalesce(draft_id, ''),
	attempts, retryable, coalesce(last_attempt_at, created_at)`

func scanSend(row pgx.Row) (Send, error) {
	var s Send
	err := row.Scan(&s.ID, &s.State, &s.From, &s.Recipients, &s.Attachments, &s.SizeBytes, &s.Error,
		&s.CreatedAt, &s.SentAt, &s.CheckedAt, &s.MessageID, &s.hash, &s.draftID,
		&s.Attempts, &s.Retryable, &s.lastAttempt)
	s.CreatedAt = s.CreatedAt.UTC()
	s.lastAttempt = s.lastAttempt.UTC()
	for _, t := range []*time.Time{s.SentAt, s.CheckedAt} {
		if t != nil {
			*t = t.UTC()
		}
	}
	return s, err
}

// Reserve records p as sub's send under key, as sending, before Graph is
// asked; one transaction under the sender's lock, so two requests of the
// same person are counted one after the other:
//
//   - a send of the sender's still sending after staleAfter was cut off:
//     unknown;
//   - the per-minute limit counts every send request taken (send_requests):
//     a new send, the same one again, a retry; not the same one again
//     while it is still being sent (answered at once, Graph not asked).
//     Over it, ErrRateLimited with when one fits again;
//   - an earlier send of key answers instead (replayed true): the same
//     request is never sent twice; key used for another message is
//     ErrKeyReused. A failed one whose failure was passing is tried again
//     under its record (at most MaxAttempts, RetryGap after the last), the
//     checks below applying as to a new send; any other answers again;
//   - from must still be sub's active address (mail.ErrNoActiveAddress,
//     ErrFromNotAllowed);
//   - recipients in the last 24 hours (a failed send reached nobody and
//     does not count): ErrRateLimited with when it fits.
func (s *Store) Reserve(ctx context.Context, sub, key string, p Prepared, limits Limits, now time.Time) (Send, bool, error) {
	var out Send
	replayed, reused := false, false
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('skymail send ' || $1, 0))`, sub); err != nil {
			return err
		}
		// A send cut off while sending (the task stopped) may have gone
		// out: unknown, never sending for ever. Its time is its last
		// attempt's: a retry of an old send is not cut off.
		if _, err := tx.Exec(ctx, `
			UPDATE sends SET state = 'unknown', error = 'interrupted', updated_at = $3
			WHERE sender_sub = $1 AND state = 'sending' AND coalesce(last_attempt_at, created_at) < $2`,
			sub, now.Add(-staleAfter), now); err != nil {
			return err
		}

		earlier, err := scanSend(tx.QueryRow(ctx, `SELECT `+sendColumns+` FROM sends WHERE sender_sub = $1 AND idempotency_key = $2`, sub, key))
		if err == nil && earlier.State == StateSending && bytes.Equal(earlier.hash, p.Hash) {
			// Still being sent: answered at once, and it takes nothing of
			// the minute (Graph is not asked).
			out, replayed = earlier, true
			return nil
		}
		if err := checkMinute(ctx, tx, sub, limits, now); err != nil {
			return err
		}
		// Taken: it counts, whatever it turns out to be.
		if _, err := tx.Exec(ctx, `INSERT INTO send_requests (sender_sub, at) VALUES ($1, $2)`, sub, now); err != nil {
			return err
		}

		retry := uuid.Nil
		switch {
		case err == nil:
			if !bytes.Equal(earlier.hash, p.Hash) {
				// Answered after the commit: the request still counts.
				reused = true
				return nil
			}
			if !earlier.mayRetry(now) {
				out, replayed = earlier, true
				return nil
			}
			retry = earlier.ID
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}

		var address string
		err = tx.QueryRow(ctx, `SELECT address FROM addresses WHERE owner_sub = $1 AND state = 'active' FOR SHARE`, sub).Scan(&address)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return mail.ErrNoActiveAddress
		case err != nil:
			return err
		case address != p.From:
			return ErrFromNotAllowed
		}

		if err := checkDay(ctx, tx, sub, p, limits, now); err != nil {
			return err
		}

		if retry != uuid.Nil {
			// The same record and UUID: a draft of the failed try left
			// behind is never sent, and the reader reads no draft.
			out, err = scanSend(tx.QueryRow(ctx, `
				UPDATE sends SET state = 'sending', error = NULL, retryable = false, draft_id = NULL, sent_at = NULL,
					attempts = attempts + 1, last_attempt_at = $2, updated_at = $2
				WHERE id = $1 AND state = 'failed'
				RETURNING `+sendColumns, retry, now))
			return err
		}

		out, err = scanSend(tx.QueryRow(ctx, `
			INSERT INTO sends (id, sender_sub, from_address, state, idempotency_key, request_hash,
				recipients, attachments, size_bytes, created_at, last_attempt_at, updated_at)
			VALUES ($1, $2, $3, 'sending', $4, $5, $6, $7, $8, $9, $9, $9)
			RETURNING `+sendColumns,
			uuid.New(), sub, p.From, key, p.Hash, p.Recipients, len(p.Files), p.Size, now))
		return err
	})
	if err == nil && reused {
		err = ErrKeyReused
	}
	return out, replayed, err
}

// mayRetry says the same request may try the failed send again now.
func (s Send) mayRetry(now time.Time) bool {
	return s.State == StateFailed && s.Retryable && s.Attempts < MaxAttempts && !now.Before(s.lastAttempt.Add(RetryGap))
}

// checkMinute refuses a request over the per-minute limit: every request
// taken in the last minute counts (send_requests), and the sender's older
// ones are deleted (only the sender's: under the sender's lock, no wait on
// anyone else's rows).
func checkMinute(ctx context.Context, tx pgx.Tx, sub string, limits Limits, now time.Time) error {
	if _, err := tx.Exec(ctx, `DELETE FROM send_requests WHERE sender_sub = $1 AND at <= $2`, sub, now.Add(-time.Minute)); err != nil {
		return err
	}
	var n int
	var oldest *time.Time
	if err := tx.QueryRow(ctx, `SELECT count(*), min(at) FROM send_requests WHERE sender_sub = $1 AND at > $2`,
		sub, now.Add(-time.Minute)).Scan(&n, &oldest); err != nil {
		return err
	}
	if n+1 <= limits.MessagesPerMinute {
		return nil
	}
	// The oldest of the minute leaves it first.
	return rateLimited("messages_per_minute", limits.MessagesPerMinute,
		fmt.Sprintf("Dakikada en çok %d ileti gönderebilirsin.", limits.MessagesPerMinute),
		oldest.Add(time.Minute).Sub(now))
}

// checkDay refuses a send that would go over the recipients of 24 hours,
// saying when it would fit. A send counts from its last attempt; a failed
// one (the one tried again included) not at all.
func checkDay(ctx context.Context, tx pgx.Tx, sub string, p Prepared, limits Limits, now time.Time) error {
	rows, err := tx.Query(ctx, `
		SELECT coalesce(last_attempt_at, created_at) AS at, recipients FROM sends
		WHERE sender_sub = $1 AND state <> 'failed' AND coalesce(last_attempt_at, created_at) > $2
		ORDER BY at`, sub, now.Add(-24*time.Hour))
	if err != nil {
		return err
	}
	type earlier struct {
		at         time.Time
		recipients int
	}
	var list []earlier
	day := 0
	for rows.Next() {
		var e earlier
		if err := rows.Scan(&e.at, &e.recipients); err != nil {
			rows.Close()
			return err
		}
		list = append(list, e)
		day += e.recipients
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if day+p.Recipients <= limits.RecipientsPerDay {
		return nil
	}
	// When enough of the day's recipients have left the 24 hours.
	wait := 24 * time.Hour
	left := day
	for _, e := range list {
		left -= e.recipients
		if left+p.Recipients <= limits.RecipientsPerDay {
			wait = e.at.Add(24 * time.Hour).Sub(now)
			break
		}
	}
	return rateLimited("recipients_per_day", limits.RecipientsPerDay,
		fmt.Sprintf("24 saatte en çok %d alıcıya gönderebilirsin.", limits.RecipientsPerDay), wait)
}

func rateLimited(limit string, max int, message string, wait time.Duration) error {
	seconds := int(math.Ceil(wait.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	e := ErrRateLimited.WithParams(map[string]any{"limit": limit, "max": max, "retry_after": seconds})
	e.Message = message
	return e.WithRetryAfter(seconds)
}

// StillActive says address is still the active address of the send id's
// sender: checked again just before the send, as the draft can take a
// while (a large upload) and the address may be released meanwhile.
func (s *Store) StillActive(ctx context.Context, id uuid.UUID, address string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM sends s JOIN addresses a ON a.owner_sub = s.sender_sub
			WHERE s.id = $1 AND a.address = $2 AND a.state = 'active')`, id, address).Scan(&ok)
	return ok, err
}

// SetDraft records the draft Graph made for the send.
func (s *Store) SetDraft(ctx context.Context, id uuid.UUID, draftID string, now time.Time) error {
	_, err := s.db.Exec(ctx, `UPDATE sends SET draft_id = $2, updated_at = $3 WHERE id = $1`, id, draftID, now)
	return err
}

// Finish records how the send ended: sent, unknown or failed (with why,
// and whether the failure was passing: retryable). Only a send still
// sending changes: one the reader has checked already keeps what the
// reader found.
func (s *Store) Finish(ctx context.Context, id uuid.UUID, state, failure string, retryable bool, now time.Time) (Send, error) {
	var sentAt *time.Time
	if state == StateSent {
		sentAt = &now
	}
	var errText *string
	if failure != "" {
		errText = &failure
	}
	_, err := s.db.Exec(ctx, `
		UPDATE sends SET state = $2, error = $3, sent_at = coalesce(sent_at, $4), updated_at = $5, retryable = $6
		WHERE id = $1 AND state = 'sending'`, id, state, errText, sentAt, now, retryable && state == StateFailed)
	if err != nil {
		return Send{}, err
	}
	return scanSend(s.db.QueryRow(ctx, `SELECT `+sendColumns+` FROM sends WHERE id = $1`, id))
}

// Get is sub's send id; ErrNotFound when it is not theirs.
func (s *Store) Get(ctx context.Context, sub string, id uuid.UUID) (Send, error) {
	out, err := scanSend(s.db.QueryRow(ctx, `SELECT `+sendColumns+` FROM sends WHERE id = $1 AND sender_sub = $2`, id, sub))
	if errors.Is(err, pgx.ErrNoRows) {
		return Send{}, ErrNotFound
	}
	return out, err
}

// List is a page of sub's sends, newest first; states keeps the ones in
// those states (none: all).
func (s *Store) List(ctx context.Context, sub string, states []string, page, size int) (SendPage, error) {
	out := SendPage{Items: []Send{}, Page: page, PageSize: size}
	rows, err := s.db.Query(ctx, `
		SELECT `+sendColumns+` FROM sends
		WHERE sender_sub = $1 AND (coalesce(cardinality($2::text[]), 0) = 0 OR state = ANY($2))
		ORDER BY created_at DESC, id
		LIMIT $3 OFFSET $4`, sub, states, size+1, (page-1)*size)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		item, err := scanSend(rows)
		if err != nil {
			return out, err
		}
		out.Items = append(out.Items, item)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if len(out.Items) > size {
		out.Items, out.HasMore = out.Items[:size], true
	}
	return out, nil
}
