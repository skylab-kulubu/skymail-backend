package handlers

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
)

// MaxDraftRequest bounds a draft's JSON (POST and PATCH /v1/me/drafts): its
// body (send.MaxDraftBody: the text and a reply's quote, about 3 MB)
// escaped.
const MaxDraftRequest = maxMessagePart

// draftWait is how long a change of a person's drafts waits for the one
// before it (a save every few seconds may come while the last one is still
// with Graph).
const draftWait = 10 * time.Second

var errDraftBusy = send.ErrDraftBusy

// personLocks lets one change of a person's drafts run at a time in this
// task; the next waits (draftWait).
type personLocks struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}

func (l *personLocks) lock(ctx context.Context, sub string) (func(), error) {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = map[string]chan struct{}{}
	}
	ch, ok := l.locks[sub]
	if !ok {
		ch = make(chan struct{}, 1)
		l.locks[sub] = ch
	}
	l.mu.Unlock()
	timer := time.NewTimer(draftWait)
	defer timer.Stop()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-timer.C:
		return nil, errDraftBusy
	case <-ctx.Done():
		return nil, errDraftBusy
	}
}

var errBadDraftsQuery = apperrors.New("mail.bad_query", "page from 1, page_size 1 to 100.", fiber.StatusBadRequest)

func draftID(c fiber.Ctx) (int64, error) {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil || id < 1 {
		return 0, send.ErrDraftNotFound
	}
	return id, nil
}

var errRevisionRequired = apperrors.New("mail.revision_required",
	"Ekip taslağı kaydedilirken revision gerekli: başkası da düzenliyor olabilir.", fiber.StatusBadRequest)

// draftOwner is whose drafts scope's routes serve: the caller's own
// (/v1/me, ticket 17), or the team's (/v1/team, ticket 41).
func draftOwner(scope mail.Scope, sub string) string {
	if scope.Team {
		return send.TeamOwner
	}
	return sub
}

// lockDraft is what a change of draft id (0: a new one) in scope's view
// waits for: the person's own drafts change one at a time in this task;
// the team's, one draft at a time in every task (a lock in the database:
// two members' saves of one draft, the second waits and then finds the
// revision changed). A new team's draft waits for nothing here: its count
// and insert are under a lock of their own.
func (h *Send) lockDraft(c fiber.Ctx, scope mail.Scope, sub string, id int64) (func(), error) {
	switch {
	case !scope.Team:
		return h.drafts.lock(c.Context(), sub)
	case id == 0:
		return func() {}, nil
	}
	return h.service.Store().LockDraft(c.Context(), id)
}

var errBadRevision = apperrors.New("mail.bad_query", "revision is a whole number from 1.", fiber.StatusBadRequest)

// queryRevision is the revision a send or a delete names (?revision=):
// nil when it names none.
func queryRevision(c fiber.Ctx) (*int, error) {
	raw := strings.TrimSpace(c.Query("revision"))
	if raw == "" {
		return nil, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return nil, errBadRevision
	}
	return &n, nil
}

// writable refuses a change in a view the caller only reads (DK in the
// team's): the routes ask for the role first; this is the second line.
func writable(scope mail.Scope) error {
	if !scope.Writable() {
		return apperrors.ErrForbidden
	}
	return nil
}

// prepareDraft checks a draft's m in scope's view: from own (the caller's
// active club address), or in the team's also from info@ (the default).
// The body of a draft whose original is quoted when it is sent (quoted,
// ticket 24) is a new message's at most: the two together are what a
// reply's draft with its quote in it was.
func (h *Send) prepareDraft(scope mail.Scope, m send.Message, own string, quoted bool) (send.Prepared, error) {
	if quoted && len(m.Body.Content) > send.MaxBody {
		return send.Prepared{}, send.ErrBodyTooLarge.WithParams(map[string]any{"limit_bytes": send.MaxBody})
	}
	if scope.Team {
		return send.PrepareTeamDraft(m, own, h.service.Mailbox(), h.service.Limits())
	}
	return send.PrepareDraft(m, own, h.service.Limits())
}

// readable is d as scope's reader sees it: DK, reading the team's, is shown
// no Bcc list.
func readable(scope mail.Scope, d send.Draft) send.Draft {
	if scope.Audited() {
		return d.WithoutBcc()
	}
	return d
}

// readDraftRequest reads a draft's JSON: an unknown field or anything after
// it is refused.
func readDraftRequest(c fiber.Ctx) (send.DraftRequest, error) {
	var r send.DraftRequest
	mediaType, _, err := mime.ParseMediaType(c.Get(fiber.HeaderContentType))
	if err != nil || !strings.EqualFold(mediaType, fiber.MIMEApplicationJSON) {
		return r, errUnsupportedType
	}
	if err := decodeMessage(c.Body(), &r); err != nil {
		return r, send.ErrBadMessage
	}
	return r, nil
}

// CreateDraft godoc
//
//	@Summary		New draft
//	@Description	Writes a new draft in info@'s Drafts, from the caller's own active club address written out, and answers it with its body and attachments (201). A draft may have no recipient yet; what it says is checked as a message's is (addresses, subject, from: 403 mail.from_not_allowed; an HTML body through the allow-list of a sent one; a draft's body at most 1 MB, about 3 MB without a quote to come). answers makes it a reply, a reply to all or a forward of a message the caller sees (anyone else's: 404 mail.not_found): Graph's createReply/createReplyAll/createForward from the address, what Graph put on it taken off, the defaults of GET /v1/me/messages/{id}/compose for what the request leaves out, a forward's attachments read again from info@ and checked as new ones (original_attachments as the forward route's). Its body is the caller's text alone (as Gmail does): quote says the original goes below it when it is sent (reply or forward; quote false: none), made safe on the server, as the message is then; show it below the text from GET /v1/me/messages/{original_id}. Attachments are added with POST /v1/me/drafts/{id}/attachments. The draft is the caller's alone. What it uploads counts against the bytes of 5 minutes (429 as a send's); 200 drafts at most (409 mail.too_many_drafts).
//	@Tags			Drafts
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			body	body		send.DraftRequest	true	"What the draft says (revision and quote are a save's)"
//	@Success		201		{object}	send.DraftDetail
//	@Failure		400		{object}	apperrors.Problem	"mail.bad_message, mail.bad_recipient, mail.too_many_recipients, mail.bad_subject, mail.attachment_blocked, mail.bad_attachment"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem	"mail.no_active_address, mail.from_not_allowed"
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found"
//	@Failure		409		{object}	apperrors.Problem	"mail.too_many_drafts, mail.original_gone, mail.draft_busy"
//	@Failure		413		{object}	apperrors.Problem	"mail.too_large, mail.body_too_large"
//	@Failure		415		{object}	apperrors.Problem	"mail.unsupported_media_type"
//	@Failure		429		{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Failure		502		{object}	apperrors.Problem	"mail.draft_failed"
//	@Failure		503		{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/me/drafts [post]
func (h *Send) CreateDraft(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	if err := writable(scope); err != nil {
		return err
	}
	own, err := h.own(c, scope, sub)
	if err != nil {
		return err
	}
	r, err := readDraftRequest(c)
	if err != nil {
		return err
	}
	if r.Revision != nil || r.Quote != nil {
		return send.ErrBadMessage
	}
	if !h.service.Available() {
		return apperrors.ErrServiceUnavailable.WithRetryAfter(30)
	}
	unlock, err := h.lockDraft(c, scope, sub, 0)
	if err != nil {
		return err
	}
	defer unlock()
	// From the caller's own address; the team's from info@.
	from := own
	if scope.Team {
		from = h.service.Mailbox()
	}
	base := send.Draft{From: from, To: []send.Recipient{}, Cc: []send.Recipient{}, Bcc: []send.Recipient{}}
	var answer *send.Response
	var originalID *int64
	if a := r.Answers; a != nil {
		kind, ok := responseKinds[a.Mode]
		if !ok || (a.OriginalAttachments != nil && kind != graph.Forward) {
			return send.ErrBadMessage
		}
		m, err := h.messages.Message(c.Context(), scope, a.MessageID)
		if err != nil {
			return err
		}
		// The quote goes below the text when the draft is sent (ticket 24):
		// its body is not read now.
		quote := a.Quote == nil || *a.Quote
		orig, attachments, _, err := h.service.Original(c.Context(), m.GraphID(), kind == graph.Forward, false)
		if err != nil {
			return err
		}
		// The address it came to (SPEC §7.1), as a reply's.
		base.From = h.responseFrom(scope, own, orig)
		base.To, base.Cc, base.Subject = send.Defaults(kind, orig, base.From, h.service.Mailbox())
		answer = &send.Response{Kind: kind, Original: m.GraphID(), Quote: quote}
		originalID = &a.MessageID
		message, _ := r.Merge(base)
		p, err := h.prepareDraft(scope, message, own, quote)
		if err != nil {
			return err
		}
		if kind == graph.Forward {
			if p, answer.Carried, err = send.Carry(p, attachments, a.OriginalAttachments); err != nil {
				return err
			}
		}
		return h.newDraft(c, draftOwner(scope, sub), sub, p, answer, originalID)
	}
	message, _ := r.Merge(base)
	p, err := h.prepareDraft(scope, message, own, false)
	if err != nil {
		return err
	}
	return h.newDraft(c, draftOwner(scope, sub), sub, p, nil, nil)
}

func (h *Send) newDraft(c fiber.Ctx, owner, sub string, p send.Prepared, answer *send.Response, originalID *int64) error {
	caller, _ := middlewares.CallerOf(c)
	d, err := h.service.NewDraft(c.Context(), owner, sub, caller.FullName, p, answer, originalID)
	if err != nil {
		return err
	}
	noStore(c)
	return c.Status(fiber.StatusCreated).JSON(d)
}

// Drafts godoc
//
//	@Summary		My drafts
//	@Description	The caller's drafts, the latest saved first: what each says but its body (GET /v1/me/drafts/{id} opens one), a reply's or a forward's original_id and quote (what goes below the body when it is sent). A draft whose send may have gone out is no longer one. Nobody else's (DK's reading of a person does not show drafts).
//	@Tags			Drafts
//	@Produce		json
//	@Security		BearerAuth
//	@Param			page		query		int	false	"Page, from 1"		default(1)
//	@Param			page_size	query		int	false	"Drafts per page"	default(50)	maximum(100)
//	@Success		200			{object}	send.DraftPage
//	@Failure		400			{object}	apperrors.Problem	"mail.bad_query"
//	@Failure		401			{object}	apperrors.Problem
//	@Failure		403			{object}	apperrors.Problem	"mail.no_active_address"
//	@Router			/v1/me/drafts [get]
func (h *Send) Drafts(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	page, err := queryInt(c, "page", 1, 1<<20)
	if err != nil {
		return errBadDraftsQuery
	}
	size, err := queryInt(c, "page_size", mail.DefaultPageSize, mail.MaxPageSize)
	if err != nil {
		return errBadDraftsQuery
	}
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	if scope.Audited() {
		// DK reading the team's: written down before it is served.
		if err := h.messages.Opened(c.Context(), sub, send.AuditDraftsListed, scope.View, scope,
			map[string]any{"page": page, "page_size": size}); err != nil {
			return err
		}
	}
	out, err := h.service.Drafts(c.Context(), draftOwner(scope, sub), page, size)
	if err != nil {
		return err
	}
	for i, d := range out.Items {
		out.Items[i] = readable(scope, d)
	}
	noStore(c)
	return c.JSON(out)
}

// Draft godoc
//
//	@Summary		One of my drafts
//	@Description	A draft of the caller's, opened: what it says, its body as saved (through the allow-list of a sent body) and its attachments, from info@. A reply's or a forward's body is the caller's text alone when quote is reply or forward: the message original_id is quoted below it when it is sent (show it from GET /v1/me/messages/{original_id}); quote none: nothing is (an older draft, made before SkyMail kept the quote apart from the text, has its quote in the body). Anyone else's, or one that was sent, is 404 mail.draft_not_found.
//	@Tags			Drafts
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		int	true	"The draft's id"
//	@Success		200	{object}	send.DraftDetail
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem	"mail.no_active_address"
//	@Failure		404	{object}	apperrors.Problem	"mail.draft_not_found"
//	@Failure		503	{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/me/drafts/{id} [get]
func (h *Send) Draft(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	id, err := draftID(c)
	if err != nil {
		return err
	}
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	d, err := h.service.Draft(c.Context(), draftOwner(scope, sub), id, false)
	if err != nil {
		return err
	}
	if scope.Audited() {
		// DK opening the team's: written down before it is served.
		if err := h.messages.Opened(c.Context(), sub, send.AuditDraftOpened, "draft:"+strconv.FormatInt(id, 10), scope, nil); err != nil {
			return err
		}
	}
	out, err := h.service.DraftBody(c.Context(), d)
	if err != nil {
		return err
	}
	out.Draft = readable(scope, out.Draft)
	noStore(c)
	return c.JSON(out)
}

// SaveDraft godoc
//
//	@Summary		Save a draft
//	@Description	Saves the caller's draft as the request says (the composer saves every few seconds as the person writes): a field left out keeps what the draft says (its quote too: the body is the text alone, at most 1 MB with a quote to come; quote "none" takes the quote off, as "Alıntısız gönder" does after 409 mail.original_gone; another value is 400 mail.bad_message); body left out, or the same as the one last written (its SHA-256), is not written or counted again; a save that changes nothing does not go to Graph (the draft answered as it is, its revision the same). revision, when given, must be the draft's (else 409 mail.draft_changed, params.revision the draft's: another window saved meanwhile); left out, the last save wins. Checked as a new draft is; what it uploads counts against the bytes of 5 minutes. Saves of one person's drafts run one at a time (a save waits for the one before it; 409 mail.draft_busy after 10 s). Answers the draft, one revision on.
//	@Tags			Drafts
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id		path		int					true	"The draft's id"
//	@Param			body	body		send.DraftRequest	true	"What changes (answers is a new draft's)"
//	@Success		200		{object}	send.Draft
//	@Failure		400		{object}	apperrors.Problem	"mail.bad_message, mail.bad_recipient, mail.too_many_recipients, mail.bad_subject"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem	"mail.no_active_address, mail.from_not_allowed"
//	@Failure		404		{object}	apperrors.Problem	"mail.draft_not_found"
//	@Failure		409		{object}	apperrors.Problem	"mail.draft_changed, mail.draft_busy"
//	@Failure		413		{object}	apperrors.Problem	"mail.too_large, mail.body_too_large"
//	@Failure		415		{object}	apperrors.Problem	"mail.unsupported_media_type"
//	@Failure		429		{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Failure		502		{object}	apperrors.Problem	"mail.draft_failed"
//	@Failure		503		{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/me/drafts/{id} [patch]
func (h *Send) SaveDraft(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	if err := writable(scope); err != nil {
		return err
	}
	own, err := h.own(c, scope, sub)
	if err != nil {
		return err
	}
	id, err := draftID(c)
	if err != nil {
		return err
	}
	r, err := readDraftRequest(c)
	if err != nil {
		return err
	}
	// The quote only comes off (ticket 24): none.
	if r.Answers != nil || (r.Quote != nil && *r.Quote != send.QuoteNone) {
		return send.ErrBadMessage
	}
	// The team's draft may be open in another YK member's window: a save
	// names the revision it changes.
	if scope.Team && r.Revision == nil {
		return errRevisionRequired
	}
	owner := draftOwner(scope, sub)
	unlock, err := h.lockDraft(c, scope, sub, id)
	if err != nil {
		return err
	}
	defer unlock()
	d, err := h.service.Draft(c.Context(), owner, id, false)
	if err != nil {
		return err
	}
	if r.Revision != nil && *r.Revision != d.Revision {
		return send.ErrDraftChanged.WithParams(map[string]any{"revision": d.Revision})
	}
	if scope.Team {
		// Its from is set when it is made: info@, or the address of the YK
		// member who made it, which another member's save keeps (only its
		// owner sends from it).
		if r.From != nil && !strings.EqualFold(strings.TrimSpace(*r.From), d.From) {
			return send.ErrBadMessage
		}
		if !strings.EqualFold(d.From, h.service.Mailbox()) {
			own = d.From
		}
	}
	quote := d.Quote
	if r.Quote != nil {
		quote = send.QuoteNone
	}
	message, body := r.Merge(d)
	p, err := h.prepareDraft(scope, message, own, quote != send.QuoteNone)
	if err != nil {
		return err
	}
	saved, err := h.service.SaveDraft(c.Context(), d, sub, p, body, quote)
	if errors.Is(err, send.ErrDraftChanged) {
		if now, err := h.service.Draft(c.Context(), owner, id, false); err == nil {
			return send.ErrDraftChanged.WithParams(map[string]any{"revision": now.Revision})
		}
	}
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(saved)
}

// readAttachments reads a multipart form of attachments parts only.
func readAttachments(c fiber.Ctx) ([]send.File, error) {
	mediaType, params, err := mime.ParseMediaType(c.Get(fiber.HeaderContentType))
	if err != nil || !strings.EqualFold(mediaType, fiber.MIMEMultipartForm) {
		return nil, errUnsupportedType
	}
	if params["boundary"] == "" {
		return nil, send.ErrBadMessage
	}
	reader := multipart.NewReader(bytes.NewReader(c.Body()), params["boundary"])
	var files []send.File
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || part.FormName() != "attachments" {
			return nil, send.ErrBadMessage
		}
		if len(files) == send.MaxAttachments {
			return nil, send.ErrTooManyAttachments.WithParams(map[string]any{"limit": send.MaxAttachments})
		}
		data, err := io.ReadAll(io.LimitReader(part, send.MaxMessageSize+1))
		if err != nil {
			return nil, send.ErrBadMessage
		}
		if len(data) > send.MaxMessageSize {
			return nil, send.ErrTooLarge.WithParams(map[string]any{"limit_bytes": send.MaxMessageSize})
		}
		files = append(files, send.File{Name: part.FileName(), ContentType: part.Header.Get(fiber.HeaderContentType), Data: data})
	}
	return files, nil
}

// AddDraftAttachments godoc
//
//	@Summary		Add attachments to a draft
//	@Description	Puts files on the caller's draft (multipart/form-data, parts attachments), each checked as a new message's (programs and scripts by name and content: 400 mail.attachment_blocked, params.index), within 25 MB and 25 attachments with what the draft has; under 3 MB in one request, larger through an upload session. What they upload counts against the bytes of 5 minutes. Answers the draft (one revision on) with its attachments, without its body. All of the files or none: when one fails, the ones before it are taken off the draft again; if they cannot be, the draft is one revision on, so a send or a save with the old revision is 409 mail.draft_changed until the draft is read again.
//	@Tags			Drafts
//	@Accept			mpfd
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id			path		int		true	"The draft's id"
//	@Param			attachments	formData	file	true	"The files (one part each)"
//	@Success		200			{object}	send.DraftDetail
//	@Failure		400			{object}	apperrors.Problem	"mail.bad_message, mail.too_many_attachments, mail.attachment_blocked, mail.bad_attachment"
//	@Failure		401			{object}	apperrors.Problem
//	@Failure		403			{object}	apperrors.Problem	"mail.no_active_address"
//	@Failure		404			{object}	apperrors.Problem	"mail.draft_not_found"
//	@Failure		409			{object}	apperrors.Problem	"mail.draft_changed, mail.draft_busy"
//	@Failure		413			{object}	apperrors.Problem	"mail.too_large"
//	@Failure		415			{object}	apperrors.Problem	"mail.unsupported_media_type"
//	@Failure		429			{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Failure		502			{object}	apperrors.Problem	"mail.draft_failed"
//	@Failure		503			{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/me/drafts/{id}/attachments [post]
func (h *Send) AddDraftAttachments(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	id, err := draftID(c)
	if err != nil {
		return err
	}
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	if err := writable(scope); err != nil {
		return err
	}
	unlock, err := h.lockDraft(c, scope, sub, id)
	if err != nil {
		return err
	}
	defer unlock()
	d, err := h.service.Draft(c.Context(), draftOwner(scope, sub), id, false)
	if err != nil {
		return err
	}
	files, err := readAttachments(c)
	if err != nil {
		return err
	}
	out, err := h.service.AddDraftAttachments(c.Context(), d, sub, files)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}

// RemoveDraftAttachment godoc
//
//	@Summary		Take an attachment off a draft
//	@Description	Takes the attachment off the caller's draft (one it does not have: 400 mail.bad_attachment). Answers the draft (one revision on) with its attachments, without its body.
//	@Tags			Drafts
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		int		true	"The draft's id"
//	@Param			aid	path		string	true	"The attachment's id (attachments[].id)"
//	@Success		200	{object}	send.DraftDetail
//	@Failure		400	{object}	apperrors.Problem	"mail.bad_attachment"
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem	"mail.no_active_address"
//	@Failure		404	{object}	apperrors.Problem	"mail.draft_not_found"
//	@Failure		409	{object}	apperrors.Problem	"mail.draft_changed, mail.draft_busy"
//	@Failure		502	{object}	apperrors.Problem	"mail.draft_failed"
//	@Failure		503	{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/me/drafts/{id}/attachments/{aid} [delete]
func (h *Send) RemoveDraftAttachment(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	id, err := draftID(c)
	if err != nil {
		return err
	}
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	if err := writable(scope); err != nil {
		return err
	}
	unlock, err := h.lockDraft(c, scope, sub, id)
	if err != nil {
		return err
	}
	defer unlock()
	d, err := h.service.Draft(c.Context(), draftOwner(scope, sub), id, false)
	if err != nil {
		return err
	}
	// Graph's attachment ids are base64 ("=", "+", "/"): a client sends one
	// percent-encoded, and the router does not decode the path.
	aid, err := url.PathUnescape(c.Params("aid"))
	if err != nil {
		return send.ErrBadAttachment.WithParams(map[string]any{"attachment_id": c.Params("aid")})
	}
	out, err := h.service.RemoveDraftAttachment(c.Context(), d, sub, aid)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}

// SendDraft godoc
//
//	@Summary		Send a draft
//	@Description	Sends the caller's draft as info@ has it (its from, recipients, subject and importance read from there, not from the list, and checked as a new message's), as a new message is sent (POST /v1/me/messages): Idempotency-Key required (the request hash names the draft and its revision: the same key after the draft changed is 422), the person's and the mailbox's limits (its uploads were counted as it was saved), one send at a time, its from the caller's active club address (else 403), at least one recipient (400 mail.no_recipients), the draft marked the send's before Graph is asked (from then on, unless the send fails, it is not a draft), the send UUID written on it, the address checked again just before the send, the reader's from check after it. A draft with a quote (reply or forward) gets the message original_id quoted below its body in info@ just before the send, as the message is now (its header lines SkyMail's, its body made safe): the quote counts in the message's 25 MB (413 mail.too_large; also the body with it past Graph's 4 MB request, params.part body: send it with quote none) and the body with it in the bytes of 5 minutes; the original no longer in info@, or no longer one the caller sees, is 409 mail.original_gone (the text is not sent alone; PATCH the draft with quote "none" to send it so). A send that fails takes the quote off again (the same key's retry quotes it once); when that cannot be done the draft's quote turns none, its body keeps the quote, and it moves one revision on. Answers 202 with the send's record. A draft whose send failed stays a draft (listed, last_send_id); one whose send may have gone out is no longer one (the same key again answers the send).
//	@Tags			Drafts
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id				path		int		true	"The draft's id"
//	@Param			Idempotency-Key	header		string	true	"A new key per send (a UUID)"
//	@Param			revision		query		int		false	"The revision the caller saw: another is 409 mail.draft_changed"
//	@Success		202				{object}	send.Send
//	@Failure		400				{object}	apperrors.Problem	"mail.no_recipients, mail.too_many_recipients, mail.idempotency_key_required, mail.bad_query"
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem	"mail.no_active_address, mail.from_not_allowed"
//	@Failure		404				{object}	apperrors.Problem	"mail.draft_not_found"
//	@Failure		409				{object}	apperrors.Problem	"mail.send_as_denied, mail.send_in_progress, mail.draft_busy, mail.draft_changed, mail.original_gone"
//	@Failure		413				{object}	apperrors.Problem	"mail.too_large"
//	@Failure		422				{object}	apperrors.Problem	"mail.idempotency_key_reused"
//	@Failure		429				{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Failure		502				{object}	apperrors.Problem	"mail.send_failed"
//	@Failure		503				{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/me/drafts/{id}/send [post]
func (h *Send) SendDraft(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	if err := writable(scope); err != nil {
		return err
	}
	own, err := h.own(c, scope, sub)
	if err != nil {
		return err
	}
	id, err := draftID(c)
	if err != nil {
		return err
	}
	key := strings.TrimSpace(c.Get("Idempotency-Key"))
	if !send.ValidKey(key) {
		return errKeyRequired
	}
	revision, err := queryRevision(c)
	if err != nil {
		return err
	}
	// The team's draft may have been saved by another member since the
	// sender opened it: the send names the revision they saw.
	if scope.Team && revision == nil {
		return errRevisionRequired
	}
	if !h.service.Available() {
		return apperrors.ErrServiceUnavailable.WithRetryAfter(30)
	}
	unlock, err := h.lockDraft(c, scope, sub, id)
	if err != nil {
		return err
	}
	defer unlock()
	if !h.take(sub) {
		return h.service.Busy(c.Context(), sub, key)
	}
	defer h.give(sub)
	d, err := h.service.Draft(c.Context(), draftOwner(scope, sub), id, true)
	if err != nil {
		return err
	}
	if d.Sent() {
		// Sent: the same key answers its send again; another is a draft
		// that is no longer one.
		rec, err := h.service.Store().ByKey(c.Context(), sub, key)
		if err != nil || !d.SentAs(rec.ID) {
			return send.ErrDraftNotFound
		}
		c.Set("Idempotent-Replayed", "true")
		if err := send.Outcome(rec, time.Now()); err != nil {
			return err
		}
		noStore(c)
		return c.Status(fiber.StatusAccepted).JSON(rec)
	}
	if revision != nil && *revision != d.Revision {
		return send.ErrDraftChanged.WithParams(map[string]any{"revision": d.Revision})
	}
	// What goes is what info@ has (not the list's copy), checked again as
	// a new message is: the team's from info@ or the sender's own address.
	m, err := h.service.SavedMessage(c.Context(), d)
	if err != nil {
		return err
	}
	// The team's from is the draft's: one changed in info@ meanwhile (in
	// Outlook, or none, which Graph would send as info@) is not sent.
	if scope.Team && !strings.EqualFold(strings.TrimSpace(m.From), d.From) {
		return send.ErrDraftChanged.WithParams(map[string]any{"revision": d.Revision})
	}
	p, err := h.prepare(scope, m, nil, own)
	if err != nil {
		return err
	}
	if p = p.Saved(d); d.Quote != send.QuoteNone {
		if p, err = h.quoteOriginal(c, scope, d, p); err != nil {
			return err
		}
	}
	caller, _ := middlewares.CallerOf(c)
	// The draft is marked the send's before Graph is asked (SendDraft).
	rec, replayed, err := h.service.SendDraft(c.Context(), sub, caller.FullName, key, d, p)
	if err != nil {
		return err
	}
	if replayed {
		c.Set("Idempotent-Replayed", "true")
	}
	noStore(c)
	return c.Status(fiber.StatusAccepted).JSON(rec)
}

// quoteOriginal is p, the saved draft d's send, with the message it answers
// quoted below its body (ticket 24), as scope's view sees it now: one
// deleted from the index, no longer seen (the person's view, the team's) or
// gone from info@ is 409 mail.original_gone, nothing sent.
func (h *Send) quoteOriginal(c fiber.Ctx, scope mail.Scope, d send.Draft, p send.Prepared) (send.Prepared, error) {
	if d.OriginalID == nil {
		return p, send.ErrOriginalGone
	}
	m, err := h.messages.Message(c.Context(), scope, *d.OriginalID)
	switch {
	case errors.Is(err, mail.ErrNotFound):
		return p, send.ErrOriginalGone
	case err != nil:
		return p, err
	}
	return h.service.QuoteDraft(c.Context(), d, p, m.GraphID())
}

// DeleteDraft godoc
//
//	@Summary		Delete a draft
//	@Description	Deletes the caller's draft from info@ for good and forgets it (204); only while info@ says it is a draft (one that is not any more is only forgotten, never deleted). Anyone else's, or one whose send may have gone out (it is the sent copy in info@ then, never deleted), is 404 mail.draft_not_found.
//	@Tags			Drafts
//	@Security		BearerAuth
//	@Param			id			path	int	true	"The draft's id"
//	@Param			revision	query	int	false	"The revision the caller saw: another is 409 mail.draft_changed"
//	@Success		204
//	@Failure		400	{object}	apperrors.Problem	"mail.bad_query"
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem	"mail.no_active_address"
//	@Failure		404	{object}	apperrors.Problem	"mail.draft_not_found"
//	@Failure		409	{object}	apperrors.Problem	"mail.draft_busy, mail.draft_changed"
//	@Failure		502	{object}	apperrors.Problem	"mail.draft_failed"
//	@Failure		503	{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/me/drafts/{id} [delete]
func (h *Send) DeleteDraft(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	id, err := draftID(c)
	if err != nil {
		return err
	}
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	if err := writable(scope); err != nil {
		return err
	}
	// The revision the caller saw (optional): a delete of a draft another
	// window changed meanwhile is 409.
	revision, err := queryRevision(c)
	if err != nil {
		return err
	}
	unlock, err := h.lockDraft(c, scope, sub, id)
	if err != nil {
		return err
	}
	defer unlock()
	d, err := h.service.Draft(c.Context(), draftOwner(scope, sub), id, false)
	if err != nil {
		return err
	}
	if revision != nil && *revision != d.Revision {
		return send.ErrDraftChanged.WithParams(map[string]any{"revision": d.Revision})
	}
	if err := h.service.DiscardDraft(c.Context(), d, sub); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}
