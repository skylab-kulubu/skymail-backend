package send

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/audit"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/mailhtml"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

// Drafts (SPEC §7.3, ticket 17). A draft lives in info@'s Drafts: Graph
// writes it from its from address (written out, D2), its attachments go
// straight onto it, its body is saved every few seconds as the person
// writes. Who owns it and what the list shows are in the drafts table (the
// reader reads no draft). A person's draft is theirs alone: anyone else's
// is one that does not exist. Sending one is a send as any other (the
// record, the limits, the Idempotency-Key, the from check before and
// after), the send UUID written on the draft first; a draft whose send
// failed stays a draft. Deleting one deletes it from info@ (a draft whose
// send may have gone out is the sent copy there: never deleted).
//
// The team's drafts, "info@ / Sahipsiz"'s (ticket 41, SPEC §7.3, §8), are
// every YK member's (TeamOwner): any of them saves, sends or deletes one,
// a save naming the revision it changes (two people's windows: 409); who
// changed one last is kept (updated_by). What a save uploads counts against
// the bytes of whoever saved it and the mailbox's. DK reads them, each list
// and opening in the audit log, without their Bcc.

// The kinds of a draft.
const (
	KindNew      = "new"
	KindReply    = "reply"
	KindReplyAll = "reply_all"
	KindForward  = "forward"
)

// draftKinds are a reply's or a forward's kind by Graph's way to answer.
var draftKinds = map[string]string{graph.Reply: KindReply, graph.ReplyAll: KindReplyAll, graph.Forward: KindForward}

// What goes below a draft's body when it is sent (ticket 24, the Gmail
// way): the draft keeps the person's text alone, and the original is quoted
// below it in info@ just before the send. QuoteNone is nothing: a draft
// made with quote false, a new message, or one whose body has its quote
// already (made before ticket 24, or whose failed send could not take the
// quote off again): it is sent as info@ has it, never quoted twice.
const (
	QuoteNone    = "none"
	QuoteReply   = "reply"
	QuoteForward = "forward"
)

// quoteKinds are the quote of a reply's or a forward's draft by Graph's way
// to answer.
var quoteKinds = map[string]string{graph.Reply: QuoteReply, graph.ReplyAll: QuoteReply, graph.Forward: QuoteForward}

// MaxDrafts bounds a person's drafts, and the team's: they live in info@'s
// Drafts.
const MaxDrafts = 200

// TeamOwner owns the team's drafts where a person's subject owns theirs
// (never a Keycloak subject: those are UUIDs).
const TeamOwner = "team"

// The audit log's actions of the team's drafts (ticket 41): DK listing them
// (target the view) and opening one (target draft:<id>), as DK's reading of
// mail is logged; a YK member deleting one (target draft:<id>). No content.
const (
	AuditDraftsListed     = "mail.drafts_listed"
	AuditDraftOpened      = "mail.draft_opened"
	AuditTeamDraftDeleted = "mail.team_draft_deleted"
)

// Errors of drafts.
var (
	ErrDraftNotFound = apperrors.New("mail.draft_not_found", "Taslak bulunamadı.", fiber.StatusNotFound)
	ErrDraftChanged  = apperrors.New("mail.draft_changed",
		"Taslak başka bir pencerede değişti; en son hâlini açıp yeniden dene.", fiber.StatusConflict)
	ErrTooManyDrafts = apperrors.New("mail.too_many_drafts",
		"En çok 200 taslak tutulabilir; eskilerden sil.", fiber.StatusConflict)
	ErrDraftFailed = apperrors.New("mail.draft_failed", "Taslak kaydedilemedi.", fiber.StatusBadGateway)
)

// Draft is a draft as its owner sees it in a list: what it says but its
// body.
type Draft struct {
	ID         int64       `json:"id" example:"12"`
	From       string      `json:"from" example:"kagan.kivanc@yildizskylab.com"`
	To         []Recipient `json:"to"`
	Cc         []Recipient `json:"cc"`
	Bcc        []Recipient `json:"bcc"`
	Subject    string      `json:"subject"`
	Importance string      `json:"importance" enums:"low,normal,high"`
	// Kind: new, or a reply, a reply to all or a forward of OriginalID.
	Kind       string `json:"kind" enums:"new,reply,reply_all,forward"`
	OriginalID *int64 `json:"original_id,omitempty" example:"42"`
	// Quote is what goes below the body when the draft is
	// sent: the message original_id quoted as a reply (reply, a reply to
	// all too) or as a forward, made safe on the server, as it is then; the
	// body is the person's text alone (show the original below it from GET
	// /v1/me/messages/{original_id}). none: nothing goes below it (a draft
	// made with quote false, a new message, or an older draft whose body
	// has its quote already, made before SkyMail kept the quote apart).
	Quote string `json:"quote" enums:"none,reply,forward"`
	// AttachmentCount and SizeBytes (the body and the attachments).
	AttachmentCount int   `json:"attachment_count"`
	SizeBytes       int64 `json:"size_bytes"`
	// Revision counts its saves: a save may name the one it changes.
	Revision  int       `json:"revision" example:"3"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// LastSendID is its latest send, one that failed (the draft stays):
	// GET /v1/me/sends/{id} says why.
	LastSendID *uuid.UUID `json:"last_send_id,omitempty"`
	// UpdatedBy (a team's draft): the Keycloak subject of the YK member who
	// changed it last (made it, saved it, put an attachment on it or took
	// one off).
	UpdatedBy string `json:"updated_by,omitempty" example:"11111111-1111-4111-8111-111111111111"`

	graphID string
	// owner is the person's subject, or TeamOwner.
	owner  string
	sent   bool
	sendID *uuid.UUID
	// bodyHash is the SHA-256 of the body last written to info@.
	bodyHash []byte
}

// bodyHash is a draft body's SHA-256: a save whose body is the same does
// not write it again.
func bodyHash(content string) []byte {
	sum := sha256.Sum256([]byte(content))
	return sum[:]
}

// GraphID is the draft's id in info@.
func (d Draft) GraphID() string { return d.graphID }

// DraftDetail is a draft with its attachments and, opened, its body.
type DraftDetail struct {
	Draft
	// Body is the draft's body as saved (made safe when it was).
	Body        *Body             `json:"body,omitempty"`
	Attachments []DraftAttachment `json:"attachments"`
}

// DraftAttachment is one of a draft's attachments.
type DraftAttachment struct {
	ID          string `json:"id"`
	Name        string `json:"name" example:"rapor.pdf"`
	ContentType string `json:"content_type" example:"application/pdf"`
	Size        int64  `json:"size" example:"48213"`
}

// DraftPage is a page of a person's drafts, the latest saved first.
type DraftPage struct {
	Items    []Draft `json:"items"`
	Page     int     `json:"page"`
	PageSize int     `json:"page_size"`
	HasMore  bool    `json:"has_more"`
}

// DraftRequest is what a draft says: the JSON of POST /v1/me/drafts (a new
// one) and of PATCH /v1/me/drafts/{id} (a save, every few seconds as the
// person writes). A field left out keeps what the draft says (a new one:
// nothing, or a reply's or a forward's defaults); an empty list is a list.
// Nothing else is taken.
type DraftRequest struct {
	// From is the caller's own active club address (the default).
	From    *string      `json:"from,omitempty" example:"kagan.kivanc@yildizskylab.com"`
	To      *[]Recipient `json:"to,omitempty"`
	Cc      *[]Recipient `json:"cc,omitempty"`
	Bcc     *[]Recipient `json:"bcc,omitempty"`
	Subject *string      `json:"subject,omitempty"`
	// Body: HTML made safe on the server (the allow-list of a sent body)
	// or text: the person's text alone. At most 1 MB when a quote goes
	// below it as it is sent (quote reply or forward); else MaxDraftBody (a
	// draft made before SkyMail kept the quote apart has its quote in it).
	// Left out, or the same as the one last written, the body is not saved
	// again.
	Body       *Body   `json:"body,omitempty"`
	Importance *string `json:"importance,omitempty" enums:"low,normal,high"`
	// Quote (a save only): "none" takes the quote off a reply's or a
	// forward's draft ("Alıntısız gönder", as when its original
	// is gone, 409 mail.original_gone); it is sent with the text alone. Only
	// none: a quote is never put back.
	Quote *string `json:"quote,omitempty" enums:"none"`
	// Revision (a save only): the revision the window changes; another one
	// (it was saved meanwhile from another window) is 409
	// mail.draft_changed, params.revision the draft's. Left out, the save
	// is taken whatever the draft's revision.
	Revision *int `json:"revision,omitempty"`
	// Answers (a new draft only): the draft is a reply, a reply to all or a
	// forward of a message the caller sees.
	Answers *DraftAnswers `json:"answers,omitempty"`
}

// DraftAnswers makes a new draft a reply, a reply to all or a forward of a
// message the caller sees (anyone else's: 404 mail.not_found): its defaults
// (GET /v1/me/messages/{id}/compose) fill what the request leaves out, a
// forward carries the original's attachments, read again and checked as
// new ones. The draft's body is the text alone: the original is quoted
// below it when it is sent (ticket 24).
type DraftAnswers struct {
	MessageID int64  `json:"message_id" example:"42"`
	Mode      string `json:"mode" enums:"reply,reply-all,forward"`
	// Quote (default true): the original goes below the body when the
	// draft is sent (the draft's quote: reply or forward); false: none.
	Quote *bool `json:"quote,omitempty"`
	// OriginalAttachments (a forward): as the forward route's.
	OriginalAttachments *[]string `json:"original_attachments,omitempty"`
}

// Merge is r's message over d's: what r says, what d says for the rest
// (the body only when r gives one: body).
func (r DraftRequest) Merge(d Draft) (m Message, body bool) {
	m = Message{From: d.From, To: d.To, Cc: d.Cc, Bcc: d.Bcc, Subject: d.Subject, Importance: d.Importance}
	if r.From != nil {
		m.From = *r.From
	}
	if r.To != nil {
		m.To = *r.To
	}
	if r.Cc != nil {
		m.Cc = *r.Cc
	}
	if r.Bcc != nil {
		m.Bcc = *r.Bcc
	}
	if r.Subject != nil {
		m.Subject = *r.Subject
	}
	if r.Importance != nil {
		m.Importance = *r.Importance
	}
	if r.Body != nil {
		m.Body, body = *r.Body, true
	}
	return m, body
}

// Saved is p, the saved draft d's (its from, recipients, subject and
// importance, its body left out), as its send: its size and attachments
// d's, all of it uploaded when it was saved; its hash names the draft and
// the revision sent. A team's draft is a send from the team's mailbox: one
// as info@ is written to the audit log with the draft's kind, the message
// it answers and the draft.
func (p Prepared) Saved(d Draft) Prepared {
	// Nothing more goes to Graph but the send UUID: all of it was counted
	// as it was saved.
	p.Size, p.uploaded, p.carried = d.SizeBytes, p.Outgoing, d.AttachmentCount
	p.origin = "draft " + d.graphID + " revision " + strconv.Itoa(d.Revision)
	p.Hash = p.hash()
	p.draftRevision = d.Revision
	if d.Team() {
		var original int64
		if d.OriginalID != nil {
			original = *d.OriginalID
		}
		p = p.Team(d.Kind, original)
		p.teamDraft = d.ID
	}
	return p
}

// Team says d is the team's.
func (d Draft) Team() bool { return d.owner == TeamOwner }

// WithoutBcc is d as DK reads a team's draft: its Bcc list empty (DK is
// never shown a Bcc list).
func (d Draft) WithoutBcc() Draft {
	d.Bcc = []Recipient{}
	return d
}

const draftColumns = `d.id, d.graph_id, CASE WHEN d.team THEN '` + TeamOwner + `' ELSE d.owner_sub END, d.from_address, d.kind,
	d.original_id, d.quote, d.subject, d.to_recipients, d.cc_recipients, d.bcc_recipients, d.importance, d.attachments, d.size_bytes,
	d.revision, d.send_id, d.created_at, d.updated_at, (d.send_id IS NOT NULL AND coalesce(s.state, 'failed') <> 'failed'),
	d.body_hash, CASE WHEN d.team THEN coalesce(d.updated_by, '') ELSE '' END`

const draftFrom = `FROM drafts d LEFT JOIN sends s ON s.id = d.send_id`

func scanDraft(row pgx.Row) (Draft, error) {
	var d Draft
	var to, cc, bcc []byte
	err := row.Scan(&d.ID, &d.graphID, &d.owner, &d.From, &d.Kind, &d.OriginalID, &d.Quote, &d.Subject, &to, &cc, &bcc,
		&d.Importance, &d.AttachmentCount, &d.SizeBytes, &d.Revision, &d.LastSendID, &d.CreatedAt, &d.UpdatedAt, &d.sent, &d.bodyHash,
		&d.UpdatedBy)
	if err != nil {
		return d, err
	}
	for _, f := range []struct {
		raw  []byte
		into *[]Recipient
	}{{to, &d.To}, {cc, &d.Cc}, {bcc, &d.Bcc}} {
		*f.into = []Recipient{}
		if err := json.Unmarshal(f.raw, f.into); err != nil {
			return d, err
		}
	}
	d.CreatedAt, d.UpdatedAt = d.CreatedAt.UTC(), d.UpdatedAt.UTC()
	d.sendID = d.LastSendID
	if d.sent {
		d.LastSendID = nil
	}
	return d, nil
}

// ownedBy is the condition of owner's drafts, owner $1: a person's own, or
// the team's (TeamOwner).
func ownedBy(owner string) string {
	if owner == TeamOwner {
		return `d.team AND $1::text = '` + TeamOwner + `'`
	}
	return `d.owner_sub = $1 AND NOT d.team`
}

// Drafts is a page of owner's drafts (a person's, or TeamOwner's), the
// latest saved first; a draft whose send may have gone out is not one any
// more.
func (s *Store) Drafts(ctx context.Context, owner string, page, size int) (DraftPage, error) {
	out := DraftPage{Items: []Draft{}, Page: page, PageSize: size}
	rows, err := s.db.Query(ctx, `SELECT `+draftColumns+` `+draftFrom+`
		WHERE `+ownedBy(owner)+` AND (d.send_id IS NULL OR s.state = 'failed')
		ORDER BY d.updated_at DESC, d.id DESC LIMIT $2 OFFSET $3`, owner, size+1, (page-1)*size)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return out, err
		}
		out.Items = append(out.Items, d)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if len(out.Items) > size {
		out.Items, out.HasMore = out.Items[:size], true
	}
	return out, nil
}

// Draft is owner's draft id; ErrDraftNotFound when it is anyone else's,
// does not exist or was sent (sent: true answers it anyway, marked).
func (s *Store) Draft(ctx context.Context, owner string, id int64, sent bool) (Draft, error) {
	d, err := scanDraft(s.db.QueryRow(ctx, `SELECT `+draftColumns+` `+draftFrom+`
		WHERE `+ownedBy(owner)+` AND d.id = $2`, owner, id))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return d, ErrDraftNotFound
	case err != nil:
		return d, err
	case d.sent && !sent:
		return d, ErrDraftNotFound
	}
	return d, nil
}

// Sent says the draft's send may have gone out.
func (d Draft) Sent() bool { return d.sent }

// SentAs says the draft's send that may have gone out is id.
func (d Draft) SentAs(id uuid.UUID) bool { return d.sent && d.sendID != nil && *d.sendID == id }

func recipientsJSON(list []graph.Recipient) []byte {
	out := make([]Recipient, 0, len(list))
	for _, r := range list {
		out = append(out, Recipient{Name: r.EmailAddress.Name, Address: r.EmailAddress.Address})
	}
	raw, _ := json.Marshal(out)
	return raw
}

// insertDraft records owner's (a person's, or TeamOwner's) new draft
// graphID, p's, kind answering originalID with quote below it when it is
// sent, its body's hash body, made by by.
func (s *Store) insertDraft(ctx context.Context, owner, by, graphID, kind string, originalID *int64, quote string, p Prepared, attachments int, size int64, body []byte, now time.Time) (Draft, error) {
	var id int64
	var sub *string
	if owner != TeamOwner {
		sub = &owner
	}
	// The count and the insert under one lock of owner's (the team's: every
	// YK member's, any task's), held only for them: two drafts made at once
	// do not both fit in the last place.
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('skymail drafts ' || $1::text, 0))`, owner); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) `+draftFrom+`
			WHERE `+ownedBy(owner)+` AND (d.send_id IS NULL OR s.state = 'failed')`, owner).Scan(&n); err != nil {
			return err
		}
		if n >= MaxDrafts {
			return ErrTooManyDrafts.WithParams(map[string]any{"limit": MaxDrafts})
		}
		return tx.QueryRow(ctx, `
			INSERT INTO drafts (graph_id, owner_sub, team, from_address, kind, original_id, quote, subject, to_recipients, cc_recipients,
				bcc_recipients, importance, attachments, size_bytes, body_hash, updated_by, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $17) RETURNING id`,
			graphID, sub, sub == nil, p.From, kind, originalID, quote, p.Subject, recipientsJSON(p.To), recipientsJSON(p.Cc),
			recipientsJSON(p.Bcc), p.Importance, attachments, size, body, by, now).Scan(&id)
	})
	if err != nil {
		return Draft{}, err
	}
	return s.Draft(ctx, owner, id, false)
}

// draftWait is how long a change of a team's draft waits for the one
// before it, in any task (LockDraft).
const draftWait = 10 * time.Second

// ErrDraftBusy is a change of a draft while another one of it is still
// with Graph, past draftWait.
var ErrDraftBusy = apperrors.New("mail.draft_busy", "Taslak hâlâ kaydediliyor; biraz sonra yeniden dene.", fiber.StatusConflict).WithRetryAfter(2)

// LockDraft lets one change of the team's draft id run at a time across
// SkyMail's tasks (two during a rolling deploy): a session advisory lock on
// a connection of its own, held while Graph does the change, so a save, an
// attachment, a send and a delete of one draft never reach Graph together.
// The next waits up to draftWait (ErrDraftBusy), holding no connection
// between its tries: one is taken from the pool for a try and kept only
// once the lock is had. The lock is released by the returned func. A
// connection that may still hold the lock (a try or the unlock failed, or
// the unlock found no lock) is closed, never given back to the pool.
func (s *Store) LockDraft(ctx context.Context, id int64) (func(), error) {
	deadline := time.Now().Add(draftWait)
	for {
		conn, err := s.db.Acquire(ctx)
		if err != nil {
			return nil, err
		}
		var ok bool
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended('skymail draft', $1))`, id).Scan(&ok); err != nil {
			closeConn(ctx, conn)
			return nil, err
		}
		if ok {
			return func() { s.unlockDraft(ctx, conn, id) }, nil
		}
		conn.Release()
		if time.Now().After(deadline) {
			return nil, ErrDraftBusy
		}
		select {
		case <-ctx.Done():
			return nil, ErrDraftBusy
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// unlockDraft releases LockDraft's lock of id held on conn, in time of its
// own, and gives conn back only when the lock is known to be gone.
func (s *Store) unlockDraft(ctx context.Context, conn *pgxpool.Conn, id int64) {
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	var released bool
	if err := conn.QueryRow(uctx, `SELECT pg_advisory_unlock(hashtextextended('skymail draft', $1))`, id).Scan(&released); err != nil || !released {
		closeConn(ctx, conn)
		return
	}
	conn.Release()
}

// closeConn closes conn instead of giving it back to the pool (its session
// may hold a lock).
func closeConn(ctx context.Context, conn *pgxpool.Conn) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	_ = conn.Hijack().Close(cctx)
}

// countDrafts is how many drafts owner (a person, or TeamOwner) has.
func (s *Store) countDrafts(ctx context.Context, owner string) (int, error) {
	var n int
	err := s.db.QueryRow(ctx, `SELECT count(*) `+draftFrom+`
		WHERE `+ownedBy(owner)+` AND (d.send_id IS NULL OR s.state = 'failed')`, owner).Scan(&n)
	return n, err
}

// saveDraft records d saved by by as p (size its size now, body its body's
// hash, quote its quote), one revision on; ErrDraftChanged when it was
// saved meanwhile.
func (s *Store) saveDraft(ctx context.Context, d Draft, by string, p Prepared, quote string, attachments int, size int64, body []byte, now time.Time) (Draft, error) {
	tag, err := s.db.Exec(ctx, `
		UPDATE drafts SET subject = $3, to_recipients = $4, cc_recipients = $5, bcc_recipients = $6, importance = $7,
			attachments = $8, size_bytes = $9, body_hash = $10, revision = revision + 1, updated_at = $11, updated_by = $12, quote = $13
		WHERE id = $1 AND revision = $2 AND `+notSending,
		d.ID, d.Revision, p.Subject, recipientsJSON(p.To), recipientsJSON(p.Cc), recipientsJSON(p.Bcc), p.Importance,
		attachments, size, body, now, by, quote)
	if err != nil {
		return d, err
	}
	if tag.RowsAffected() == 0 {
		return d, ErrDraftChanged
	}
	return s.Draft(ctx, d.owner, d.ID, false)
}

// notSending is the condition of a draft row no send of which may have
// gone out or be going (its send, if any, failed).
const notSending = `(send_id IS NULL OR EXISTS (SELECT 1 FROM sends x WHERE x.id = drafts.send_id AND x.state = 'failed'))`

// errDraftMoved: the draft was saved, or sent by another request, between
// its send being recorded and its being marked the send's: nothing is sent.
var errDraftMoved = errors.New("draft_changed")

// markDraftSending records the saved draft graphID's send, before Graph is
// asked to send it: from then on (unless the send failed) it is not a
// draft. Only the revision being sent, and only while no other send of it
// may have gone (send is the same request's try again): errDraftMoved.
// quote is the draft's quote the send puts below its body ("": none): only
// while the draft still says it, and from then on the draft says none (its
// body is getting the quote; a failed send takes it off and says it again,
// unquote).
func (s *Store) markDraftSending(ctx context.Context, graphID string, send uuid.UUID, revision int, quote string) error {
	tag, err := s.db.Exec(ctx, `UPDATE drafts SET send_id = $2, quote = CASE WHEN $4::text = '' THEN quote ELSE 'none' END
		WHERE graph_id = $1 AND revision = $3 AND (send_id = $2 OR `+notSending+`) AND ($4::text = '' OR quote = $4::text)`,
		graphID, send, revision, quote)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errDraftMoved
	}
	return nil
}

// quoting says the send's quote went into the saved draft graphID's body:
// the draft is marked send's and says none (markDraftSending).
func (s *Store) quoting(ctx context.Context, graphID string, send uuid.UUID) (bool, error) {
	var marked bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM drafts WHERE graph_id = $1 AND send_id = $2 AND quote = 'none')`,
		graphID, send).Scan(&marked)
	return marked, err
}

// unquoted says the saved draft graphID's quote again (quote) after the
// failed send took it off its body.
func (s *Store) unquoted(ctx context.Context, graphID string, send uuid.UUID, quote string) error {
	_, err := s.db.Exec(ctx, `UPDATE drafts SET quote = $3 WHERE graph_id = $1 AND send_id = $2 AND quote = 'none'`, graphID, send, quote)
	return err
}

// quoteLeft records that the failed send's quote could not be taken off
// the saved draft graphID's body: it says none (sent as info@ has it, never
// quoted twice), one revision on (a window that has the text alone reads
// it again before a save: 409 mail.draft_changed), and its body's hash is
// forgotten (the next save's body is written, whatever it is: a body saved
// without the quote is never sent with it).
func (s *Store) quoteLeft(ctx context.Context, graphID string, send uuid.UUID, now time.Time) error {
	_, err := s.db.Exec(ctx, `UPDATE drafts SET revision = revision + 1, updated_at = $3, body_hash = NULL
		WHERE graph_id = $1 AND send_id = $2 AND quote = 'none'`, graphID, send, now)
	return err
}

// attachmentsLeft records that the draft id may have n more attachments (size
// bytes) than its window was told: one revision on, whatever revision it is
// at (a window that saved meanwhile does not know of them either).
func (s *Store) attachmentsLeft(ctx context.Context, id int64, n int, size int64, now time.Time) error {
	_, err := s.db.Exec(ctx, `UPDATE drafts SET revision = revision + 1, updated_at = $4,
			attachments = attachments + $2, size_bytes = size_bytes + $3
		WHERE id = $1 AND `+notSending, id, n, size, now)
	return err
}

// deleteDraft forgets the draft d; a team's, deleted by by, is written to
// the audit log in the same transaction (who, when, which draft).
func (s *Store) deleteDraft(ctx context.Context, d Draft, by string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM drafts WHERE id = $1`, d.ID); err != nil {
			return err
		}
		if !d.Team() {
			return nil
		}
		return audit.Write(ctx, tx, audit.Entry{Actor: by, Action: AuditTeamDraftDeleted, Target: "draft:" + strconv.FormatInt(d.ID, 10)})
	})
}

// Drafts are owner's drafts (a person's, or TeamOwner's), a page of them.
func (s *Service) Drafts(ctx context.Context, owner string, page, size int) (DraftPage, error) {
	return s.store.Drafts(ctx, owner, page, size)
}

// Draft is owner's draft id (a person's, or TeamOwner's; ErrDraftNotFound:
// anyone else's, none, or sent unless sent).
func (s *Service) Draft(ctx context.Context, owner string, id int64, sent bool) (Draft, error) {
	return s.store.Draft(ctx, owner, id, sent)
}

// draftFailed is what a draft's caller is answered when Graph did not do a
// step: busy (429) or failed.
func (s *Service) draftFailed(ctx context.Context, err error) error {
	var app *apperrors.AppError
	if errors.As(err, &app) {
		return err
	}
	switch {
	case errors.Is(err, errCarriedBlocked):
		return ErrAttachmentBlocked
	case errors.Is(err, errCarriedTooLarge):
		return ErrTooLarge.WithParams(map[string]any{"limit_bytes": MaxMessageSize})
	}
	s.logger.Warn().Ctx(ctx).Str("event", "draft_failed").Str("error", reader.FailureClass(err)).Msg("Graph did not save a draft")
	var refused *graph.Error
	if errors.As(err, &refused) && refused.Status == 429 {
		return ErrGraphBusy.WithRetryAfter(5)
	}
	if errors.As(err, &refused) && refused.Status == 413 {
		// Graph's own limit of a request.
		return ErrTooLarge.WithParams(map[string]any{"limit_bytes": graph.MaxJSONRequest, "part": "body"})
	}
	if errors.Is(err, graph.ErrGone) {
		return ErrDraftNotFound
	}
	return ErrDraftFailed
}

// NewDraft writes owner's (a person's, or TeamOwner's) new draft p in
// info@, made by by, from p.From with name as its display name (as info@
// none: the mailbox's own shows), and records it; r makes it a reply, a
// reply to all or a forward of originalID (Graph's createReply/All/Forward,
// its attachments taken off, a forward's carried added again). Its body is
// p's text alone: with r.Quote the original is quoted below it when it is
// sent (ticket 24, QuoteDraft). What it uploads counts against by's bytes
// of 5 minutes and the mailbox's. A draft Graph made but could not finish
// is deleted.
func (s *Service) NewDraft(ctx context.Context, owner, by, name string, p Prepared, r *Response, originalID *int64) (DraftDetail, error) {
	if s.graph == nil {
		return DraftDetail{}, apperrors.ErrServiceUnavailable
	}
	n, err := s.store.countDrafts(ctx, owner)
	if err != nil {
		return DraftDetail{}, err
	}
	if n >= MaxDrafts {
		return DraftDetail{}, ErrTooManyDrafts.WithParams(map[string]any{"limit": MaxDrafts})
	}
	if err := s.store.ReserveUpload(ctx, by, p.Outgoing, s.limits, s.now()); err != nil {
		return DraftDetail{}, err
	}
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timeout)
	defer cancel()
	if p.asMailbox {
		name = ""
	}
	from := graph.Recipient{EmailAddress: graph.EmailAddress{Name: displayName(name), Address: p.From}}
	kind, quote, body := KindNew, QuoteNone, p.Body
	var id string
	var size int64
	if r == nil {
		id, err = s.graph.CreateDraft(gctx, s.mailbox, graph.Message{
			From: &from, ToRecipients: p.To, CcRecipients: p.Cc, BccRecipients: p.Bcc,
			Subject: &p.Subject, Body: &p.Body, Importance: p.Importance,
		})
	} else {
		kind = draftKinds[r.Kind]
		if r.Quote {
			quote = quoteKinds[r.Kind]
		}
		id, body, size, err = s.answerDraft(gctx, from, p, *r)
	}
	var list []DraftAttachment
	if err == nil {
		list, err = s.draftAttachments(gctx, id)
	}
	if err == nil {
		var d Draft
		size = int64(len(body.Content)+len(p.Subject)) + attachmentsSize(list)
		if d, err = s.store.insertDraft(ctx, owner, by, id, kind, originalID, quote, p, len(list), size, bodyHash(body.Content), s.now()); err == nil {
			return DraftDetail{Draft: d, Body: &Body{ContentType: ContentHTML, Content: body.Content}, Attachments: list}, nil
		}
	}
	if id != "" {
		s.discard(ctx, id)
	}
	return DraftDetail{}, s.draftFailed(ctx, err)
}

func attachmentsSize(list []DraftAttachment) int64 {
	var n int64
	for _, a := range list {
		n += a.Size
	}
	return n
}

// answerDraft writes a reply's or a forward's draft from from (as a send's,
// but no UUID: that is written when it is sent) and answers its id, its
// body (the text alone, Exchange's quote never kept: the original is quoted
// when the draft is sent) and the bytes it carried.
func (s *Service) answerDraft(ctx context.Context, from graph.Recipient, p Prepared, r Response) (string, graph.ItemBody, int64, error) {
	id, err := s.graph.CreateResponse(ctx, s.mailbox, r.Original, r.Kind, from)
	if errors.Is(err, graph.ErrDraftUnread) {
		s.logger.Warn().Ctx(ctx).Str("event", "draft_orphaned").Msg("Graph made a draft but its id was not read; it is left in Drafts")
		s.metrics.draftLeft()
	}
	if err != nil {
		return "", graph.ItemBody{}, 0, err
	}
	put, err := s.graph.Attachments(ctx, s.mailbox, id)
	if err != nil {
		return id, graph.ItemBody{}, 0, err
	}
	for _, a := range put {
		if err := s.graph.DeleteAttachment(ctx, s.mailbox, id, a.ID); err != nil {
			return id, graph.ItemBody{}, 0, err
		}
	}
	var size int64
	for _, a := range r.Carried {
		// p.Size counts the carried ones already (Carry): the room is past
		// the text, the quote and the ones carried so far.
		f, err := s.carried(ctx, r.Original, a, MaxMessageSize-(p.Size-p.AttachmentSum)-size)
		if err != nil {
			return id, graph.ItemBody{}, 0, err
		}
		size += int64(len(f.Data))
		if err := s.attach(ctx, id, f); err != nil {
			return id, graph.ItemBody{}, 0, err
		}
	}
	// Only the carried ones: one Graph put on it that is still there is
	// never kept.
	if err := s.onlyOwn(ctx, id, len(r.Carried)); err != nil {
		return id, graph.ItemBody{}, 0, err
	}
	body := p.Body
	if body.ContentType != ContentHTML {
		body = graph.ItemBody{ContentType: ContentHTML, Content: plainHTML(body.Content)}
	}
	return id, body, size, s.graph.UpdateDraft(ctx, s.mailbox, id, graph.DraftChange{
		ToRecipients: p.To, CcRecipients: p.Cc, BccRecipients: p.Bcc, Subject: p.Subject, Body: &body, Importance: p.Importance,
	})
}

// SaveDraft saves d as p, by by (ticket 17: every few seconds as the person
// writes): its recipients, subject and importance, its body when body, and
// its quote (ticket 24: none takes it off; only SkyMail's record changes).
// A body the same as the one last written (its hash) is not written again
// nor counted; a save that changes nothing is not written at all, one that
// changes only the quote not in info@. What it uploads counts against by's
// bytes of 5 minutes and the mailbox's; d's revision is the one changed
// (ErrDraftChanged when it was saved meanwhile).
func (s *Service) SaveDraft(ctx context.Context, d Draft, by string, p Prepared, body bool, quote string) (Draft, error) {
	if s.graph == nil {
		return d, apperrors.ErrServiceUnavailable
	}
	hash := d.bodyHash
	if body && bytes.Equal(bodyHash(p.Body.Content), d.bodyHash) {
		body = false
	}
	same := !body && p.Subject == d.Subject && p.Importance == d.Importance && bytes.Equal(recipientsJSON(p.To), recipientsOf(d.To)) &&
		bytes.Equal(recipientsJSON(p.Cc), recipientsOf(d.Cc)) && bytes.Equal(recipientsJSON(p.Bcc), recipientsOf(d.Bcc))
	switch {
	case same && quote == d.Quote:
		return d, nil
	case same:
		return s.store.saveDraft(ctx, d, by, p, quote, d.AttachmentCount, d.SizeBytes, hash, s.now())
	}
	size := d.SizeBytes
	change := graph.DraftChange{ToRecipients: p.To, CcRecipients: p.Cc, BccRecipients: p.Bcc, Subject: p.Subject, Importance: p.Importance}
	if body {
		list, err := s.draftAttachments(ctx, d.graphID)
		if err != nil {
			return d, s.draftFailed(ctx, err)
		}
		size = int64(len(p.Body.Content)+len(p.Subject)) + attachmentsSize(list)
		if size > MaxMessageSize {
			return d, ErrTooLarge.WithParams(map[string]any{"limit_bytes": MaxMessageSize})
		}
		if err := s.store.ReserveUpload(ctx, by, int64(len(p.Body.Content)), s.limits, s.now()); err != nil {
			return d, err
		}
		change.Body = &p.Body
		hash = bodyHash(p.Body.Content)
	}
	if err := s.graph.UpdateDraft(ctx, s.mailbox, d.graphID, change); err != nil {
		return d, s.draftFailed(ctx, err)
	}
	return s.store.saveDraft(ctx, d, by, p, quote, d.AttachmentCount, size, hash, s.now())
}

// recipientsOf is a draft's list as recipientsJSON writes it.
func recipientsOf(list []Recipient) []byte {
	return recipientsJSON(graphRecipients(list))
}

// DraftBody is d opened: its body (through the allow-list of an outgoing
// body: info@'s Drafts may be changed from Outlook too) and attachments
// from info@.
func (s *Service) DraftBody(ctx context.Context, d Draft) (DraftDetail, error) {
	if s.graph == nil {
		return DraftDetail{}, apperrors.ErrServiceUnavailable
	}
	b, err := s.graph.MessageBody(ctx, s.mailbox, d.graphID)
	if err != nil {
		return DraftDetail{}, s.draftFailed(ctx, err)
	}
	list, err := s.draftAttachments(ctx, d.graphID)
	if err != nil {
		return DraftDetail{}, s.draftFailed(ctx, err)
	}
	contentType, content := ContentText, b.Content
	if strings.EqualFold(b.ContentType, ContentHTML) {
		contentType, content = ContentHTML, mailhtml.Sanitize(b.Content, mailhtml.Options{Outgoing: true}).HTML
	}
	return DraftDetail{Draft: d, Body: &Body{ContentType: contentType, Content: content}, Attachments: list}, nil
}

// SavedMessage is what the saved draft d is sent with, as info@ has it
// now (not the list's copy): its from, recipients, subject and importance,
// to be checked again as a new message's. ErrDraftNotFound when it is not
// a draft there any more.
func (s *Service) SavedMessage(ctx context.Context, d Draft) (Message, error) {
	if s.graph == nil {
		return Message{}, apperrors.ErrServiceUnavailable
	}
	m, err := s.graph.DraftState(ctx, s.mailbox, d.graphID)
	if err != nil {
		return Message{}, s.draftFailed(ctx, err)
	}
	if m.IsDraft == nil || !*m.IsDraft {
		s.logger.Warn().Ctx(ctx).Str("event", "draft_not_a_draft").Int64("draft", d.ID).Msg("a saved draft is no longer a draft in info@; not sent")
		return Message{}, ErrDraftNotFound
	}
	out := Message{To: recipientsFrom(m.ToRecipients), Cc: recipientsFrom(m.CcRecipients), Bcc: recipientsFrom(m.BccRecipients), Importance: m.Importance}
	if m.From != nil {
		out.From = m.From.EmailAddress.Address
	}
	if m.Subject != nil {
		out.Subject = *m.Subject
	}
	return out, nil
}

func recipientsFrom(list []graph.Recipient) []Recipient {
	out := make([]Recipient, 0, len(list))
	for _, r := range list {
		out = append(out, Recipient{Name: r.EmailAddress.Name, Address: r.EmailAddress.Address})
	}
	return out
}

func (s *Service) draftAttachments(ctx context.Context, graphID string) ([]DraftAttachment, error) {
	list, err := s.graph.Attachments(ctx, s.mailbox, graphID)
	if err != nil {
		return nil, err
	}
	out := []DraftAttachment{}
	for _, a := range list {
		name, _ := FileName(a.Name)
		out = append(out, DraftAttachment{ID: a.ID, Name: name, ContentType: ContentType(a.ContentType, name), Size: a.Size})
	}
	return out, nil
}

// AddDraftAttachments puts files on d, by by, each checked as a new
// message's (FileName, Blocked, ContentType: 400 mail.attachment_blocked,
// mail.bad_attachment with params.index), within the message's 25 MB and 25
// attachments with what d has; what they upload counts against by's bytes
// of 5 minutes and the mailbox's. It answers d with its attachments. All of
// files or none: when one fails, the ones put on before it are taken off
// again (takeBack), so a file the person was told did not upload is never
// sent.
func (s *Service) AddDraftAttachments(ctx context.Context, d Draft, by string, files []File) (DraftDetail, error) {
	if s.graph == nil {
		return DraftDetail{}, apperrors.ErrServiceUnavailable
	}
	if len(files) == 0 {
		return DraftDetail{}, ErrBadMessage
	}
	if d.AttachmentCount+len(files) > MaxAttachments {
		return DraftDetail{}, ErrTooManyAttachments.WithParams(map[string]any{"limit": MaxAttachments})
	}
	// added: what goes to Graph (Outgoing: under 3 MB in base64).
	size, added := d.SizeBytes, int64(0)
	clean := make([]File, 0, len(files))
	for i, f := range files {
		name, ok := FileName(f.Name)
		if !ok {
			return DraftDetail{}, ErrBadAttachment.WithParams(map[string]any{"index": i})
		}
		if Blocked(name, f.Data) {
			return DraftDetail{}, ErrAttachmentBlocked.WithParams(map[string]any{"index": i})
		}
		size += int64(len(f.Data))
		added += outgoing(len(f.Data))
		if size > MaxMessageSize {
			return DraftDetail{}, ErrTooLarge.WithParams(map[string]any{"limit_bytes": MaxMessageSize})
		}
		clean = append(clean, File{Name: name, ContentType: ContentType(f.ContentType, name), Data: f.Data})
	}
	if err := s.store.ReserveUpload(ctx, by, added, s.limits, s.now()); err != nil {
		return DraftDetail{}, err
	}
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timeout)
	defer cancel()
	before, err := s.draftAttachments(gctx, d.graphID)
	if err != nil {
		return DraftDetail{}, s.draftFailed(ctx, err)
	}
	for _, f := range clean {
		if err := s.attach(gctx, d.graphID, f); err != nil {
			s.takeBack(ctx, d, before, clean)
			return DraftDetail{}, s.draftFailed(ctx, err)
		}
	}
	out, err := s.attachmentsChanged(ctx, d, by, before)
	if err != nil {
		s.takeBack(ctx, d, before, clean)
	}
	return out, err
}

// errAttachmentLeft: the draft has an attachment that was not there before a
// failed AddDraftAttachments and is not one of its files by name.
var errAttachmentLeft = errors.New("attachment_left")

// takeBack takes files off the draft d again after AddDraftAttachments
// failed: whatever info@ has on it that was not there before (the one that
// failed too: Graph may have put it on and not said so). When that cannot be
// done, or not be seen to be done, d moves one revision on: a send or a save
// of a window that does not show them is 409 mail.draft_changed until it
// reads the draft, with its real attachments, again. In time of its own:
// Graph's running out of time is one way to get here.
func (s *Service) takeBack(ctx context.Context, d Draft, before []DraftAttachment, files []File) {
	had := map[string]bool{}
	for _, a := range before {
		had[a.ID] = true
	}
	// What may still be on the draft: every file, until info@ says.
	left, size := len(files), int64(0)
	names := map[string]int{}
	for _, f := range files {
		names[f.Name]++
		size += int64(len(f.Data))
	}
	err := s.record(ctx, func(ctx context.Context) error {
		list, err := s.draftAttachments(ctx, d.graphID)
		if err != nil {
			return err
		}
		left, size = 0, 0
		var failed error
		for _, a := range list {
			if had[a.ID] {
				continue
			}
			// Only a file of this request is deleted.
			err := errAttachmentLeft
			if names[a.Name] > 0 {
				names[a.Name]--
				err = s.graph.DeleteAttachment(ctx, s.mailbox, d.graphID, a.ID)
			}
			if err != nil {
				failed = err
				left++
				size += a.Size
			}
		}
		return failed
	})
	if err == nil {
		return
	}
	class := reader.FailureClass(err)
	if errors.Is(err, errAttachmentLeft) {
		class = err.Error()
	}
	s.logger.Warn().Ctx(ctx).Str("event", "draft_attachments_left").Int64("draft", d.ID).Int("attachments", left).Str("error", class).
		Msg("a failed upload's files were not taken off the draft; it is one revision on")
	if err := s.record(ctx, func(ctx context.Context) error { return s.store.attachmentsLeft(ctx, d.ID, left, size, s.now()) }); err != nil {
		s.logger.Error().Ctx(ctx).Str("event", "draft_attachments_unrecorded").Int64("draft", d.ID).Str("error", reader.FailureClass(err)).
			Msg("a draft may have attachments its window does not show")
	}
}

// RemoveDraftAttachment takes the attachment id off d, by by, and answers d
// with its attachments.
func (s *Service) RemoveDraftAttachment(ctx context.Context, d Draft, by, id string) (DraftDetail, error) {
	if s.graph == nil {
		return DraftDetail{}, apperrors.ErrServiceUnavailable
	}
	list, err := s.draftAttachments(ctx, d.graphID)
	if err != nil {
		return DraftDetail{}, s.draftFailed(ctx, err)
	}
	found := false
	for _, a := range list {
		found = found || a.ID == id
	}
	if !found {
		return DraftDetail{}, ErrBadAttachment.WithParams(map[string]any{"attachment_id": id})
	}
	if err := s.graph.DeleteAttachment(ctx, s.mailbox, d.graphID, id); err != nil {
		return DraftDetail{}, s.draftFailed(ctx, err)
	}
	return s.attachmentsChanged(ctx, d, by, list)
}

// attachmentsChanged records d's attachments as info@ has them now (before
// is what it had), changed by by: one revision on, its size its body's and
// theirs.
func (s *Service) attachmentsChanged(ctx context.Context, d Draft, by string, before []DraftAttachment) (DraftDetail, error) {
	list, err := s.draftAttachments(ctx, d.graphID)
	if err != nil {
		return DraftDetail{}, s.draftFailed(ctx, err)
	}
	size := max(d.SizeBytes-attachmentsSize(before), 0) + attachmentsSize(list)
	p := Prepared{From: d.From, Subject: d.Subject, Importance: d.Importance, To: graphRecipients(d.To), Cc: graphRecipients(d.Cc), Bcc: graphRecipients(d.Bcc)}
	saved, err := s.store.saveDraft(ctx, d, by, p, d.Quote, len(list), size, d.bodyHash, s.now())
	if err != nil {
		return DraftDetail{}, err
	}
	return DraftDetail{Draft: saved, Attachments: list}, nil
}

func graphRecipients(list []Recipient) []graph.Recipient {
	out := make([]graph.Recipient, 0, len(list))
	for _, r := range list {
		out = append(out, graph.Recipient{EmailAddress: graph.EmailAddress{Name: r.Name, Address: r.Address}})
	}
	return out
}

// DiscardDraft deletes d from info@ and forgets it, by by (a team's draft:
// written to the audit log). A draft whose send may have gone out is not
// one (the caller never has it: Draft). It is deleted only while info@ says
// it is a draft and its record has no send that may have gone; one that is
// not a draft there (sent meanwhile) is only forgotten, never deleted.
func (s *Service) DiscardDraft(ctx context.Context, d Draft, by string) error {
	if s.graph == nil {
		return apperrors.ErrServiceUnavailable
	}
	if d.sent {
		return ErrDraftNotFound
	}
	m, err := s.graph.DraftState(ctx, s.mailbox, d.graphID)
	switch {
	case errors.Is(err, graph.ErrGone):
		return s.store.deleteDraft(ctx, d, by)
	case err != nil:
		return s.draftFailed(ctx, err)
	case m.IsDraft == nil || !*m.IsDraft:
		s.logger.Warn().Ctx(ctx).Str("event", "draft_not_a_draft").Int64("draft", d.ID).Msg("a draft is no longer a draft in info@; forgotten, not deleted")
		return s.store.deleteDraft(ctx, d, by)
	}
	// A send of it may have begun meanwhile (another task).
	if now, err := s.store.Draft(ctx, d.owner, d.ID, true); err != nil || now.sent {
		return ErrDraftNotFound
	}
	if err := s.graph.DeleteDraft(ctx, s.mailbox, d.graphID); err != nil {
		return s.draftFailed(ctx, err)
	}
	return s.store.deleteDraft(ctx, d, by)
}

// discard deletes a draft Graph made but SkyMail could not finish (best
// effort, in time of its own).
func (s *Service) discard(ctx context.Context, id string) {
	if err := s.record(ctx, func(ctx context.Context) error { return s.graph.DeleteDraft(ctx, s.mailbox, id) }); err != nil {
		s.logger.Warn().Ctx(ctx).Str("event", "draft_left").Str("error", reader.FailureClass(err)).Msg("an unfinished draft was not deleted")
	}
}

// SendDraft sends sub's saved draft d as p (Prepared.Saved, and QuoteDraft
// when d has a quote), as Send sends a new message: recorded first under
// the Idempotency-Key, the send UUID written on the draft, its quote put
// below its body, the address checked again, send. A draft whose send
// failed stays a draft (it is not deleted), its quote taken off again; its
// record says why.
func (s *Service) SendDraft(ctx context.Context, sub, name, key string, d Draft, p Prepared) (Send, bool, error) {
	return s.sendDraft(ctx, sub, name, key, p, d.graphID)
}

// draftQuote is what a saved draft's send puts below its body (ticket 24):
// its body as info@ has it (text) and with the original quoted below it
// (quoted); mode is the draft's quote, said again when the send fails.
type draftQuote struct {
	mode         string
	text, quoted graph.ItemBody
}

// quoteMode is the quote p's send puts below the saved draft's body ("":
// none).
func (p Prepared) quoteMode() string {
	if p.quote == nil {
		return ""
	}
	return p.quote.mode
}

// QuoteDraft is p, the saved draft d's send (Prepared.Saved), with the
// message original (its immutable id in info@) quoted below d's body
// (ticket 24): d's body read from info@ as it is now, the quote as a
// reply's is written (QuoteOf: its header lines SkyMail's, its body made
// safe). The quote counts in the message's size (413 mail.too_large past 25
// MB; the body with it past Graph's 4 MB request too, params.part body),
// and the body with it in what goes to Graph (the person's and the
// mailbox's bytes of 5 minutes). ErrOriginalGone when info@ no longer has
// the original: the text is not sent alone.
func (s *Service) QuoteDraft(ctx context.Context, d Draft, p Prepared, original string) (Prepared, error) {
	if s.graph == nil {
		return p, apperrors.ErrServiceUnavailable
	}
	o, _, body, err := s.Original(ctx, original, false, true)
	if err != nil {
		return p, err
	}
	text, err := s.graph.MessageBody(ctx, s.mailbox, d.graphID)
	if err != nil {
		return p, s.draftFailed(ctx, err)
	}
	quote := QuoteOf(o, body)
	p.Size += int64(len(quote))
	if p.Size > MaxMessageSize {
		return p, ErrTooLarge.WithParams(map[string]any{"limit_bytes": MaxMessageSize})
	}
	quoted := Quoted(text, quote)
	// One request writes it (SetBody): over Graph's 4 MB it would be
	// refused (413). The text alone still goes (quote none).
	if graph.BodyRequestSize(quoted) > graph.MaxJSONRequest {
		return p, ErrTooLarge.WithParams(map[string]any{"limit_bytes": graph.MaxJSONRequest, "part": "body"})
	}
	p.Outgoing += int64(len(quoted.Content))
	p.quote = &draftQuote{mode: d.Quote, text: text, quoted: quoted}
	return p, nil
}

// unquote takes the quote off the saved draft graphID's body as its send
// fails (ticket 24), before the failure is recorded (the draft is still the
// send's then: nobody opens or saves it meanwhile): only when that send
// marked it (markDraftSending; the draft says none since), the body written
// back as it was, and the draft's quote said again. A body that could not
// be written back may keep the quote: the draft stays none (sent as info@
// has it, the same key's retry too: never quoted twice) and moves one
// revision on, so a window that has the text alone reads it again before a
// save. Each step in time of its own: Graph's running out of time never
// takes the record's write with it.
func (s *Service) unquote(ctx context.Context, send uuid.UUID, graphID string, q draftQuote) {
	var marked bool
	err := s.record(ctx, func(ctx context.Context) error {
		var err error
		marked, err = s.store.quoting(ctx, graphID, send)
		return err
	})
	if err == nil && marked {
		written := s.record(ctx, func(ctx context.Context) error { return s.graph.SetBody(ctx, s.mailbox, graphID, q.text) })
		if written != nil {
			s.logger.Warn().Ctx(ctx).Str("event", "draft_quote_left").Str("send_id", send.String()).Str("error", reader.FailureClass(written)).
				Msg("a failed send's quote was not taken off its draft; the draft is sent as info@ has it")
		}
		err = s.record(ctx, func(ctx context.Context) error {
			if written != nil {
				return s.store.quoteLeft(ctx, graphID, send, s.now())
			}
			return s.store.unquoted(ctx, graphID, send, q.mode)
		})
	}
	if err != nil {
		s.logger.Warn().Ctx(ctx).Str("event", "draft_quote_unrecorded").Str("send_id", send.String()).Str("error", reader.FailureClass(err)).
			Msg("a failed send's draft was not said quoted again; it is sent as info@ has it")
	}
}
