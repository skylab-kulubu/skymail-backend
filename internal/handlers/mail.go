package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/imageproxy"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/mailhtml"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

var (
	errBadQuery = apperrors.New("mail.bad_query",
		"view is one of inbox, starred, sent, drafts, archive, junk, trash; unread, starred and has_attachments are true or false; from and to at most 200 bytes; after and before a date (2026-12-03, Turkey) or an RFC 3339 time; page from 1, page_size 1 to 100.", fiber.StatusBadRequest)
	errBadTeamQuery = apperrors.New("mail.bad_query",
		"view is one of open, assigned, starred, sent, drafts, archive, junk, trash; source info or unowned; unread, starred and has_attachments are true or false; from and to at most 200 bytes; after and before a date (2026-12-03, Turkey) or an RFC 3339 time; page from 1, page_size 1 to 100.", fiber.StatusBadRequest)
	errBadSearch = apperrors.New("mail.bad_search",
		"q is the text searched for: 1 to 500 bytes.", fiber.StatusBadRequest)
	errBadBatch = apperrors.New("mail.bad_batch",
		"The body is {\"action\": \"read|unread|star|unstar|archive|unarchive|trash|restore\", \"message_ids\": [...], \"thread_ids\": [...]}: at least one id, at most 500 in all.", fiber.StatusBadRequest)
	errBadPeopleQuery = apperrors.New("mail.bad_query",
		"include is former or left out.", fiber.StatusBadRequest)
	errAttachmentNotFound = apperrors.New("mail.attachment_not_found", "The attachment was not found.", fiber.StatusNotFound)
	errImageUnavailable   = apperrors.New("mail.image_unavailable", "The image cannot be shown.", fiber.StatusNotFound)
)

// turkey is Turkey's time (UTC+3 all year): a date in a filter is a day
// there.
var turkey = time.FixedZone("TRT", 3*60*60)

// Mail serves "Benim postalarım" to its person (/v1/me/…) and, read-only,
// to DK (/v1/people/{sub}/…): ticket 14, SPEC §6.4–6.6.
type Mail struct {
	store   *mail.Store
	graph   *graph.Client
	mailbox string
	images  *imageproxy.Proxy
	now     func() time.Time
	remote  *remoteCache
	names   NameSource
}

// NameSource gives people's names (core's, core.Names): never an error, a
// person it cannot name has none.
type NameSource interface {
	Of(ctx context.Context, subs []string) map[string]string
}

// WithNames names the people of /v1/people from names; without it they
// come without names.
func (h *Mail) WithNames(names NameSource) *Mail {
	h.names = names
	return h
}

// NewMail serves store's index of mailbox; client reads bodies and
// attachments from Graph (nil: they answer 503), images fetches remote
// images, now is the clock.
func NewMail(store *mail.Store, client *graph.Client, mailbox string, images *imageproxy.Proxy, now func() time.Time) *Mail {
	return &Mail{store: store, graph: client, mailbox: mailbox, images: images, now: now, remote: newRemoteCache()}
}

const (
	scopeKey   = "skymail_mail_scope"
	addressKey = "skymail_mail_address"
)

// ownAddress is the caller's active club address, as Own found it.
func ownAddress(c fiber.Ctx) (string, error) {
	address, ok := c.Locals(addressKey).(string)
	if !ok || address == "" {
		return "", mail.ErrNoActiveAddress
	}
	return address, nil
}

func scopeOf(c fiber.Ctx) (mail.Scope, error) {
	scope, ok := c.Locals(scopeKey).(mail.Scope)
	if !ok {
		return mail.Scope{}, apperrors.ErrForbidden
	}
	return scope, nil
}

// Own opens the caller's own view. It needs an active club address, looked
// up on every request (the club e-mail decision: the address opens it, not
// skymail:use); a released address closes it at once.
func (h *Mail) Own(c fiber.Ctx) error {
	who, err := actor(c)
	if err != nil {
		return err
	}
	address, err := h.store.ActiveAddress(c.Context(), who)
	if err != nil {
		return err
	}
	c.Locals(scopeKey, mail.PersonScope(who, true, "/v1/me"))
	c.Locals(addressKey, address)
	return c.Next()
}

// Person opens, for DK, the view of the person in the path: anyone who has
// or had a club address.
func (h *Mail) Person(c fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("sub"))
	if err != nil {
		return mail.ErrPersonNotFound
	}
	sub := id.String()
	known, err := h.store.KnownPerson(c.Context(), sub)
	if err != nil {
		return err
	}
	if !known {
		return mail.ErrPersonNotFound
	}
	c.Locals(scopeKey, mail.PersonScope(sub, false, "/v1/people/"+sub))
	return c.Next()
}

// pathID is a positive id from the path; anything else is a message that
// does not exist.
func pathID(c fiber.Ctx, name string) (int64, error) {
	id, err := strconv.ParseInt(c.Params(name), 10, 64)
	if err != nil || id < 1 {
		return 0, mail.ErrNotFound
	}
	return id, nil
}

func queryBool(c fiber.Ctx, name string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(c.Query(name))) {
	case "", "false", "0":
		return false, nil
	case "true", "1":
		return true, nil
	}
	return false, errBadQuery
}

func queryTime(c fiber.Ctx, name string) (*time.Time, error) {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return nil, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", raw, turkey); err == nil {
		return &t, nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil, errBadQuery
	}
	return &t, nil
}

func queryInt(c fiber.Ctx, name string, def, max int) (int, error) {
	raw := strings.TrimSpace(c.Query(name))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > max {
		return 0, errBadQuery
	}
	return n, nil
}

// filter reads a list's or a search's query in scope's view; folder is
// the view when none is given.
func filter(c fiber.Ctx, scope mail.Scope, folder string) (mail.Filter, int, int, error) {
	f := mail.Filter{Folder: folder}
	folders, bad := mail.PersonFolders, errBadQuery
	if scope.Team {
		folders, bad = mail.TeamFolders, errBadTeamQuery
		switch source := strings.TrimSpace(c.Query("source")); source {
		case "", mail.SourceInfo, mail.SourceUnowned:
			f.Source = source
		default:
			return f, 0, 0, bad
		}
	}
	if v := strings.TrimSpace(c.Query("view")); v != "" {
		if !slices.Contains(folders, v) {
			return f, 0, 0, bad
		}
		f.Folder = v
	}
	f, page, size, err := filterQuery(c, f)
	if errors.Is(err, errBadQuery) {
		err = bad
	}
	return f, page, size, err
}

// filterQuery reads the filters, the page and its size into f.
func filterQuery(c fiber.Ctx, f mail.Filter) (mail.Filter, int, int, error) {
	var err error
	if f.Unread, err = queryBool(c, "unread"); err != nil {
		return f, 0, 0, err
	}
	if f.Starred, err = queryBool(c, "starred"); err != nil {
		return f, 0, 0, err
	}
	if f.HasAttachments, err = queryBool(c, "has_attachments"); err != nil {
		return f, 0, 0, err
	}
	f.From, f.To = strings.TrimSpace(c.Query("from")), strings.TrimSpace(c.Query("to"))
	if len(f.From) > 200 || len(f.To) > 200 {
		return f, 0, 0, errBadQuery
	}
	if f.After, err = queryTime(c, "after"); err != nil {
		return f, 0, 0, err
	}
	if f.Before, err = queryTime(c, "before"); err != nil {
		return f, 0, 0, err
	}
	page, err := queryInt(c, "page", 1, 1<<20)
	if err != nil {
		return f, 0, 0, err
	}
	size, err := queryInt(c, "page_size", mail.DefaultPageSize, mail.MaxPageSize)
	if err != nil {
		return f, 0, 0, err
	}
	return f, page, size, nil
}

// filterDetails are a list's or a search's query for the audit log: the
// folder, the page, the filters set and the text searched for.
func filterDetails(f mail.Filter, page, size int) map[string]any {
	d := map[string]any{"folder": f.Folder, "page": page, "page_size": size}
	if f.Source != "" {
		d["source"] = f.Source
	}
	if f.Query != "" {
		d["q"] = f.Query
	}
	for name, on := range map[string]bool{"unread": f.Unread, "starred": f.Starred, "has_attachments": f.HasAttachments} {
		if on {
			d[name] = true
		}
	}
	if f.From != "" {
		d["from"] = f.From
	}
	if f.To != "" {
		d["to"] = f.To
	}
	if f.After != nil {
		d["after"] = f.After.UTC().Format(time.RFC3339)
	}
	if f.Before != nil {
		d["before"] = f.Before.UTC().Format(time.RFC3339)
	}
	return d
}

// graphUnavailable is a Graph failure as the caller sees it: 503, try again
// shortly. The log line names its class, never an address.
func graphUnavailable(ctx context.Context, err error) error {
	log.Warn().Ctx(ctx).Str("event", "mail_graph_failed").Str("class", reader.FailureClass(err)).Msg("reading info@ through Graph failed")
	return apperrors.ErrServiceUnavailable.WithRetryAfter(5)
}

func (h *Mail) threads(c fiber.Ctx) error {
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	folder := mail.FolderInbox
	if scope.Team {
		folder = mail.FolderOpen
	}
	f, page, size, err := filter(c, scope, folder)
	if err != nil {
		return err
	}
	if err := h.opened(c, scope, mail.AuditThreadsListed, scope.View, filterDetails(f, page, size)); err != nil {
		return err
	}
	out, err := h.store.Threads(c.Context(), scope, f, page, size)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}

// Threads godoc
//
//	@Summary		My conversations
//	@Description	A page of the caller's conversations in a view, newest first. A conversation is in the view when one of the messages the caller sees in it is; its row (latest message, time, counts) is worked out from those messages alone: someone else's message in the same conversation is never counted or shown. Views: inbox (received, not archived, junk or in the trash; a copy delivered back with the caller's address as From counts as received), starred, sent (what the caller sent), drafts (always empty here: GET /v1/me/drafts lists the drafts), archive, junk, trash. Filters narrow to conversations with a matching message: unread, starred, has_attachments; from and to match part of a name or an address (Turkish letters folded; to reads To and Cc); after (inclusive) and before (exclusive), a date in Turkey or an RFC 3339 time. Needs an active club address (403 mail.no_active_address otherwise).
//	@Tags			Mail
//	@Produce		json
//	@Security		BearerAuth
//	@Param			view			query		string	false	"View"	Enums(inbox, starred, sent, drafts, archive, junk, trash)	default(inbox)
//	@Param			unread			query		bool	false	"Only conversations with an unread message"
//	@Param			starred			query		bool	false	"Only with a starred message"
//	@Param			has_attachments	query		bool	false	"Only with a message with attachments"
//	@Param			from			query		string	false	"Sender's name or address, or part of it"
//	@Param			to				query		string	false	"A To or Cc recipient's name or address, or part of it"
//	@Param			after			query		string	false	"From this date (Turkey) or time on"	example(2026-12-01)
//	@Param			before			query		string	false	"Before this date (Turkey) or time"	example(2026-12-04)
//	@Param			page			query		int		false	"Page, from 1"	default(1)
//	@Param			page_size		query		int		false	"Conversations per page"	default(50)	maximum(100)
//	@Success		200				{object}	mail.ThreadPage
//	@Failure		400				{object}	apperrors.Problem	"mail.bad_query"
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem	"mail.no_active_address"
//	@Router			/v1/me/threads [get]
func (h *Mail) Threads(c fiber.Ctx) error { return h.threads(c) }

// PersonThreads godoc
//
//	@Summary		A person's conversations (DK)
//	@Description	DK reads a person's "Benim postalarım" as GET /v1/me/threads does, with the same views and filters; messages the person hid by emptying the trash are listed in their trash, marked hidden. Each list is written to the audit log first (mail.threads_listed: the view, folder, page and filters). Reading changes nothing of the person's. Needs skymail:read.
//	@Tags			People
//	@Produce		json
//	@Security		BearerAuth
//	@Param			sub				path		string	true	"The person's Keycloak subject"
//	@Param			view			query		string	false	"View"	Enums(inbox, starred, sent, drafts, archive, junk, trash)	default(inbox)
//	@Param			unread			query		bool	false	"Only conversations with an unread message"
//	@Param			starred			query		bool	false	"Only with a starred message"
//	@Param			has_attachments	query		bool	false	"Only with a message with attachments"
//	@Param			from			query		string	false	"Sender's name or address, or part of it"
//	@Param			to				query		string	false	"A To or Cc recipient's name or address, or part of it"
//	@Param			after			query		string	false	"From this date (Turkey) or time on"
//	@Param			before			query		string	false	"Before this date (Turkey) or time"
//	@Param			page			query		int		false	"Page, from 1"	default(1)
//	@Param			page_size		query		int		false	"Conversations per page"	default(50)	maximum(100)
//	@Success		200				{object}	mail.ThreadPage
//	@Failure		400				{object}	apperrors.Problem	"mail.bad_query"
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem
//	@Failure		404				{object}	apperrors.Problem	"mail.person_not_found"
//	@Router			/v1/people/{sub}/threads [get]
func (h *Mail) PersonThreads(c fiber.Ctx) error { return h.threads(c) }

func (h *Mail) search(c fiber.Ctx) error {
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	q := strings.TrimSpace(c.Query("q"))
	if q == "" || len(q) > 500 {
		return errBadSearch
	}
	f, page, size, err := filter(c, scope, mail.FolderAll)
	if err != nil {
		return err
	}
	f.Query = q
	if err := h.opened(c, scope, mail.AuditSearched, scope.View, filterDetails(f, page, size)); err != nil {
		return err
	}
	out, err := h.store.Threads(c.Context(), scope, f, page, size)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}

// Search godoc
//
//	@Summary		Search my mail
//	@Description	PostgreSQL full-text search over the subject, the sender, the To and Cc recipients and the plain text of the body, Turkish letters folded (simple dictionary: whole words; "phrases", OR and -word work). Only the messages the caller sees are searched, each by its own access; Bcc lists are not searched. Answers conversations as GET /v1/me/threads does; without view every view but junk and the trash. The filters of the list apply. Needs an active club address.
//	@Tags			Mail
//	@Produce		json
//	@Security		BearerAuth
//	@Param			q				query		string	true	"Text searched for"	example(sponsor görüşmesi)
//	@Param			view			query		string	false	"Only this view"	Enums(inbox, starred, sent, drafts, archive, junk, trash)
//	@Param			unread			query		bool	false	"Only unread"
//	@Param			starred			query		bool	false	"Only starred"
//	@Param			has_attachments	query		bool	false	"Only with attachments"
//	@Param			from			query		string	false	"Sender's name or address, or part of it"
//	@Param			to				query		string	false	"A To or Cc recipient's name or address, or part of it"
//	@Param			after			query		string	false	"From this date (Turkey) or time on"
//	@Param			before			query		string	false	"Before this date (Turkey) or time"
//	@Param			page			query		int		false	"Page, from 1"	default(1)
//	@Param			page_size		query		int		false	"Conversations per page"	default(50)	maximum(100)
//	@Success		200				{object}	mail.ThreadPage
//	@Failure		400				{object}	apperrors.Problem	"mail.bad_search, mail.bad_query"
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem	"mail.no_active_address"
//	@Router			/v1/me/search [get]
func (h *Mail) Search(c fiber.Ctx) error { return h.search(c) }

// PersonSearch godoc
//
//	@Summary		Search a person's mail (DK)
//	@Description	GET /v1/me/search over a person's "Benim postalarım", for DK. Each search is written to the audit log first (mail.searched: the view, the text searched for, the folder and filters), as Microsoft Purview's SearchQueryInitiated. Needs skymail:read.
//	@Tags			People
//	@Produce		json
//	@Security		BearerAuth
//	@Param			sub				path		string	true	"The person's Keycloak subject"
//	@Param			q				query		string	true	"Text searched for"
//	@Param			view			query		string	false	"Only this view"	Enums(inbox, starred, sent, drafts, archive, junk, trash)
//	@Param			unread			query		bool	false	"Only unread"
//	@Param			starred			query		bool	false	"Only starred"
//	@Param			has_attachments	query		bool	false	"Only with attachments"
//	@Param			from			query		string	false	"Sender's name or address, or part of it"
//	@Param			to				query		string	false	"A To or Cc recipient's name or address, or part of it"
//	@Param			after			query		string	false	"From this date (Turkey) or time on"
//	@Param			before			query		string	false	"Before this date (Turkey) or time"
//	@Param			page			query		int		false	"Page, from 1"	default(1)
//	@Param			page_size		query		int		false	"Conversations per page"	default(50)	maximum(100)
//	@Success		200				{object}	mail.ThreadPage
//	@Failure		400				{object}	apperrors.Problem	"mail.bad_search, mail.bad_query"
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem
//	@Failure		404				{object}	apperrors.Problem	"mail.person_not_found"
//	@Router			/v1/people/{sub}/search [get]
func (h *Mail) PersonSearch(c fiber.Ctx) error { return h.search(c) }

// opened writes DK's opening of target to the audit log; the caller's own
// reading, and YK's of the team's view, is not logged.
func (h *Mail) opened(c fiber.Ctx, scope mail.Scope, action, target string, details map[string]any) error {
	if !scope.Audited() {
		return nil
	}
	who, err := actor(c)
	if err != nil {
		return err
	}
	return h.store.Opened(c.Context(), who, action, target, scope, details)
}

func (h *Mail) thread(c fiber.Ctx) error {
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	id, err := pathID(c, "id")
	if err != nil {
		return err
	}
	t, err := h.store.Thread(c.Context(), scope, id)
	if err != nil {
		return err
	}
	if err := h.opened(c, scope, mail.AuditThreadOpened, "thread:"+strconv.FormatInt(id, 10), nil); err != nil {
		return err
	}
	t.Writable = scope.Writable()
	noStore(c)
	return c.JSON(t)
}

// Thread godoc
//
//	@Summary		A conversation of mine
//	@Description	The messages the caller sees in the conversation, oldest first, without their bodies (GET /v1/me/messages/{id}); trashed ones too, marked. A message of the same conversation the caller does not see is not there: 404 when they see none. bcc only on what the caller sent; via (why they see it) only to them. writable is true: the caller acts in their own view. Opening changes no state. Needs an active club address.
//	@Tags			Mail
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		int	true	"Conversation id"
//	@Success		200	{object}	mail.Thread
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem	"mail.no_active_address"
//	@Failure		404	{object}	apperrors.Problem	"mail.not_found"
//	@Router			/v1/me/threads/{id} [get]
func (h *Mail) Thread(c fiber.Ctx) error { return h.thread(c) }

// PersonThread godoc
//
//	@Summary		A person's conversation (DK)
//	@Description	GET /v1/me/threads/{id} of a person, for DK, without bcc and via; writable is false (DK only reads). Written to the audit log (mail.thread_opened). Needs skymail:read.
//	@Tags			People
//	@Produce		json
//	@Security		BearerAuth
//	@Param			sub	path		string	true	"The person's Keycloak subject"
//	@Param			id	path		int		true	"Conversation id"
//	@Success		200	{object}	mail.Thread
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		404	{object}	apperrors.Problem	"mail.not_found, mail.person_not_found"
//	@Router			/v1/people/{sub}/threads/{id} [get]
func (h *Mail) PersonThread(c fiber.Ctx) error { return h.thread(c) }

// AttachmentInfo is an attachment of a message.
type AttachmentInfo struct {
	ID string `json:"id"`
	// Name is the file's name, without bidirectional control characters.
	Name string `json:"name" example:"rapor.pdf"`
	// ContentType is the type it is served as: an image, a PDF, or
	// application/octet-stream.
	ContentType string `json:"content_type" example:"application/pdf"`
	Size        int64  `json:"size" example:"48213"`
	// Inline: Graph's isInline (an image the body shows through cid:).
	Inline bool `json:"inline"`
	// URL is where it downloads from (a path of this API).
	URL string `json:"url" example:"/v1/me/messages/42/attachments/AAMkAD…"`
}

// MessageDetail is a message with its body.
type MessageDetail struct {
	mail.Message
	// HTML is the body made safe on the server. Its cid: images
	// point at this API's attachment path (?inline=1); a remote image has
	// no src, only data-skymail-remote-src, this API's proxy path, which
	// the page puts in src when the reader asks for the images. Every path
	// starts with /v1/: the page's server maps it to its own.
	HTML *string `json:"html,omitempty"`
	// Text is a plain-text body.
	Text *string `json:"text,omitempty"`
	// RemoteImages are the proxy paths of the remote images, in order.
	RemoteImages []string         `json:"remote_images"`
	Attachments  []AttachmentInfo `json:"attachments"`
	// BodyUnavailable: info@ no longer gives the body; text is the plain
	// text the index keeps (empty when the body was never read).
	BodyUnavailable bool `json:"body_unavailable,omitempty"`
	// Writable: the reader may act on it (reply, forward, states): in
	// their own view, never in DK's reading of someone else's
	// (mail.Scope.Writable).
	Writable bool `json:"writable"`
}

// maxCIDLookups bounds the attachments read whole to find the Content-IDs
// a body names; maxCIDAnswer bounds one such answer.
const (
	maxCIDLookups = 20
	maxCIDAnswer  = 6 << 20
)

func (h *Mail) message(c fiber.Ctx) error {
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	id, err := pathID(c, "id")
	if err != nil {
		return err
	}
	m, err := h.store.Message(c.Context(), scope, id)
	if err != nil {
		return err
	}
	if err := h.opened(c, scope, mail.AuditMessageOpened, "message:"+strconv.FormatInt(id, 10), nil); err != nil {
		return err
	}
	d, err := h.render(c.Context(), scope, m)
	if err != nil {
		return err
	}
	d.Writable = scope.Writable()
	noStore(c)
	return c.JSON(d)
}

// render is m with its body from Graph, made safe, and its attachments.
func (h *Mail) render(ctx context.Context, scope mail.Scope, m mail.Message) (MessageDetail, error) {
	d := MessageDetail{Message: m, RemoteImages: []string{}, Attachments: []AttachmentInfo{}}
	fallback := func() (MessageDetail, error) {
		text := m.BodyText()
		d.Text = &text
		d.BodyUnavailable = true
		return d, nil
	}
	if h.graph == nil {
		return d, graphUnavailable(ctx, errors.New("graph: not configured"))
	}
	body, err := h.graph.MessageBody(ctx, h.mailbox, m.GraphID())
	switch {
	case errors.Is(err, graph.ErrGone), errors.Is(err, graph.ErrTooLarge):
		return fallback()
	case m.BodyLost() && reader.BodyRefused(err):
		// Refused again, as when it was indexed: asking later does not help.
		return fallback()
	case err != nil:
		return d, graphUnavailable(ctx, err)
	}
	base := scope.Base + "/messages/" + strconv.FormatInt(m.ID, 10)
	isHTML := strings.EqualFold(body.ContentType, "html")
	namesCID := isHTML && strings.Contains(strings.ToLower(body.Content), "cid:")
	var atts []graph.Attachment
	if m.HasAttachments || namesCID {
		atts, err = h.graph.Attachments(ctx, h.mailbox, m.GraphID())
		switch {
		case errors.Is(err, graph.ErrGone):
			atts = nil
		case err != nil:
			return d, graphUnavailable(ctx, err)
		}
	}
	paths := map[string]string{}
	for _, a := range atts {
		path := base + "/attachments/" + url.PathEscape(a.ID)
		paths[a.ID] = path
		d.Attachments = append(d.Attachments, AttachmentInfo{
			ID: a.ID, Name: CleanFileName(a.Name), ContentType: ServedType(a.ContentType), Size: a.Size, Inline: a.IsInline, URL: path,
		})
	}
	if !isHTML {
		text := body.Content
		d.Text = &text
		return d, nil
	}
	cids := map[string]string{}
	if namesCID {
		looked := 0
		for _, a := range atts {
			if looked >= maxCIDLookups {
				break
			}
			if !a.IsInline && !strings.HasPrefix(strings.ToLower(a.ContentType), "image/") {
				continue
			}
			looked++
			full, err := h.graph.Attachment(ctx, h.mailbox, m.GraphID(), a.ID, maxCIDAnswer)
			if err != nil {
				continue
			}
			if cid := normalizeCID(full.ContentID); cid != "" {
				cids[cid] = paths[a.ID] + "?inline=1"
			}
		}
	}
	res := mailhtml.Sanitize(body.Content, mailhtml.Options{
		CID: func(id string) (string, bool) {
			path, ok := cids[normalizeCID(id)]
			return path, ok
		},
		RemoteImage: func(n int) string { return base + "/remote-images/" + strconv.Itoa(n) },
	})
	d.HTML = &res.HTML
	for n := range res.RemoteImages {
		d.RemoteImages = append(d.RemoteImages, base+"/remote-images/"+strconv.Itoa(n))
	}
	h.remote.put(m.GraphID(), res.RemoteImages, h.now())
	return d, nil
}

func normalizeCID(id string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(id), "<>"))
}

// Message godoc
//
//	@Summary		A message of mine
//	@Description	The message with its body, from info@ through Graph, made safe on the server: an allow-list of elements, attributes and styles; no script, event handler, form or frame; links only http, https and mailto off SkyMail's own site; relative and same-site addresses, srcset, background and CSS url() dropped. cid: images point at the attachment path (?inline=1); remote images are held back (data-skymail-remote-src, the proxy path; remote_images lists them). Attachments are listed with their download path. bcc only on what the caller sent; via only to them. writable is true: the caller acts in their own view. Opening does not mark it read (POST …/read does). 404 for a message the caller does not see, someone else's included. Needs an active club address.
//	@Tags			Mail
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		int	true	"Message id"
//	@Success		200	{object}	handlers.MessageDetail
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem	"mail.no_active_address"
//	@Failure		404	{object}	apperrors.Problem	"mail.not_found"
//	@Failure		503	{object}	apperrors.Problem	"Graph did not answer; Retry-After"
//	@Router			/v1/me/messages/{id} [get]
func (h *Mail) Message(c fiber.Ctx) error { return h.message(c) }

// PersonMessage godoc
//
//	@Summary		A person's message (DK)
//	@Description	GET /v1/me/messages/{id} of a person, for DK, without bcc and via; writable is false (DK only reads). Does not mark it read. Written to the audit log before it is served (mail.message_opened: who, when, which message). Needs skymail:read.
//	@Tags			People
//	@Produce		json
//	@Security		BearerAuth
//	@Param			sub	path		string	true	"The person's Keycloak subject"
//	@Param			id	path		int		true	"Message id"
//	@Success		200	{object}	handlers.MessageDetail
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		404	{object}	apperrors.Problem	"mail.not_found, mail.person_not_found"
//	@Failure		503	{object}	apperrors.Problem
//	@Router			/v1/people/{sub}/messages/{id} [get]
func (h *Mail) PersonMessage(c fiber.Ctx) error { return h.message(c) }

// Types served as themselves; anything else is application/octet-stream.
var (
	servedTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp", "application/pdf"}
	// inlineTypes are shown in the page; a PDF only downloads, never
	// previewed (SPEC §6.6).
	inlineTypes  = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}
	typeAliases  = map[string]string{"image/jpg": "image/jpeg", "image/pjpeg": "image/jpeg"}
	attachmentID = regexp.MustCompile(`^[A-Za-z0-9_=+/.-]+$`)
)

// ServedType is the type an attachment is served as: Graph's type when it
// is on the allow-list, application/octet-stream otherwise (never what
// sniffing says; SPEC §6.6).
func ServedType(contentType string) string {
	t, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return "application/octet-stream"
	}
	t = strings.ToLower(t)
	if alias, ok := typeAliases[t]; ok {
		t = alias
	}
	if slices.Contains(servedTypes, t) {
		return t
	}
	return "application/octet-stream"
}

// CleanFileName is an attachment's name without format characters (Unicode
// Cf: the bidirectional controls that can make "fatura\u202efdp.exe" read as
// "fatura.pdf", U+200E, U+200F, U+202A–U+202E, U+2066–U+2069, and the
// zero-width and soft-hyphen ones) and without control characters.
func CleanFileName(name string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	clean = strings.TrimSpace(clean)
	if clean == "" {
		return "ek"
	}
	return clean
}

func (h *Mail) attachment(c fiber.Ctx) error {
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	id, err := pathID(c, "id")
	if err != nil {
		return err
	}
	aid, err := url.PathUnescape(c.Params("aid"))
	if err != nil || len(aid) > 1024 || !attachmentID.MatchString(aid) {
		return errAttachmentNotFound
	}
	m, err := h.store.Message(c.Context(), scope, id)
	if err != nil {
		return err
	}
	if h.graph == nil {
		return graphUnavailable(c.Context(), errors.New("graph: not configured"))
	}
	atts, err := h.graph.Attachments(c.Context(), h.mailbox, m.GraphID())
	switch {
	case errors.Is(err, graph.ErrGone):
		return errAttachmentNotFound
	case err != nil:
		return graphUnavailable(c.Context(), err)
	}
	i := slices.IndexFunc(atts, func(a graph.Attachment) bool { return a.ID == aid })
	if i < 0 {
		return errAttachmentNotFound
	}
	a := atts[i]
	if err := h.opened(c, scope, mail.AuditAttachmentOpened, "message:"+strconv.FormatInt(id, 10), map[string]any{"attachment": aid}); err != nil {
		return err
	}
	body, err := h.graph.OpenAttachment(c.Context(), h.mailbox, m.GraphID(), aid)
	switch {
	case errors.Is(err, graph.ErrGone):
		return errAttachmentNotFound
	case err != nil:
		return graphUnavailable(c.Context(), err)
	}
	served := ServedType(a.ContentType)
	disposition := "attachment"
	if c.Query("inline") == "1" && slices.Contains(inlineTypes, served) {
		disposition = "inline"
	}
	if header := mime.FormatMediaType(disposition, map[string]string{"filename": CleanFileName(a.Name)}); header != "" {
		c.Set(fiber.HeaderContentDisposition, header)
	} else {
		c.Set(fiber.HeaderContentDisposition, disposition)
	}
	c.Set(fiber.HeaderContentType, served)
	c.Set(fiber.HeaderXContentTypeOptions, "nosniff")
	c.Set(fiber.HeaderCacheControl, "no-store")
	// Opened alone, it runs nothing and reaches nothing of the site. A PDF too: it is only
	// downloaded, never previewed (SPEC §6.6), so a browser that opens it anyway runs no script in it.
	c.Set(fiber.HeaderContentSecurityPolicy, "sandbox")
	return c.SendStream(body)
}

// Attachment godoc
//
//	@Summary		An attachment of my message
//	@Description	The file, streamed from info@ through Graph and kept nowhere (Cache-Control: no-store). Its type is Graph's only when on the allow-list (PNG, JPEG, GIF, WebP, PDF), application/octet-stream otherwise; X-Content-Type-Options: nosniff. inline=1 shows an image in the page (cid: images, preview); a PDF and anything else, and without inline=1, downloads (Content-Disposition: attachment; a PDF is never previewed). Every answer carries Content-Security-Policy: sandbox. The file name loses its bidirectional control characters. Needs an active club address.
//	@Tags			Mail
//	@Produce		application/octet-stream
//	@Security		BearerAuth
//	@Param			id		path		int		true	"Message id"
//	@Param			aid		path		string	true	"Attachment id (from the message)"
//	@Param			inline	query		int		false	"1: show an image in the page"	Enums(1)
//	@Success		200		{file}		file
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem	"mail.no_active_address"
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found, mail.attachment_not_found"
//	@Failure		503		{object}	apperrors.Problem
//	@Router			/v1/me/messages/{id}/attachments/{aid} [get]
func (h *Mail) Attachment(c fiber.Ctx) error { return h.attachment(c) }

// PersonAttachment godoc
//
//	@Summary		An attachment of a person's message (DK)
//	@Description	GET /v1/me/messages/{id}/attachments/{aid} of a person, for DK. Written to the audit log before it is served (mail.attachment_opened). Needs skymail:read.
//	@Tags			People
//	@Produce		application/octet-stream
//	@Security		BearerAuth
//	@Param			sub		path		string	true	"The person's Keycloak subject"
//	@Param			id		path		int		true	"Message id"
//	@Param			aid		path		string	true	"Attachment id"
//	@Param			inline	query		int		false	"1: show an image in the page"	Enums(1)
//	@Success		200		{file}		file
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found, mail.attachment_not_found, mail.person_not_found"
//	@Failure		503		{object}	apperrors.Problem
//	@Router			/v1/people/{sub}/messages/{id}/attachments/{aid} [get]
func (h *Mail) PersonAttachment(c fiber.Ctx) error { return h.attachment(c) }

func (h *Mail) remoteImage(c fiber.Ctx) error {
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	id, err := pathID(c, "id")
	if err != nil {
		return err
	}
	n, err := strconv.Atoi(c.Params("n"))
	if err != nil || n < 0 || n >= mailhtml.MaxRemoteImages {
		return errImageUnavailable
	}
	m, err := h.store.Message(c.Context(), scope, id)
	if err != nil {
		return err
	}
	if h.graph == nil || h.images == nil {
		return errImageUnavailable
	}
	urls, ok := h.remote.get(m.GraphID(), h.now())
	if !ok {
		body, err := h.graph.MessageBody(c.Context(), h.mailbox, m.GraphID())
		switch {
		case errors.Is(err, graph.ErrGone), errors.Is(err, graph.ErrTooLarge):
			return errImageUnavailable
		case err != nil:
			return graphUnavailable(c.Context(), err)
		}
		if strings.EqualFold(body.ContentType, "html") {
			urls = mailhtml.RemoteImages(body.Content)
		}
		h.remote.put(m.GraphID(), urls, h.now())
	}
	if n >= len(urls) {
		return errImageUnavailable
	}
	if err := h.opened(c, scope, mail.AuditRemoteImageOpened, "message:"+strconv.FormatInt(id, 10), map[string]any{"image": n}); err != nil {
		return err
	}
	img, err := h.images.Fetch(c.Context(), urls[n])
	if err != nil {
		return errImageUnavailable
	}
	c.Set(fiber.HeaderContentType, img.ContentType)
	c.Set(fiber.HeaderXContentTypeOptions, "nosniff")
	c.Set(fiber.HeaderContentSecurityPolicy, "sandbox")
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Send(img.Data)
}

// RemoteImage godoc
//
//	@Summary		A remote image of my message, through SkyMail
//	@Description	The nth remote image of the message's body (remote_images), fetched by SkyMail: the sender's server sees SkyMail, not the reader. Only addresses the message itself names are fetched; only the public internet on ports 80 and 443, no cookie or referrer; only PNG, JPEG, GIF or WebP by its bytes, at most 5 MB. Anything else is 404 mail.image_unavailable. Needs an active club address.
//	@Tags			Mail
//	@Produce		image/png
//	@Security		BearerAuth
//	@Param			id	path		int	true	"Message id"
//	@Param			n	path		int	true	"The image's number, from 0"
//	@Success		200	{file}		file
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem	"mail.no_active_address"
//	@Failure		404	{object}	apperrors.Problem	"mail.not_found, mail.image_unavailable"
//	@Router			/v1/me/messages/{id}/remote-images/{n} [get]
func (h *Mail) RemoteImage(c fiber.Ctx) error { return h.remoteImage(c) }

// PersonRemoteImage godoc
//
//	@Summary		A remote image of a person's message (DK)
//	@Description	GET /v1/me/messages/{id}/remote-images/{n} of a person, for DK. Written to the audit log before it is fetched (mail.remote_image_opened). Needs skymail:read.
//	@Tags			People
//	@Produce		image/png
//	@Security		BearerAuth
//	@Param			sub	path		string	true	"The person's Keycloak subject"
//	@Param			id	path		int		true	"Message id"
//	@Param			n	path		int		true	"The image's number, from 0"
//	@Success		200	{file}		file
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		404	{object}	apperrors.Problem	"mail.not_found, mail.image_unavailable, mail.person_not_found"
//	@Router			/v1/people/{sub}/messages/{id}/remote-images/{n} [get]
func (h *Mail) PersonRemoteImage(c fiber.Ctx) error { return h.remoteImage(c) }

// SetState godoc
//
//	@Summary		Change my state of a message
//	@Description	read, unread, star, unstar, archive, unarchive, trash (out of every view but the trash), restore (back from the trash). The state is the caller's own; info@'s own state in Exchange never changes. A message the caller sees only; a hidden one (trash emptied) cannot be restored. Answers the message as it now is. The view is the caller's own: a DK member with an address changes it as anyone (DK is read-only on someone else's view: every write under /v1/people is 403). Needs an active club address.
//	@Tags			Mail
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id		path		int		true	"Message id"
//	@Param			action	path		string	true	"The change"	Enums(read, unread, star, unstar, archive, unarchive, trash, restore)
//	@Success		200		{object}	mail.Message
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem	"mail.no_active_address"
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found"
//	@Router			/v1/me/messages/{id}/{action} [post]
func (h *Mail) SetState(c fiber.Ctx) error {
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	action := c.Params("action")
	if !mail.ValidAction(action) {
		return apperrors.ErrStatusNotFound
	}
	id, err := pathID(c, "id")
	if err != nil {
		return err
	}
	if _, err := h.store.Change(c.Context(), scope, action, []int64{id}, nil, h.now()); err != nil {
		return err
	}
	m, err := h.store.Message(c.Context(), scope, id)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(m)
}

// BatchRequest changes many messages at once.
type BatchRequest struct {
	Action string `json:"action" enums:"read,unread,star,unstar,archive,unarchive,trash,restore" example:"archive"`
	// Messages, by id.
	MessageIDs []int64 `json:"message_ids"`
	// Conversations: every message the caller sees in each.
	ThreadIDs []int64 `json:"thread_ids"`
}

// BatchResponse is how many messages changed.
type BatchResponse struct {
	Changed int `json:"changed" example:"3"`
}

// Batch godoc
//
//	@Summary		Change my state of many messages
//	@Description	One change (as POST /v1/me/messages/{id}/{action}) for the messages listed and every message the caller sees in the conversations listed, at most 500 ids in all. All or nothing: one the caller does not see (someone else's, hidden, none) is 404 and nothing changes. Needs an active club address.
//	@Tags			Mail
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			body	body		handlers.BatchRequest	true	"The change and the messages"
//	@Success		200		{object}	handlers.BatchResponse
//	@Failure		400		{object}	apperrors.Problem	"mail.bad_batch"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem	"mail.no_active_address"
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found"
//	@Router			/v1/me/messages/batch [post]
func (h *Mail) Batch(c fiber.Ctx) error {
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	var body BatchRequest
	if err := json.Unmarshal(c.Body(), &body); err != nil || !mail.ValidAction(body.Action) {
		return errBadBatch
	}
	n := len(body.MessageIDs) + len(body.ThreadIDs)
	if n == 0 || n > mail.MaxBatch {
		return errBadBatch
	}
	for _, id := range slices.Concat(body.MessageIDs, body.ThreadIDs) {
		if id < 1 {
			return mail.ErrNotFound
		}
	}
	changed, err := h.store.Change(c.Context(), scope, body.Action, body.MessageIDs, body.ThreadIDs, h.now())
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(BatchResponse{Changed: changed})
}

// EmptyTrashResponse is how many messages were hidden.
type EmptyTrashResponse struct {
	Hidden int `json:"hidden" example:"4"`
}

// EmptyTrash godoc
//
//	@Summary		Empty my trash
//	@Description	Hides every message in the caller's trash from their view for good: the message stays in info@ (kept without limit) and in every other view; nothing brings it back. DK still sees it in the person's trash, marked hidden (oversight; each opening is logged). Needs an active club address.
//	@Tags			Mail
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	handlers.EmptyTrashResponse
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem	"mail.no_active_address"
//	@Router			/v1/me/trash/empty [post]
func (h *Mail) EmptyTrash(c fiber.Ctx) error {
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	n, err := h.store.EmptyTrash(c.Context(), scope, h.now())
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(EmptyTrashResponse{Hidden: n})
}

// Counts godoc
//
//	@Summary		My unread counts
//	@Description	The unread conversations of each view: the badges. A message the caller sent is never unread. Needs an active club address.
//	@Tags			Mail
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	mail.Counts
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem	"mail.no_active_address"
//	@Router			/v1/me/counts [get]
func (h *Mail) Counts(c fiber.Ctx) error {
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	if scope.Team {
		counts, err := h.store.TeamCounts(c.Context(), scope)
		if err != nil {
			return err
		}
		noStore(c)
		return c.JSON(counts)
	}
	counts, err := h.store.Counts(c.Context(), scope)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(counts)
}

// People godoc
//
//	@Summary		The people DK may read
//	@Description	Everyone with an active club address, by address (the club e-mail decision: not only YK), with their name ("Ad Soyad") from core. A person core gives no name (being erased, erased) or every person while core does not answer comes without name: the list itself always comes. Choosing one opens their "Benim postalarım" through /v1/people/{sub}/…; a person whose address was released stays readable there. include=former adds, after them, everyone who had a club address and has no active one now (former: true; address is the last one they had, active_until when it stopped being theirs, by address); erased people are never listed. Needs skymail:read.
//	@Tags			People
//	@Produce		json
//	@Security		BearerAuth
//	@Param			include	query		string	false	"former: the people who had a club address too"	Enums(former)
//	@Success		200		{array}		mail.Person
//	@Failure		400		{object}	apperrors.Problem
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Router			/v1/people [get]
func (h *Mail) People(c fiber.Ctx) error {
	include := c.Query("include")
	if include != "" && include != "former" {
		return errBadPeopleQuery
	}
	people, err := h.store.People(c.Context())
	if err != nil {
		return err
	}
	if include == "former" {
		former, err := h.store.FormerPeople(c.Context())
		if err != nil {
			return err
		}
		people = append(people, former...)
	}
	if h.names != nil && len(people) > 0 {
		subs := make([]string, len(people))
		for i, p := range people {
			subs[i] = p.Sub
		}
		names := h.names.Of(c.Context(), subs)
		for i := range people {
			people[i].Name = names[people[i].Sub]
		}
	}
	noStore(c)
	return c.JSON(people)
}

// remoteCache keeps, for a while, the remote image addresses of the bodies
// shown, so each image does not read the body from Graph again. It is
// bounded and lives in memory: a miss reads the body.
type remoteCache struct {
	mu      sync.Mutex
	entries map[string]remoteEntry
}

type remoteEntry struct {
	urls  []string
	until time.Time
}

const (
	remoteCacheSize = 512
	remoteCacheTTL  = 15 * time.Minute
)

func newRemoteCache() *remoteCache { return &remoteCache{entries: map[string]remoteEntry{}} }

func (r *remoteCache) get(key string, now time.Time) ([]string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[key]
	if !ok || now.After(e.until) {
		return nil, false
	}
	return e.urls, true
}

func (r *remoteCache) put(key string, urls []string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.entries) >= remoteCacheSize {
		for k, e := range r.entries {
			if now.After(e.until) {
				delete(r.entries, k)
			}
		}
		for k := range r.entries {
			if len(r.entries) < remoteCacheSize {
				break
			}
			delete(r.entries, k)
		}
	}
	r.entries[key] = remoteEntry{urls: urls, until: now.Add(remoteCacheTTL)}
}
