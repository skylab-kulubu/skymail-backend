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
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
)

// AuditTeamSent is the audit log's action of a send as info@ (SPEC §8):
// target send:<id>, details its kind and the message it answers.
const AuditTeamSent = "mail.team_sent"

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
	// ErrRateLimited is a limit of the person's reached; its params name
	// the limit, its Retry-After when the send fits again.
	ErrRateLimited = apperrors.New("mail.rate_limited", "Gönderim sınırına ulaştın.", fiber.StatusTooManyRequests)
	// ErrMailboxRateLimited is a limit of the mailbox's reached, everyone's
	// sends together (ticket 40); its params name the limit, its
	// Retry-After when the send fits again.
	ErrMailboxRateLimited = apperrors.New("mail.mailbox_rate_limited", "Kulüp kutusunun gönderim sınırı doldu.", fiber.StatusTooManyRequests)
	// ErrConcurrent is a send while another of the same person's is still
	// being sent: one at a time (ticket 40).
	ErrConcurrent = concurrent(concurrentWait)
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

// concurrentWait is the Retry-After of a send refused while this task
// serves another of the person's: a guess (a large upload takes longer).
// One refused for a record only (sending, served by no request here: cut
// off, or another task's) waits until that record would be cut off
// (staleAfter after its last attempt).
const concurrentWait = 5 * time.Second

// concurrent is ErrConcurrent with Retry-After wait.
func concurrent(wait time.Duration) error {
	return rateLimited("concurrent_sends", 1, "Önceki iletin hâlâ gönderiliyor; o gidince yenisini gönder.", wait)
}

// The windows of the limits.
const (
	minuteWindow = time.Minute
	uploadWindow = 5 * time.Minute
	dayWindow    = 24 * time.Hour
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

// Usage is how much of the mailbox's limits is used (MailboxLimits), in
// their windows.
type Usage struct {
	MessagesPerMinute        int
	RecipientsPerDay         int
	ExternalRecipientsPerDay int
	BytesPerFiveMinutes      int64
}

// Reservation is what Reserve answers.
type Reservation struct {
	Send Send
	// Replayed: an earlier send of the key answers; nothing is to be sent.
	Replayed bool
	// Mailbox is the mailbox's use with this send (none when replayed).
	Mailbox Usage
}

// Reserve records p as sub's send under key, as sending, before Graph is
// asked; one transaction under the mailbox's lock, so every two requests
// (of one person or two) are counted one after the other:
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
//   - one send at a time: another of the sender's still sending is
//     ErrConcurrent, with Retry-After until it would be cut off (nothing
//     is counted: the transaction is rolled back);
//   - from must still be sub's active address (mail.ErrNoActiveAddress,
//     ErrFromNotAllowed), unless it is info@ itself (the team's mailbox:
//     the send is written to the audit log, AuditTeamSent);
//   - recipients in the last 24 hours (a failed send reached nobody and
//     does not count), and bytes in the last 5 minutes (a failed try
//     counts: it was uploaded): ErrRateLimited with when it fits;
//   - the mailbox's limits, everyone's sends together: messages Graph was
//     asked to take in the last minute, bytes in the last 5 minutes,
//     recipients and external recipients in the last 24 hours
//     (ErrMailboxRateLimited with when it fits).
//
// Bytes are the send's Outgoing (what goes to Graph), not its Size.
func (s *Store) Reserve(ctx context.Context, sub, key string, p Prepared, limits Limits, now time.Time) (Reservation, error) {
	var out Reservation
	reused := false
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// The mailbox's limits are everyone's: one lock for every sender.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('skymail send mailbox', 0))`); err != nil {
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
			out.Send, out.Replayed = earlier, true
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
				out.Send, out.Replayed = earlier, true
				return nil
			}
			retry = earlier.ID
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}

		// One at a time: a person's uploads (and the Graph copies of them
		// here) are one message's (ticket 40). The one being retried is
		// failed, not sending. This task serves none of the sender's (the
		// handler holds a second one first): the record may be cut off, so
		// it fits again when the record would be (no sooner, when it is
		// another task's that is still sending).
		var busySince *time.Time
		if err := tx.QueryRow(ctx, `SELECT max(coalesce(last_attempt_at, created_at)) FROM sends WHERE sender_sub = $1 AND state = 'sending'`, sub).Scan(&busySince); err != nil {
			return err
		}
		if busySince != nil {
			return concurrent(busySince.Add(staleAfter).Sub(now))
		}

		// As info@ (the team's mailbox, ticket 18) no address is the
		// sender's: the route asked for skymail:manage.
		if !p.asMailbox {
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
		}

		if err := checkDay(ctx, tx, sub, p, limits, now); err != nil {
			return err
		}
		if out.Mailbox, err = checkUploadsAndMailbox(ctx, tx, sub, p, limits, now); err != nil {
			return err
		}

		if retry != uuid.Nil {
			// The same record and UUID: a draft of the failed try left
			// behind is never sent, and the reader reads no draft.
			out.Send, err = scanSend(tx.QueryRow(ctx, `
				UPDATE sends SET state = 'sending', error = NULL, retryable = false, draft_id = NULL, sent_at = NULL,
					attempts = attempts + 1, last_attempt_at = $2, updated_at = $2
				WHERE id = $1 AND state = 'failed'
				RETURNING `+sendColumns, retry, now))
		} else {
			out.Send, err = scanSend(tx.QueryRow(ctx, `
				INSERT INTO sends (id, sender_sub, from_address, state, idempotency_key, request_hash,
					recipients, external_recipients, attachments, size_bytes, created_at, last_attempt_at, updated_at)
				VALUES ($1, $2, $3, 'sending', $4, $5, $6, $7, $8, $9, $10, $10, $10)
				RETURNING `+sendColumns,
				uuid.New(), sub, p.From, key, p.Hash, p.Recipients, p.External, len(p.Files)+p.carried, p.Size, now))
		}
		if err != nil {
			return err
		}
		if p.asMailbox && retry == uuid.Nil {
			// Every send as info@ is in the audit log (SPEC §8): who, when,
			// which send, what kind, which message it answers and which
			// team's draft it was (ticket 41). No content, no recipient.
			details := map[string]any{"kind": p.teamKind}
			if p.teamMessage > 0 {
				details["message_id"] = p.teamMessage
			}
			if p.teamDraft > 0 {
				details["draft_id"] = p.teamDraft
			}
			if err := audit.Write(ctx, tx, audit.Entry{Actor: sub, Action: AuditTeamSent,
				Target: "send:" + out.Send.ID.String(), Details: details}); err != nil {
				return err
			}
		}
		// Graph is asked: the mailbox's minute and the uploads count it, as
		// it goes; what its draft uploaded when it was saved was counted then.
		_, err = tx.Exec(ctx, `INSERT INTO send_attempts (sender_sub, at, bytes) VALUES ($1, $2, $3)`, sub, now, max(p.Outgoing-p.uploaded, 0))
		return err
	})
	if err == nil && reused {
		err = ErrKeyReused
	}
	return out, err
}

// mayRetry says the same request may try the failed send again now.
func (s Send) mayRetry(now time.Time) bool {
	return s.State == StateFailed && s.Retryable && s.Attempts < MaxAttempts && !now.Before(s.lastAttempt.Add(RetryGap))
}

// checkMinute refuses a request over the per-minute limit: every request
// taken in the last minute counts (send_requests), and the sender's older
// ones are deleted.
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
	day, err := uses(ctx, tx, `
		SELECT coalesce(last_attempt_at, created_at) AS at, recipients FROM sends
		WHERE sender_sub = $1 AND state <> 'failed' AND coalesce(last_attempt_at, created_at) > $2
		ORDER BY at`, sub, now.Add(-dayWindow))
	if err != nil {
		return err
	}
	if wait, ok := fit(day, int64(p.Recipients), int64(limits.RecipientsPerDay), dayWindow, now); !ok {
		return rateLimited("recipients_per_day", limits.RecipientsPerDay,
			fmt.Sprintf("24 saatte en çok %d alıcıya gönderebilirsin.", limits.RecipientsPerDay), wait)
	}
	return nil
}

// checkUploadsAndMailbox refuses a send over the person's bytes of 5
// minutes (ErrRateLimited) or over one of the mailbox's limits, everyone's
// sends together (ErrMailboxRateLimited): the messages Graph was asked to
// take in the last minute, the bytes of 5 minutes (as they go: Outgoing),
// the recipients and the external recipients of 24 hours (a failed send
// reached nobody: not counted). Each says when it would fit. It answers the
// mailbox's use with the send; the tries older than 5 minutes are deleted
// (under the mailbox's lock). What a send uploads is what goes to Graph but
// what its draft uploaded when it was saved (p.uploaded, counted then).
func checkUploadsAndMailbox(ctx context.Context, tx pgx.Tx, sub string, p Prepared, limits Limits, now time.Time) (Usage, error) {
	mine, all, minute, err := uploadWindowOf(ctx, tx, sub, now)
	if err != nil {
		return Usage{}, err
	}
	upload := max(p.Outgoing-p.uploaded, 0)
	if err := checkBytes(mine, all, upload, limits, now); err != nil {
		return Usage{}, err
	}
	box := limits.Mailbox
	if wait, ok := fit(minute, 1, int64(box.MessagesPerMinute), minuteWindow, now); !ok {
		return Usage{}, mailboxLimited(LimitMessagesPerMinute, box.MessagesPerMinute,
			fmt.Sprintf("Kulüp kutusunun gönderim sınırı doldu: kutudan dakikada en çok %d ileti gidebilir.", box.MessagesPerMinute), wait)
	}
	day, external, err := recipientsOfDay(ctx, tx, now)
	if err != nil {
		return Usage{}, err
	}
	if wait, ok := fit(day, int64(p.Recipients), int64(box.RecipientsPerDay), dayWindow, now); !ok {
		return Usage{}, mailboxLimited(LimitRecipientsPerDay, box.RecipientsPerDay,
			fmt.Sprintf("Kulüp kutusunun gönderim sınırı doldu: kutudan 24 saatte en çok %d alıcıya gönderilebilir.", box.RecipientsPerDay), wait)
	}
	if wait, ok := fit(external, int64(p.External), int64(box.ExternalRecipientsPerDay), dayWindow, now); !ok {
		return Usage{}, mailboxLimited(LimitExternalRecipientsPerDay, box.ExternalRecipientsPerDay,
			fmt.Sprintf("Kulüp kutusunun gönderim sınırı doldu: kutudan 24 saatte en çok %d dış alıcıya gönderilebilir.", box.ExternalRecipientsPerDay), wait)
	}
	return Usage{
		MessagesPerMinute:        len(minute) + 1,
		RecipientsPerDay:         int(total(day)) + p.Recipients,
		ExternalRecipientsPerDay: int(total(external)) + p.External,
		BytesPerFiveMinutes:      total(all) + upload,
	}, nil
}

// uploadWindowOf reads the tries of the last 5 minutes, oldest first, the
// older ones deleted (under the mailbox's lock): sub's (mine), everyone's
// (all), and the sends of the last minute (minute; a draft's upload is not
// a message).
func uploadWindowOf(ctx context.Context, tx pgx.Tx, sub string, now time.Time) (mine, all, minute []use, err error) {
	if _, err := tx.Exec(ctx, `DELETE FROM send_attempts WHERE at <= $1`, now.Add(-uploadWindow)); err != nil {
		return nil, nil, nil, err
	}
	rows, err := tx.Query(ctx, `SELECT sender_sub, at, bytes, message FROM send_attempts WHERE at > $1 ORDER BY at`, now.Add(-uploadWindow))
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var sender string
		var message bool
		var u use
		if err := rows.Scan(&sender, &u.at, &u.n, &message); err != nil {
			return nil, nil, nil, err
		}
		all = append(all, u)
		if sender == sub {
			mine = append(mine, u)
		}
		if message && u.at.After(now.Add(-minuteWindow)) {
			minute = append(minute, use{at: u.at, n: 1})
		}
	}
	return mine, all, minute, rows.Err()
}

// checkBytes refuses n more bytes over the person's 5 minutes (mine) or the
// mailbox's (all).
func checkBytes(mine, all []use, n int64, limits Limits, now time.Time) error {
	if wait, ok := fit(mine, n, limits.BytesPerFiveMinutes, uploadWindow, now); !ok {
		mb := int(limits.BytesPerFiveMinutes >> 20)
		return rateLimited("bytes_per_5_minutes", mb, fmt.Sprintf("5 dakikada en çok %d MB gönderebilirsin.", mb), wait)
	}
	if wait, ok := fit(all, n, limits.Mailbox.BytesPerFiveMinutes, uploadWindow, now); !ok {
		mb := int(limits.Mailbox.BytesPerFiveMinutes >> 20)
		return mailboxLimited(LimitBytesPerFiveMinutes, mb,
			fmt.Sprintf("Kulüp kutusunun gönderim sınırı doldu: kutuya 5 dakikada en çok %d MB yüklenebilir.", mb), wait)
	}
	return nil
}

// ReserveUpload counts n bytes sub uploads to the mailbox besides a send (a
// draft's body as it is saved, its attachments as they are added) against
// the bytes of 5 minutes, theirs and the mailbox's (ticket 17), under the
// mailbox's lock: over either, ErrRateLimited or ErrMailboxRateLimited with
// when it fits. It is not a message: the mailbox's minute does not count
// it.
func (s *Store) ReserveUpload(ctx context.Context, sub string, n int64, limits Limits, now time.Time) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('skymail send mailbox', 0))`); err != nil {
			return err
		}
		mine, all, _, err := uploadWindowOf(ctx, tx, sub, now)
		if err != nil {
			return err
		}
		if err := checkBytes(mine, all, n, limits, now); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO send_attempts (sender_sub, at, bytes, message) VALUES ($1, $2, $3, false)`, sub, now, n)
		return err
	})
}

// recipientsOfDay reads everyone's sends of the last 24 hours that may have
// gone out (a failed one reached nobody), oldest first: their recipients,
// and their external recipients (only the sends that had any).
func recipientsOfDay(ctx context.Context, tx pgx.Tx, now time.Time) (all, external []use, err error) {
	rows, err := tx.Query(ctx, `
		SELECT coalesce(last_attempt_at, created_at) AS at, recipients, external_recipients FROM sends
		WHERE state <> 'failed' AND coalesce(last_attempt_at, created_at) > $1
		ORDER BY at`, now.Add(-dayWindow))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var at time.Time
		var n, ext int64
		if err := rows.Scan(&at, &n, &ext); err != nil {
			return nil, nil, err
		}
		all = append(all, use{at: at, n: n})
		if ext > 0 {
			external = append(external, use{at: at, n: ext})
		}
	}
	return all, external, rows.Err()
}

// MailboxUsage is how much of the mailbox's limits is used now, for the
// metrics.
func (s *Store) MailboxUsage(ctx context.Context, now time.Time) (Usage, error) {
	var u Usage
	err := s.db.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM send_attempts WHERE message AND at > $1),
			(SELECT coalesce(sum(bytes), 0) FROM send_attempts WHERE at > $2),
			coalesce(sum(recipients), 0), coalesce(sum(external_recipients), 0)
		FROM sends WHERE state <> 'failed' AND coalesce(last_attempt_at, created_at) > $3`,
		now.Add(-minuteWindow), now.Add(-uploadWindow), now.Add(-dayWindow)).
		Scan(&u.MessagesPerMinute, &u.BytesPerFiveMinutes, &u.RecipientsPerDay, &u.ExternalRecipientsPerDay)
	return u, err
}

// use is an amount taken at a time: a send's recipients, a try's bytes.
type use struct {
	at time.Time
	n  int64
}

// uses reads the rows (at, amount) of query, oldest first.
func uses(ctx context.Context, tx pgx.Tx, query string, args ...any) ([]use, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []use
	for rows.Next() {
		var u use
		if err := rows.Scan(&u.at, &u.n); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func total(list []use) int64 {
	var n int64
	for _, u := range list {
		n += u.n
	}
	return n
}

// fit says whether add more fits a window of window holding list (oldest
// first) under max; if not, how long until enough of it has left the
// window (a whole window when even an empty one would not hold it).
func fit(list []use, add, max int64, window time.Duration, now time.Time) (time.Duration, bool) {
	left := total(list)
	if left+add <= max {
		return 0, true
	}
	for _, u := range list {
		left -= u.n
		if left+add <= max {
			return u.at.Add(window).Sub(now), false
		}
	}
	return window, false
}

func rateLimited(limit string, max int, message string, wait time.Duration) error {
	return limited(ErrRateLimited, limit, max, message, wait)
}

func mailboxLimited(limit string, max int, message string, wait time.Duration) error {
	return limited(ErrMailboxRateLimited, limit, max, message, wait)
}

func limited(base *apperrors.AppError, limit string, max int, message string, wait time.Duration) *apperrors.AppError {
	seconds := int(math.Ceil(wait.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	e := base.WithParams(map[string]any{"limit": limit, "max": max, "retry_after": seconds})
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

// Sending is sub's send under key while it is still being sent (ok false:
// none, or it ended).
func (s *Store) Sending(ctx context.Context, sub, key string) (Send, bool, error) {
	out, err := scanSend(s.db.QueryRow(ctx, `SELECT `+sendColumns+` FROM sends WHERE sender_sub = $1 AND idempotency_key = $2`, sub, key))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Send{}, false, nil
	case err != nil:
		return Send{}, false, err
	}
	return out, out.State == StateSending, nil
}

// ByKey is sub's send under key; ErrNotFound when there is none.
func (s *Store) ByKey(ctx context.Context, sub, key string) (Send, error) {
	out, err := scanSend(s.db.QueryRow(ctx, `SELECT `+sendColumns+` FROM sends WHERE sender_sub = $1 AND idempotency_key = $2`, sub, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return Send{}, ErrNotFound
	}
	return out, err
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
