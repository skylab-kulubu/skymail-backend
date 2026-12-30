package reader

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
)

// Store is the reader's index in PostgreSQL.
type Store struct {
	db *pgxpool.Pool
}

// NewStore keeps the index in db.
func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// Item is a message of the mailbox as the index keeps it.
type Item struct {
	GraphID           string
	InternetMessageID string
	Direction         string
	ReceivedAt        time.Time
	Subject           string
	// Lower-case addresses; FromName the sender's display name.
	From, FromName, Sender string
	To, Cc, Bcc            []graph.EmailAddress
	Preview, BodyText      string
	BodyFailure            string // why BodyText is missing: Graph kept refusing it (FailureClass)
	HasAttachments         bool
	Importance             string
	Junk                   bool
	SCL                    *int
	P2Bcc                  bool
	SendID                 *uuid.UUID
	InReplyTo              string
	References             []string
}

func (it Item) facts() Facts {
	return Facts{
		Direction: it.Direction, ReceivedAt: it.ReceivedAt, From: it.From,
		To: addressesOf(it.To), Cc: addressesOf(it.Cc), P2Bcc: it.P2Bcc,
	}
}

func addressesOf(list []graph.EmailAddress) []string {
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, a.Address)
	}
	return out
}

// Indexed is what became of an item: its row, whether it is a second copy of
// a message already indexed (seen by nobody), its classification, and, for
// the sent copy of SkyMail's own send, how its from compared.
type Indexed struct {
	MessageID int64
	Duplicate bool
	Result    Result
	// SendCheck is SendConfirmed or SendFromMismatch when the item is the
	// sent copy of a send SkyMail recorded and had not checked yet; "" for
	// any other.
	SendCheck string
}

// The check of SkyMail's own send against its sent copy (SPEC §7.1: sending
// as an alias is not documented in Graph, so every send is checked; the
// states of sends).
const (
	SendConfirmed    = "confirmed"
	SendFromMismatch = "from_mismatch"
)

// State is where the reader is in a mailbox.
type State struct {
	// OpenedAt is on's opening (its first poll); nil before it and in a
	// dry run.
	OpenedAt         *time.Time
	Watermark        *time.Time
	LastReconciledAt *time.Time
}

// State reads the reader's place for mailbox in mode; a zero State before
// its first poll.
func (s *Store) State(ctx context.Context, mailbox string, mode Mode) (State, error) {
	var st State
	err := s.db.QueryRow(ctx, `SELECT opened_at, watermark, last_reconciled_at FROM reader_state WHERE mailbox = $1 AND mode = $2`,
		mailbox, string(mode)).Scan(&st.OpenedAt, &st.Watermark, &st.LastReconciledAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return State{}, nil
	}
	return st, err
}

// Open records t as the moment on was opened for mailbox, unless it was
// opened before, and answers the opening: on reads nothing received before
// it. A restart does not move it; a dry run never opens.
func (s *Store) Open(ctx context.Context, mailbox string, t time.Time) (time.Time, error) {
	var opened time.Time
	err := s.db.QueryRow(ctx, `
		INSERT INTO reader_state (mailbox, mode, opened_at) VALUES ($1, 'on', $2)
		ON CONFLICT (mailbox, mode) DO UPDATE SET opened_at = coalesce(reader_state.opened_at, EXCLUDED.opened_at)
		RETURNING opened_at`, mailbox, t).Scan(&opened)
	return opened.UTC(), err
}

// Advance moves the watermark to t, never back.
func (s *Store) Advance(ctx context.Context, mailbox string, mode Mode, t time.Time) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO reader_state (mailbox, mode, watermark) VALUES ($1, $2, $3)
		ON CONFLICT (mailbox, mode) DO UPDATE SET watermark = greatest(reader_state.watermark, EXCLUDED.watermark)`,
		mailbox, string(mode), t)
	return err
}

// RecordPoll records a poll at t: failure is "" when it succeeded, otherwise
// its class (never an address or a subject).
func (s *Store) RecordPoll(ctx context.Context, mailbox string, mode Mode, t time.Time, failure string) error {
	var errText *string
	if failure != "" {
		errText = &failure
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO reader_state (mailbox, mode, last_poll_at, last_success_at, last_error)
		VALUES ($1, $2, $3::timestamptz, CASE WHEN $4::text IS NULL THEN $3::timestamptz END, $4::text)
		ON CONFLICT (mailbox, mode) DO UPDATE SET last_poll_at = $3::timestamptz,
			last_success_at = CASE WHEN $4::text IS NULL THEN $3::timestamptz ELSE reader_state.last_success_at END,
			last_error = $4::text`,
		mailbox, string(mode), t, errText)
	return err
}

// RecordReconciled records the nightly pass at t.
func (s *Store) RecordReconciled(ctx context.Context, mailbox string, mode Mode, t time.Time) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO reader_state (mailbox, mode, last_reconciled_at) VALUES ($1, $2, $3)
		ON CONFLICT (mailbox, mode) DO UPDATE SET last_reconciled_at = $3`,
		mailbox, string(mode), t)
	return err
}

// Known is an item already indexed.
type Known struct {
	ID   int64
	Junk bool
}

// Known are the items of graphIDs already indexed, by Graph id.
func (s *Store) Known(ctx context.Context, graphIDs []string) (map[string]Known, error) {
	rows, err := s.db.Query(ctx, `SELECT graph_id, id, junk FROM messages WHERE graph_id = ANY($1)`, graphIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Known{}
	for rows.Next() {
		var id string
		var k Known
		if err := rows.Scan(&id, &k.ID, &k.Junk); err != nil {
			return nil, err
		}
		out[id] = k
	}
	return out, rows.Err()
}

// Readable is the Graph ids of the last n messages indexed with their body.
func (s *Store) Readable(ctx context.Context, n int) ([]string, error) {
	rows, err := s.db.Query(ctx, `SELECT graph_id FROM messages WHERE body_failure IS NULL ORDER BY id DESC LIMIT $1`, n)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// SetJunk changes whether an indexed message is junk (it was moved into or
// out of the Junk Email folder).
func (s *Store) SetJunk(ctx context.Context, id int64, junk bool) error {
	_, err := s.db.Exec(ctx, `UPDATE messages SET junk = $2 WHERE id = $1`, id, junk)
	return err
}

// Index adds it to the index: a second copy of a message it has (the same
// internetMessageId, direction and sender) is kept unseen; otherwise it is
// classified, joins its conversation and gets its access rows, all in one
// transaction. An item indexed before is left as it is.
func (s *Store) Index(ctx context.Context, mailbox string, it Item) (Indexed, error) {
	var out Indexed
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var err error
		out, err = s.index(ctx, tx, mailbox, it, true)
		return err
	})
	return out, err
}

// Classify is what Index would do with it, writing nothing (dry-run).
func (s *Store) Classify(ctx context.Context, mailbox string, it Item) (Indexed, error) {
	var out Indexed
	err := pgx.BeginTxFunc(ctx, s.db, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		out, err = s.index(ctx, tx, mailbox, it, false)
		return err
	})
	return out, err
}

func (s *Store) index(ctx context.Context, tx pgx.Tx, mailbox string, it Item, write bool) (Indexed, error) {
	var out Indexed
	if it.InternetMessageID != "" {
		var original, thread int64
		err := tx.QueryRow(ctx, `
			SELECT id, thread_id FROM messages
			WHERE internet_message_id = $1 AND direction = $2 AND from_address IS NOT DISTINCT FROM $3
				AND duplicate_of IS NULL AND graph_id <> $4
			ORDER BY id LIMIT 1`, it.InternetMessageID, it.Direction, nullable(it.From), it.GraphID).Scan(&original, &thread)
		switch {
		case err == nil:
			out.Duplicate = true
			out.Result = Result{Class: "none"}
			if write {
				out.MessageID, err = insertMessage(ctx, tx, it, thread, &original, out.Result)
			}
			return out, err
		case !errors.Is(err, pgx.ErrNoRows):
			return out, err
		}
	}

	var l Lookups
	// Only a sent item is SkyMail's send: a received one never opens a
	// sender's view by the UUID it carries.
	if it.SendID != nil && it.Direction == DirectionSent {
		var send Send
		err := tx.QueryRow(ctx, `SELECT sender_sub, from_address FROM sends WHERE id = $1`, *it.SendID).Scan(&send.SenderSub, &send.From)
		switch {
		case err == nil:
			send.From = strings.ToLower(send.From)
			l.Send = &send
		case !errors.Is(err, pgx.ErrNoRows):
			return out, err
		}
	}
	var err error
	if it.Direction == DirectionReceived && it.InternetMessageID != "" {
		if l.SentBcc, err = sentBcc(ctx, tx, it.InternetMessageID); err != nil {
			return out, err
		}
	}
	club := clubAddresses(mailbox, it, l.SentBcc)
	if l.Periods, err = addresses.PeriodsOf(ctx, tx, club); err != nil {
		return out, err
	}

	// The conversation: the message's own other copy (a send to a club
	// address comes back), then what it replies to, the nearest first.
	parentIDs := replyIDs(it)
	threadIDs := parentIDs
	if it.InternetMessageID != "" {
		threadIDs = append([]string{it.InternetMessageID}, parentIDs...)
	}
	threads, err := knownThreads(ctx, tx, threadIDs)
	if err != nil {
		return out, err
	}
	var thread int64
	for _, id := range threadIDs {
		if t, ok := threads[id]; ok {
			thread = t
			break
		}
	}
	var parentID string
	for _, id := range parentIDs {
		if _, ok := threads[id]; !ok {
			continue
		}
		parentID = id
		views, err := viewsOf(ctx, tx, id)
		if err != nil {
			return out, err
		}
		l.Parent = &Parent{Views: views}
		var subs []string
		for _, v := range views {
			if sub, ok := strings.CutPrefix(v, "person:"); ok {
				subs = append(subs, sub)
			}
		}
		if l.OwnerPeriods, err = addresses.PeriodsOfOwners(ctx, tx, subs); err != nil {
			return out, err
		}
		break
	}

	out.Result = Classify(mailbox, it.facts(), l)
	if !write {
		return out, nil
	}
	if thread == 0 {
		if err := tx.QueryRow(ctx, `INSERT INTO threads (last_message_at) VALUES ($1) RETURNING id`, it.ReceivedAt).Scan(&thread); err != nil {
			return out, err
		}
	} else if _, err := tx.Exec(ctx, `UPDATE threads SET last_message_at = greatest(last_message_at, $2) WHERE id = $1`, thread, it.ReceivedAt); err != nil {
		return out, err
	}
	if out.MessageID, err = insertMessage(ctx, tx, it, thread, nil, out.Result); err != nil {
		return out, err
	}
	for _, a := range out.Result.Access {
		if _, err := tx.Exec(ctx, `INSERT INTO access (message_id, view, via) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
			out.MessageID, a.View, a.Via); err != nil {
			return out, err
		}
	}
	// A reply to an assigned message takes its assignments over (ticket
	// 18, as Front's and Help Scout's): the conversation stays in Assigned,
	// and the assignees see the reply through it (via assigned), so taking
	// the assignment back takes the reply too. Classification gave no view
	// for an assignment (viewsOf). Only a reply the team sees: a side
	// conversation of a person's own (from their address without info@, or
	// to them alone) never flows to whoever the team gave the message to.
	// A leaver's mail given to a successor also when the reply came to an
	// address of the leaver's.
	if parentID != "" {
		teamSees := false
		for _, a := range out.Result.Access {
			teamSees = teamSees || a.View == TeamView
		}
		f := it.facts()
		var recipients []string
		for _, a := range slices.Concat(f.To, f.Cc) {
			recipients = append(recipients, ClubAddress(mailbox, a))
		}
		if err := inheritAssignments(ctx, tx, out.MessageID, parentID, teamSees, recipients); err != nil {
			return out, err
		}
	}
	// SkyMail's own send: its sent copy went from the address asked for,
	// or it is the alarm. The first sent copy decides; the send's state
	// says it from now on (a send Graph gave no clear answer to, or one cut
	// off, is settled here too).
	if l.Send != nil {
		check := SendConfirmed
		if it.From != l.Send.From {
			check = SendFromMismatch
		}
		tag, err := tx.Exec(ctx, `
			UPDATE sends SET state = $2, checked_at = now(), message_id = $3, updated_at = now()
			WHERE id = $1 AND checked_at IS NULL`, *it.SendID, check, out.MessageID)
		if err != nil {
			return out, err
		}
		if tag.RowsAffected() == 1 {
			out.SendCheck = check
		}
	}
	return out, nil
}

// AuditAssigned is the audit log's line of an assignment (mail's too): one
// SkyMail makes itself has no actor and says inherited.
const AuditAssigned = "mail.assigned"

// LiveAssignment is an assignment (g) that counts: the stretch of its
// address it was given in is still open (mail's assignments; ticket 18).
const LiveAssignment = `EXISTS (SELECT 1 FROM address_periods ap WHERE ap.id = g.period_id AND ap.active_until IS NULL)`

// AccessOpens is an access row (a) that opens its view: any but an
// assignment's, and an assignment's while the assignment counts.
const AccessOpens = `(a.via <> 'assigned' OR EXISTS (SELECT 1 FROM assignments g
	WHERE g.message_id = a.message_id AND a.view = 'person:' || g.assignee_sub AND ` + LiveAssignment + `))`

// inheritAssignments gives the new message id to whoever the message it
// replies to (parent, its internetMessageId) is given to, with each
// assignment that counts: the same address, stretch, reassignment and
// origin (the message given, whose unassign takes it back), marked
// inherited, and the access through it (via assigned) unless they see it
// already. Only when the team sees the new message (teamSees); a leaver's
// mail given to a successor also when one of the leaver's addresses that
// is nobody's now (not pending or active, the leaver's own included) is
// among its recipients (lower-case, ClubAddress). Each is written to the
// audit log. The parent's assignment rows are locked first (FOR KEY SHARE):
// an unassign at the same time waits, then sees the inherited rows, or
// went first and there is nothing to inherit.
func inheritAssignments(ctx context.Context, tx pgx.Tx, id int64, parent string, teamSees bool, recipients []string) error {
	if _, err := tx.Exec(ctx, `
		SELECT 1 FROM assignments g JOIN messages m ON m.id = g.message_id
		WHERE m.internet_message_id = $1 AND m.duplicate_of IS NULL
		FOR KEY SHARE OF g`, parent); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `
		WITH taken AS (
			INSERT INTO assignments (message_id, assignee_sub, address, assigned_by, assigned_at, period_id, inherited,
				reassignment_id, origin_message_id)
			SELECT DISTINCT ON (g.assignee_sub) $1::bigint, g.assignee_sub, g.address, NULL, g.assigned_at, g.period_id, true,
				g.reassignment_id, coalesce(g.origin_message_id, g.message_id)
			FROM assignments g
			JOIN messages m ON m.id = g.message_id
			WHERE m.internet_message_id = $2 AND m.id <> $1 AND m.duplicate_of IS NULL AND `+LiveAssignment+`
				AND ($3 OR (g.reassignment_id IS NOT NULL AND EXISTS (
					SELECT 1 FROM reassignments r JOIN address_periods lp ON lp.owner_sub = r.from_sub
					WHERE r.id = g.reassignment_id AND lp.address = ANY($4::text[])
						AND NOT EXISTS (SELECT 1 FROM addresses ad
							WHERE ad.address = lp.address AND ad.state IN ('pending', 'active')))))
			ORDER BY g.assignee_sub, g.assigned_at DESC
			ON CONFLICT (message_id, assignee_sub) DO NOTHING
			RETURNING assignee_sub),
		seen AS (
			INSERT INTO access (message_id, view, via)
			SELECT $1, 'person:' || assignee_sub, 'assigned' FROM taken
			ON CONFLICT (message_id, view) DO NOTHING)
		SELECT assignee_sub FROM taken ORDER BY assignee_sub`, id, parent, teamSees, recipients)
	if err != nil {
		return err
	}
	subs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, sub := range subs {
		if err := audit.Write(ctx, tx, audit.Entry{Actor: audit.System, Action: AuditAssigned,
			Target: "message:" + strconv.FormatInt(id, 10), Details: map[string]any{"assignee_sub": sub, "inherited": true}}); err != nil {
			return err
		}
	}
	return nil
}

// sentBcc are the Bcc addresses of the indexed sent copies of a message.
func sentBcc(ctx context.Context, tx pgx.Tx, internetMessageID string) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT lower(b->>'address') FROM messages m, jsonb_array_elements(m.bcc_recipients) b
		WHERE m.internet_message_id = $1 AND m.direction = 'sent' AND m.duplicate_of IS NULL
		ORDER BY 1`, internetMessageID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// clubAddresses are the addresses of From, To, Cc and extra on the
// mailbox's domain, as classification compares them (ClubAddress), the
// mailbox itself left out.
func clubAddresses(mailbox string, it Item, extra []string) []string {
	_, domain, _ := strings.Cut(mailbox, "@")
	var out []string
	for _, a := range slices.Concat([]string{it.From}, addressesOf(it.To), addressesOf(it.Cc), extra) {
		a = ClubAddress(mailbox, a)
		if a != mailbox && strings.HasSuffix(a, "@"+domain) && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// replyIDs are the messages it answers, nearest first: In-Reply-To, then
// References from the last.
func replyIDs(it Item) []string {
	var out []string
	if it.InReplyTo != "" {
		out = append(out, it.InReplyTo)
	}
	for i := len(it.References) - 1; i >= 0; i-- {
		if id := it.References[i]; !slices.Contains(out, id) && id != it.InternetMessageID {
			out = append(out, id)
		}
	}
	return slices.DeleteFunc(out, func(id string) bool { return id == it.InternetMessageID })
}

// knownThreads are the conversations of the indexed messages among ids, by
// internetMessageId (the first indexed copy's).
func knownThreads(ctx context.Context, tx pgx.Tx, ids []string) (map[string]int64, error) {
	out := map[string]int64{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT ON (internet_message_id) internet_message_id, thread_id FROM messages
		WHERE internet_message_id = ANY($1) AND duplicate_of IS NULL
		ORDER BY internet_message_id, id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var thread int64
		if err := rows.Scan(&id, &thread); err != nil {
			return nil, err
		}
		out[id] = thread
	}
	return out, rows.Err()
}

// viewsOf are the views that see a message (every indexed copy of it) for
// a reason of their own: a person who sees it only because it was given to
// them (via assigned) is not one. A reply reaches them only through the
// assignment, while it counts (inheritAssignments), so taking it back takes
// the conversation back.
func viewsOf(ctx context.Context, tx pgx.Tx, internetMessageID string) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT a.view FROM access a JOIN messages m ON m.id = a.message_id
		WHERE m.internet_message_id = $1 AND m.duplicate_of IS NULL
		GROUP BY a.view
		HAVING bool_or(a.view = 'team' OR a.via <> 'assigned')
		ORDER BY a.view`, internetMessageID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func recipientsJSON(list []graph.EmailAddress) ([]byte, error) {
	if list == nil {
		list = []graph.EmailAddress{}
	}
	return json.Marshal(list)
}

func insertMessage(ctx context.Context, tx pgx.Tx, it Item, thread int64, duplicateOf *int64, r Result) (int64, error) {
	to, err := recipientsJSON(it.To)
	if err != nil {
		return 0, err
	}
	cc, err := recipientsJSON(it.Cc)
	if err != nil {
		return 0, err
	}
	var bccList []graph.EmailAddress
	if it.Direction == DirectionSent {
		bccList = it.Bcc
	}
	bcc, err := recipientsJSON(bccList)
	if err != nil {
		return 0, err
	}
	refs := it.References
	if refs == nil {
		refs = []string{}
	}
	var hint *string
	if r.Hint != "" {
		hint = &r.Hint
	}
	var id int64
	err = tx.QueryRow(ctx, `
		INSERT INTO messages (graph_id, internet_message_id, duplicate_of, direction, thread_id, received_at,
			subject, from_address, from_name, sender_address, to_recipients, cc_recipients, bcc_recipients,
			preview, body_text, has_attachments, importance, junk, scl, hint, class, send_id, in_reply_to, reference_ids, body_failure)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25)
		RETURNING id`,
		it.GraphID, nullable(it.InternetMessageID), duplicateOf, it.Direction, thread, it.ReceivedAt,
		it.Subject, nullable(it.From), nullable(it.FromName), nullable(it.Sender), to, cc, bcc,
		it.Preview, it.BodyText, it.HasAttachments, it.Importance, it.Junk, it.SCL, hint, r.Class, it.SendID,
		nullable(it.InReplyTo), refs, nullable(it.BodyFailure)).Scan(&id)
	return id, err
}
