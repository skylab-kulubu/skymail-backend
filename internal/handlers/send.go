package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"slices"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
)

// MaxSendRequest bounds a send's request: the message's 25 MB of
// attachments and body, with room for the JSON's escaping and the
// multipart framing. Only the routes that take a message with its
// attachments have it (ticket 40); every other request is MaxRequest.
const MaxSendRequest = 32 << 20

// MaxRequest bounds every other request's body: small JSON (a batch of 500
// ids, an address).
const MaxRequest = 1 << 20

// maxMessagePart bounds the JSON of a message: a 1 MB body escaped.
const maxMessagePart = 8 << 20

var (
	errKeyRequired = apperrors.New("mail.idempotency_key_required",
		"Idempotency-Key başlığı gerekli: her ileti için yeni, 1–255 görünür ASCII karakter (ör. bir UUID).", fiber.StatusBadRequest)
	errUnsupportedType = apperrors.New("mail.unsupported_media_type",
		"İstek application/json ya da multipart/form-data olmalı.", fiber.StatusUnsupportedMediaType)
	errBadSendsQuery = apperrors.New("mail.bad_query",
		"state is a comma-separated list of sending, sent, unknown, failed, confirmed, from_mismatch; page from 1, page_size 1 to 100.", fiber.StatusBadRequest)
)

// Send serves sending from "Benim postalarım" (tickets 15 and 16, SPEC
// §7.1): a new message, a reply, a reply to all or a forward from the
// caller's own club address, and the record of their sends.
type Send struct {
	service *send.Service
	// messages are the index: a reply or a forward answers only a message
	// the caller sees.
	messages *mail.Store

	// sending are the people whose send this task is serving: one at a
	// time each (ticket 40), checked before the message is parsed.
	mu      sync.Mutex
	sending map[string]bool
	// drafts: one change of a person's drafts at a time (ticket 17).
	drafts personLocks
}

// NewSend serves service, answering the messages of the index.
func NewSend(service *send.Service, messages *mail.Store) *Send {
	return &Send{service: service, messages: messages, sending: map[string]bool{}}
}

// take marks sub's send as served here; false when one already is.
func (h *Send) take(sub string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sending[sub] {
		return false
	}
	h.sending[sub] = true
	return true
}

// give ends sub's send here.
func (h *Send) give(sub string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.sending, sub)
}

// Create godoc
//
//	@Summary		Send a new message
//	@Description	Sends a new message from info@ as the caller's own active club address: a Graph draft with from written out and SkyMail's send UUID, its attachments (an upload session from 3 MB), then send; no MIME. from must be the caller's active club address as it is (another address, info@ or a function name, a plus tag, a display name: 403 mail.from_not_allowed), and still be theirs and active just before the send (else 403 mail.no_active_address, nothing sent); the From's display name is the caller's own (from the token) and nothing else of the headers is taken (Reply-To, Sender or any other field: 400 mail.bad_message). Subject and names: no line breaks or control characters. An HTML body goes through the reading pane's allow-list (no script, event handler, form or frame; links http, https, mailto; images only remote http/https). Limits: To, Cc and Bcc together 1 to 100 distinct addresses (400 mail.too_many_recipients). Per person (429 mail.rate_limited, params.limit, params.max and Retry-After): 10 send requests a minute (messages_per_minute; the same key again counts too, unless it is still being sent), 300 recipients in any 24 hours (recipients_per_day), 50 MB of bodies and attachments in any 5 minutes as they go to Graph (an attachment under 3 MB in base64, 4/3 of its size), failed tries included (bytes_per_5_minutes, params.max in MB), one send at a time (concurrent_sends: another message while one is being sent, Retry-After 5; when the one sending is only a record, cut off or another task's, Retry-After until it would be marked unknown, at most 11 minutes; the same key again while it is being sent is 409 mail.send_in_progress). The mailbox's, everyone's sends together (429 mail.mailbox_rate_limited, "Kulüp kutusunun gönderim sınırı doldu: …", params.limit, params.max and Retry-After): 25 messages a minute (messages_per_minute), 120 MB in any 5 minutes as they go (bytes_per_5_minutes, params.max in MB), 8000 recipients in any 24 hours (recipients_per_day; the club addresses too), 800 recipients outside yildizskylab.com in any 24 hours (external_recipients_per_day; info@ and the club addresses do not count). Every limit is a setting (SKYMAIL_SEND_*). Attachments and body 25 MB (413 mail.too_large), body 1 MB, 25 attachments; the request's body at most 32 MB (413 before it is read; every other route takes 1 MB); programs and scripts are not sent (400 mail.attachment_blocked: by extension, as Gmail and Exchange Online Protection block them, or by content). Idempotency-Key is required, one per message: the same key with the same message again answers the first send (header Idempotent-Replayed: true) and never sends twice; one that failed passingly (Graph busy or down, a timeout: params.retryable, Retry-After) is tried again by the same request, 30 s after the last try, 3 tries at most, any other failure is only answered again; with another message it is 422 mail.idempotency_key_reused; while the first is still being sent, 409 mail.send_in_progress. Answers 202 with the send's record: sent, or unknown when Graph gave no clear answer (it may have gone out; do not send it again: the reader settles it). The reader later finds the sent copy by its UUID and checks its from: confirmed, or from_mismatch (the alarm; see GET /v1/me/sends). Graph refusing the address (ErrorSendAsDenied): 409 mail.send_as_denied ("Adresin Exchange'te henüz yok."). The request is application/json (a message without attachments, as handlers.SendRequest) or multipart/form-data: a part message (that JSON) and any number of parts attachments (files). Needs an active club address.
//	@Tags			Mail
//	@Accept			json
//	@Accept			mpfd
//	@Produce		json
//	@Security		BearerAuth
//	@Param			Idempotency-Key	header		string					true	"A new key per message (a UUID)"
//	@Param			body			body		handlers.SendRequest	true	"The message (multipart/form-data: this JSON as the part message, the files as parts attachments)"
//	@Success		202				{object}	send.Send
//	@Failure		400				{object}	apperrors.Problem	"mail.bad_message, mail.no_recipients, mail.bad_recipient, mail.too_many_recipients, mail.bad_subject, mail.too_many_attachments, mail.attachment_blocked, mail.bad_attachment, mail.idempotency_key_required"
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem	"mail.no_active_address, mail.from_not_allowed"
//	@Failure		409				{object}	apperrors.Problem	"mail.send_as_denied, mail.send_in_progress"
//	@Failure		413				{object}	apperrors.Problem	"mail.too_large, mail.body_too_large; a request body over 32 MB is refused before it is read"
//	@Failure		415				{object}	apperrors.Problem	"mail.unsupported_media_type"
//	@Failure		422				{object}	apperrors.Problem	"mail.idempotency_key_reused"
//	@Failure		429				{object}	apperrors.Problem	"mail.rate_limited (params.limit messages_per_minute, recipients_per_day, bytes_per_5_minutes, concurrent_sends), mail.mailbox_rate_limited (params.limit messages_per_minute, bytes_per_5_minutes, recipients_per_day, external_recipients_per_day)"
//	@Failure		502				{object}	apperrors.Problem	"mail.send_failed"
//	@Failure		503				{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/me/messages [post]
func (h *Send) Create(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	own, err := h.own(c, scope, sub)
	if err != nil {
		return err
	}
	key := strings.TrimSpace(c.Get("Idempotency-Key"))
	if !send.ValidKey(key) {
		return errKeyRequired
	}
	if !h.service.Available() {
		return apperrors.ErrServiceUnavailable.WithRetryAfter(30)
	}
	// One send at a time per person, taken before the message is parsed: a
	// second one is answered without its multipart parsed, its message
	// prepared or its attachments copied for Graph. Its body is in memory
	// already: fasthttp reads it (up to MaxSendRequest) before the handler.
	if !h.take(sub) {
		return h.service.Busy(c.Context(), sub, key)
	}
	defer h.give(sub)
	m, files, err := readMessage(c)
	if err != nil {
		return err
	}
	p, err := h.prepare(scope, m, files, own)
	if err != nil {
		return err
	}
	caller, _ := middlewares.CallerOf(c)
	rec, replayed, err := h.service.Send(c.Context(), sub, caller.FullName, key, p.Team(send.KindNew, 0))
	if err != nil {
		return err
	}
	if replayed {
		c.Set("Idempotent-Replayed", "true")
	}
	noStore(c)
	return c.Status(fiber.StatusAccepted).JSON(rec)
}

// own is the caller's active club address a send of theirs may be from:
// in their own view, the one that opened it; in the team's (ticket 18),
// the one they have, "" when they have none (they send as info@).
func (h *Send) own(c fiber.Ctx, scope mail.Scope, sub string) (string, error) {
	if !scope.Team {
		return ownAddress(c)
	}
	address, err := h.messages.ActiveAddress(c.Context(), sub)
	if errors.Is(err, mail.ErrNoActiveAddress) {
		return "", nil
	}
	return address, err
}

// responseFrom is what a reply or a forward of orig in scope's view is
// from unless it says (SPEC §7.1: the address the message came to): the
// caller's own address; in the team's, the caller's own active address when
// the message came to it (To or Cc, a plus tag too), info@ otherwise.
func (h *Send) responseFrom(scope mail.Scope, own string, orig graph.Message) string {
	if !scope.Team {
		return own
	}
	if own != "" {
		mailbox := h.service.Mailbox()
		for _, r := range slices.Concat(orig.ToRecipients, orig.CcRecipients) {
			if reader.ClubAddress(mailbox, strings.ToLower(strings.TrimSpace(r.EmailAddress.Address))) == strings.ToLower(own) {
				return own
			}
		}
	}
	return h.service.Mailbox()
}

// prepare checks m and files for a send from scope's view: from the
// caller's own address (own), or in the team's also as info@.
func (h *Send) prepare(scope mail.Scope, m send.Message, files []send.File, own string) (send.Prepared, error) {
	if scope.Team {
		return send.PrepareTeam(m, files, own, h.service.Mailbox(), h.service.Limits())
	}
	return send.Prepare(m, files, own, h.service.Limits())
}

// SendRequest is the message of POST /v1/me/messages (the documentation's
// name for send.Message).
type SendRequest = send.Message

// readMessage reads the message and its attachments: JSON alone, or a
// multipart form with a message part and attachments parts. Anything else
// in it is refused.
func readMessage(c fiber.Ctx) (send.Message, []send.File, error) {
	var m send.Message
	files, err := readParts(c, &m)
	return m, files, err
}

// readParts reads the request's message into m (JSON alone, or a multipart
// form's message part) and its attachments parts. Anything else in it is
// refused.
func readParts(c fiber.Ctx, m any) ([]send.File, error) {
	mediaType, params, err := mime.ParseMediaType(c.Get(fiber.HeaderContentType))
	if err != nil {
		return nil, errUnsupportedType
	}
	switch strings.ToLower(mediaType) {
	case fiber.MIMEApplicationJSON:
		return nil, decodeMessage(c.Body(), m)
	case fiber.MIMEMultipartForm:
	default:
		return nil, errUnsupportedType
	}
	if params["boundary"] == "" {
		return nil, send.ErrBadMessage
	}
	reader := multipart.NewReader(bytes.NewReader(c.Body()), params["boundary"])
	var files []send.File
	seenMessage := false
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, send.ErrBadMessage
		}
		switch part.FormName() {
		case "message":
			if seenMessage {
				return nil, send.ErrBadMessage
			}
			seenMessage = true
			raw, err := io.ReadAll(io.LimitReader(part, maxMessagePart+1))
			if err != nil || len(raw) > maxMessagePart {
				return nil, send.ErrBadMessage
			}
			if err := decodeMessage(raw, m); err != nil {
				return nil, err
			}
		case "attachments":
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
		default:
			return nil, send.ErrBadMessage
		}
	}
	if !seenMessage {
		return nil, send.ErrBadMessage
	}
	return files, nil
}

// decodeMessage reads raw as one message into m: an unknown field or
// anything after it is refused.
func decodeMessage(raw []byte, m any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(m); err != nil {
		return send.ErrBadMessage
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return send.ErrBadMessage
	}
	return nil
}

// List godoc
//
//	@Summary		My sends
//	@Description	The caller's sends, newest first: how each ended (sending, sent, unknown: Graph gave no clear answer and it may have gone out, failed with why, confirmed: the reader found the sent copy from the address asked for, from_mismatch: it found it from another address, the alarm to show for good), counts and sizes, and the sent copy's message id once found. No content. state narrows to some states (from_mismatch for the composer's warning). Needs an active club address.
//	@Tags			Mail
//	@Produce		json
//	@Security		BearerAuth
//	@Param			state		query		string	false	"Comma-separated states"	example(from_mismatch)
//	@Param			page		query		int		false	"Page, from 1"				default(1)
//	@Param			page_size	query		int		false	"Sends per page"			default(50)	maximum(100)
//	@Success		200			{object}	send.SendPage
//	@Failure		400			{object}	apperrors.Problem	"mail.bad_query"
//	@Failure		401			{object}	apperrors.Problem
//	@Failure		403			{object}	apperrors.Problem	"mail.no_active_address"
//	@Router			/v1/me/sends [get]
func (h *Send) List(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	var states []string
	if raw := strings.TrimSpace(c.Query("state")); raw != "" {
		for _, s := range strings.Split(raw, ",") {
			s = strings.TrimSpace(s)
			if !slices.Contains(send.States, s) {
				return errBadSendsQuery
			}
			states = append(states, s)
		}
	}
	page, err := queryInt(c, "page", 1, 1<<20)
	if err != nil {
		return errBadSendsQuery
	}
	size, err := queryInt(c, "page_size", mail.DefaultPageSize, mail.MaxPageSize)
	if err != nil {
		return errBadSendsQuery
	}
	out, err := h.service.Store().List(c.Context(), sub, states, page, size)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}

// Get godoc
//
//	@Summary		One of my sends
//	@Description	A send's record (see GET /v1/me/sends): poll it after a send for the reader's check. Someone else's send is 404 as one that does not exist. Needs an active club address.
//	@Tags			Mail
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		string	true	"The send's id (from POST /v1/me/messages)"
//	@Success		200	{object}	send.Send
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem	"mail.no_active_address"
//	@Failure		404	{object}	apperrors.Problem	"mail.send_not_found"
//	@Router			/v1/me/sends/{id} [get]
func (h *Send) Get(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return send.ErrNotFound
	}
	out, err := h.service.Store().Get(c.Context(), sub, id)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}

// ReplyRequest is the message of a reply, a reply to all or a forward (the
// documentation's name for send.ResponseMessage).
type ReplyRequest = send.ResponseMessage

// The modes of GET /v1/me/messages/{id}/compose, as the routes name them.
var responseKinds = map[string]string{"reply": graph.Reply, "reply-all": graph.ReplyAll, "forward": graph.Forward}

// responseAudit are the kinds of a reply or a forward as the audit log
// names them.
var responseAudit = map[string]string{graph.Reply: send.KindReply, graph.ReplyAll: send.KindReplyAll, graph.Forward: send.KindForward}

var errBadComposeQuery = apperrors.New("mail.bad_query", "mode is reply, reply-all or forward.", fiber.StatusBadRequest)

// Reply godoc
//
//	@Summary		Reply
//	@Description	Replies to a message the caller sees in "Benim postalarım" (an access row of their own; anyone else's, or one that does not exist, is 404 mail.not_found, nothing sent), from their own active club address: Graph's createReply with from written out, Exchange writing In-Reply-To and References (the reply joins the conversation), then the draft set as SkyMail says and sent. A field left out takes its default (GET /v1/me/messages/{id}/compose): from the caller's address; to the original's sender (its Reply-To when it has one; for one's own message, whom it went to), the caller's own address left out, and info@ too unless the message came from it; subject "RE: …". body is the caller's text (HTML through the allow-list, or text); the original goes below it unless quote is false: its header lines written by SkyMail from the original (Kimden, Gönderildi, Kime, Bilgi, Konu; never its Bcc), its body made safe on the server through the same allow-list (no script, event, form or frame; its inline images are not carried; one past 2 MB left out, a line says so). The quote counts in the message's size and the person's and the mailbox's bytes. Only the caller's attachments go (multipart attachments parts): what Graph puts on the draft (the original's inline images) is taken off, and the draft is read again before it is sent: one with an attachment SkyMail did not put on it is not sent (502 mail.send_failed, the draft deleted). Everything else is a new message's (POST /v1/me/messages): Idempotency-Key, the person's and the mailbox's limits, one send at a time, the from check before the send and after it (the reader), the answers and errors. The original no longer in info@: 409 mail.original_gone.
//	@Tags			Mail
//	@Accept			json
//	@Accept			mpfd
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id				path		int						true	"The message's id"
//	@Param			Idempotency-Key	header		string					true	"A new key per message (a UUID)"
//	@Param			body			body		handlers.ReplyRequest	true	"The reply (multipart/form-data: this JSON as the part message, the files as parts attachments)"
//	@Success		202				{object}	send.Send
//	@Failure		400				{object}	apperrors.Problem	"mail.bad_message, mail.no_recipients, mail.bad_recipient, mail.too_many_recipients, mail.bad_subject, mail.too_many_attachments, mail.attachment_blocked, mail.bad_attachment, mail.idempotency_key_required"
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem	"mail.no_active_address, mail.from_not_allowed"
//	@Failure		404				{object}	apperrors.Problem	"mail.not_found"
//	@Failure		409				{object}	apperrors.Problem	"mail.send_as_denied, mail.send_in_progress, mail.original_gone"
//	@Failure		413				{object}	apperrors.Problem	"mail.too_large, mail.body_too_large"
//	@Failure		415				{object}	apperrors.Problem	"mail.unsupported_media_type"
//	@Failure		422				{object}	apperrors.Problem	"mail.idempotency_key_reused"
//	@Failure		429				{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Failure		502				{object}	apperrors.Problem	"mail.send_failed"
//	@Failure		503				{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/me/messages/{id}/reply [post]
func (h *Send) Reply(c fiber.Ctx) error { return h.respond(c, graph.Reply) }

// ReplyAll godoc
//
//	@Summary		Reply to all
//	@Description	As the reply (POST /v1/me/messages/{id}/reply), through Graph's createReplyAll: by default to the original's sender (its Reply-To when it has one) and its To, cc its Cc; the caller's own address and info@ left out (plus tags too; info@ stays when the message came from it), the other club addresses kept (they are people of the conversation). The lists the request gives are used as they are.
//	@Tags			Mail
//	@Accept			json
//	@Accept			mpfd
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id				path		int						true	"The message's id"
//	@Param			Idempotency-Key	header		string					true	"A new key per message (a UUID)"
//	@Param			body			body		handlers.ReplyRequest	true	"The reply (multipart/form-data: this JSON as the part message, the files as parts attachments)"
//	@Success		202				{object}	send.Send
//	@Failure		400				{object}	apperrors.Problem	"as the reply"
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem	"mail.no_active_address, mail.from_not_allowed"
//	@Failure		404				{object}	apperrors.Problem	"mail.not_found"
//	@Failure		409				{object}	apperrors.Problem	"mail.send_as_denied, mail.send_in_progress, mail.original_gone"
//	@Failure		413				{object}	apperrors.Problem	"mail.too_large, mail.body_too_large"
//	@Failure		415				{object}	apperrors.Problem	"mail.unsupported_media_type"
//	@Failure		422				{object}	apperrors.Problem	"mail.idempotency_key_reused"
//	@Failure		429				{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Failure		502				{object}	apperrors.Problem	"mail.send_failed"
//	@Failure		503				{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/me/messages/{id}/reply-all [post]
func (h *Send) ReplyAll(c fiber.Ctx) error { return h.respond(c, graph.ReplyAll) }

// Forward godoc
//
//	@Summary		Forward
//	@Description	As the reply (POST /v1/me/messages/{id}/reply), through Graph's createForward: to whom the request says (no default: 400 mail.no_recipients), subject "FW: …", the original quoted below the text. The original's attachments are carried again, never as Graph copies them: original_attachments names the ones to carry (GET /v1/me/messages/{id}: attachments[].id; left out, every one but the inline images), each read from info@ and checked as a new attachment (programs and scripts by name and by content: 400 mail.attachment_blocked, params.attachment_id when the name says so; a missing one or one that is not a file 400 mail.bad_attachment), within the message's 25 MB and 25 attachments with the caller's own.
//	@Tags			Mail
//	@Accept			json
//	@Accept			mpfd
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id				path		int						true	"The message's id"
//	@Param			Idempotency-Key	header		string					true	"A new key per message (a UUID)"
//	@Param			body			body		handlers.ReplyRequest	true	"The forward (multipart/form-data: this JSON as the part message, the files as parts attachments)"
//	@Success		202				{object}	send.Send
//	@Failure		400				{object}	apperrors.Problem	"as the reply; mail.attachment_blocked, mail.bad_attachment (params.attachment_id)"
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem	"mail.no_active_address, mail.from_not_allowed"
//	@Failure		404				{object}	apperrors.Problem	"mail.not_found"
//	@Failure		409				{object}	apperrors.Problem	"mail.send_as_denied, mail.send_in_progress, mail.original_gone"
//	@Failure		413				{object}	apperrors.Problem	"mail.too_large, mail.body_too_large"
//	@Failure		415				{object}	apperrors.Problem	"mail.unsupported_media_type"
//	@Failure		422				{object}	apperrors.Problem	"mail.idempotency_key_reused"
//	@Failure		429				{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Failure		502				{object}	apperrors.Problem	"mail.send_failed"
//	@Failure		503				{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/me/messages/{id}/forward [post]
func (h *Send) Forward(c fiber.Ctx) error { return h.respond(c, graph.Forward) }

// respond serves a reply, a reply to all or a forward (kind) of the
// message in the path.
func (h *Send) respond(c fiber.Ctx, kind string) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	own, err := h.own(c, scope, sub)
	if err != nil {
		return err
	}
	id, err := pathID(c, "id")
	if err != nil {
		return err
	}
	key := strings.TrimSpace(c.Get("Idempotency-Key"))
	if !send.ValidKey(key) {
		return errKeyRequired
	}
	if !h.service.Available() {
		return apperrors.ErrServiceUnavailable.WithRetryAfter(30)
	}
	if !h.take(sub) {
		return h.service.Busy(c.Context(), sub, key)
	}
	defer h.give(sub)
	// Only a message the caller sees: anyone else's is one that does not
	// exist.
	m, err := h.messages.Message(c.Context(), scope, id)
	if err != nil {
		return err
	}
	var rm send.ResponseMessage
	files, err := readParts(c, &rm)
	if err != nil {
		return err
	}
	if rm.OriginalAttachments != nil && kind != graph.Forward {
		return send.ErrBadMessage
	}
	quote := rm.Quote == nil || *rm.Quote
	orig, attachments, body, err := h.service.Original(c.Context(), m.GraphID(), kind == graph.Forward, quote)
	if err != nil {
		return err
	}
	from := h.responseFrom(scope, own, orig)
	to, cc, subject := send.Defaults(kind, orig, from, h.service.Mailbox())
	p, err := h.prepare(scope, rm.Merge(send.Compose{From: from, To: to, Cc: cc, Subject: subject}), files, own)
	if err != nil {
		return err
	}
	r := send.Response{Kind: kind, Original: m.GraphID(), Quote: quote}
	if p, r, err = send.WithQuote(p, r, orig, body); err != nil {
		return err
	}
	if kind == graph.Forward {
		if p, r.Carried, err = send.Carry(p, attachments, rm.OriginalAttachments); err != nil {
			return err
		}
	}
	caller, _ := middlewares.CallerOf(c)
	rec, replayed, err := h.service.Respond(c.Context(), sub, caller.FullName, key, p.For(r).Team(responseAudit[kind], id), r)
	if err != nil {
		return err
	}
	if replayed {
		c.Set("Idempotent-Replayed", "true")
	}
	noStore(c)
	return c.Status(fiber.StatusAccepted).JSON(rec)
}

// Compose godoc
//
//	@Summary		What a reply or a forward is sent with
//	@Description	The defaults of a reply (mode reply), a reply to all (reply-all) or a forward (forward) of a message the caller sees (anyone else's: 404 mail.not_found): what POST /v1/me/messages/{id}/{mode} sends with for what its request leaves out. from the caller's own address; to and cc as the reply routes say (the original's Reply-To read from info@); the subject with "RE: " or "FW: "; for a forward the attachments it carries by default (the original's file attachments but the inline images). The composer shows these to the person; the original itself is GET /v1/me/messages/{id}. Nothing is written. info@ no longer has it: 409 mail.original_gone.
//	@Tags			Mail
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id		path		int		true	"The message's id"
//	@Param			mode	query		string	true	"reply, reply-all or forward"	Enums(reply, reply-all, forward)
//	@Success		200		{object}	send.Compose
//	@Failure		400		{object}	apperrors.Problem	"mail.bad_query"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem	"mail.no_active_address"
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found"
//	@Failure		409		{object}	apperrors.Problem	"mail.original_gone"
//	@Failure		503		{object}	apperrors.Problem	"server.service_unavailable"
//	@Router			/v1/me/messages/{id}/compose [get]
func (h *Send) Compose(c fiber.Ctx) error {
	scope, err := scopeOf(c)
	if err != nil {
		return err
	}
	sub, err := actor(c)
	if err != nil {
		return err
	}
	own, err := h.own(c, scope, sub)
	if err != nil {
		return err
	}
	id, err := pathID(c, "id")
	if err != nil {
		return err
	}
	kind, ok := responseKinds[c.Query("mode")]
	if !ok {
		return errBadComposeQuery
	}
	m, err := h.messages.Message(c.Context(), scope, id)
	if err != nil {
		return err
	}
	orig, attachments, _, err := h.service.Original(c.Context(), m.GraphID(), kind == graph.Forward, false)
	if err != nil {
		return err
	}
	from := h.responseFrom(scope, own, orig)
	out := send.Compose{From: from, Attachments: []send.CarriedAttachment{}}
	out.To, out.Cc, out.Subject = send.Defaults(kind, orig, from, h.service.Mailbox())
	if kind == graph.Forward {
		out.Attachments = send.Carryable(attachments)
	}
	noStore(c)
	return c.JSON(out)
}
