package handlers

import "github.com/gofiber/fiber/v3"

// Sending from the team's mailbox (ticket 18, SPEC §7.1, §8): every YK
// member (skymail:manage) sends as info@, the default, or from their own
// active club address. A send as info@ counts against the sender's own
// limits and the mailbox's (as every send), and is written to the audit
// log (mail.team_sent: who, when, which send, what kind and which message
// it answers).

// TeamCreate godoc
//
//	@Summary		Send a new message from the team's mailbox
//	@Description	As POST /v1/me/messages, from "info@ / Sahipsiz": from is info@ (also when left out) or the caller's own active club address; anything else, a plus tag or a display name included, is 403 mail.from_not_allowed. As info@ the From carries no person's name (the mailbox's own shows) and no club address is checked; it needs no address of the caller's. Everything else is a new message's: Idempotency-Key, the caller's own limits (a send as info@ is theirs too) and the mailbox's (429 mail.rate_limited, mail.mailbox_rate_limited), one send at a time, the sizes, the attachments, the from check after the send (the reader). A send as info@ is written to the audit log (mail.team_sent) and its sent copy is in the team's sent view. Poll it with GET /v1/team/sends/{id}. Needs skymail:manage (DK: 403).
//	@Tags			Team
//	@Accept			json
//	@Accept			mpfd
//	@Produce		json
//	@Security		BearerAuth
//	@Param			Idempotency-Key	header		string				true	"One per message: the same key again answers the first send"
//	@Param			message			body		handlers.SendRequest	true	"The message (JSON; in multipart/form-data the part message, with parts attachments)"
//	@Success		202				{object}	send.Send
//	@Failure		400				{object}	apperrors.Problem	"mail.bad_message, mail.no_recipients, mail.bad_recipient, mail.too_many_recipients, mail.bad_subject, mail.too_many_attachments, mail.attachment_blocked, mail.bad_attachment, mail.idempotency_key_required"
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem	"mail.from_not_allowed, mail.no_active_address"
//	@Failure		409				{object}	apperrors.Problem	"mail.send_as_denied, mail.send_in_progress"
//	@Failure		413				{object}	apperrors.Problem	"mail.too_large, mail.body_too_large"
//	@Failure		415				{object}	apperrors.Problem	"mail.unsupported_media_type"
//	@Failure		422				{object}	apperrors.Problem	"mail.idempotency_key_reused"
//	@Failure		429				{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Failure		502				{object}	apperrors.Problem	"mail.send_failed"
//	@Failure		503				{object}	apperrors.Problem	"mail.graph_busy"
//	@Router			/v1/team/messages [post]
func (h *Send) TeamCreate(c fiber.Ctx) error { return h.Create(c) }

// TeamReply godoc
//
//	@Summary		Reply from the team's mailbox
//	@Description	As POST /v1/me/messages/{id}/reply, to a message the team sees (anyone else's or one that does not exist: 404 mail.not_found), from info@ by default (SPEC §7.1: the address it came to) or the caller's own active club address. The defaults leave info@ (and the from) out of the recipients. A reply as info@ is written to the audit log (mail.team_sent, kind reply, the message). Needs skymail:manage.
//	@Tags			Team
//	@Accept			json
//	@Accept			mpfd
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id				path		int						true	"Message id"
//	@Param			Idempotency-Key	header		string					true	"One per message"
//	@Param			message			body		handlers.ReplyRequest	true	"The reply (fields left out take the defaults of GET /v1/team/messages/{id}/compose)"
//	@Success		202				{object}	send.Send
//	@Failure		400				{object}	apperrors.Problem
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem	"mail.from_not_allowed"
//	@Failure		404				{object}	apperrors.Problem	"mail.not_found"
//	@Failure		409				{object}	apperrors.Problem	"mail.original_gone, mail.send_in_progress"
//	@Failure		429				{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Router			/v1/team/messages/{id}/reply [post]
func (h *Send) TeamReply(c fiber.Ctx) error { return h.Reply(c) }

// TeamReplyAll godoc
//
//	@Summary		Reply to all from the team's mailbox
//	@Description	As POST /v1/team/messages/{id}/reply, through Graph's createReplyAll (the defaults of POST /v1/me/messages/{id}/reply-all, info@ left out). Needs skymail:manage.
//	@Tags			Team
//	@Accept			json
//	@Accept			mpfd
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id				path		int						true	"Message id"
//	@Param			Idempotency-Key	header		string					true	"One per message"
//	@Param			message			body		handlers.ReplyRequest	true	"The reply"
//	@Success		202				{object}	send.Send
//	@Failure		400				{object}	apperrors.Problem
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem	"mail.from_not_allowed"
//	@Failure		404				{object}	apperrors.Problem	"mail.not_found"
//	@Failure		429				{object}	apperrors.Problem
//	@Router			/v1/team/messages/{id}/reply-all [post]
func (h *Send) TeamReplyAll(c fiber.Ctx) error { return h.ReplyAll(c) }

// TeamForward godoc
//
//	@Summary		Forward from the team's mailbox
//	@Description	As POST /v1/me/messages/{id}/forward, of a message the team sees, from info@ by default or the caller's own active club address. Needs skymail:manage.
//	@Tags			Team
//	@Accept			json
//	@Accept			mpfd
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id				path		int						true	"Message id"
//	@Param			Idempotency-Key	header		string					true	"One per message"
//	@Param			message			body		handlers.ReplyRequest	true	"The forward (to is required)"
//	@Success		202				{object}	send.Send
//	@Failure		400				{object}	apperrors.Problem	"mail.no_recipients, mail.attachment_blocked, mail.bad_attachment"
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem	"mail.from_not_allowed"
//	@Failure		404				{object}	apperrors.Problem	"mail.not_found"
//	@Failure		429				{object}	apperrors.Problem
//	@Router			/v1/team/messages/{id}/forward [post]
func (h *Send) TeamForward(c fiber.Ctx) error { return h.Forward(c) }

// TeamCompose godoc
//
//	@Summary		What a reply or a forward from the team's mailbox is sent with
//	@Description	As GET /v1/me/messages/{id}/compose, of a message the team sees: from info@, the recipients without info@, the subject, a forward's attachments. Nothing is written. Needs skymail:manage.
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id		path		int		true	"Message id"
//	@Param			mode	query		string	true	"reply, reply-all or forward"	Enums(reply, reply-all, forward)
//	@Success		200		{object}	send.Compose
//	@Failure		400		{object}	apperrors.Problem	"mail.bad_query"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found"
//	@Failure		409		{object}	apperrors.Problem	"mail.original_gone"
//	@Router			/v1/team/messages/{id}/compose [get]
func (h *Send) TeamCompose(c fiber.Ctx) error { return h.Compose(c) }

// TeamSends godoc
//
//	@Summary		My sends, from the team's mailbox
//	@Description	The caller's own sends, as GET /v1/me/sends (as info@ and from their own address alike), for a YK member who may have no address of their own. Never anyone else's. Needs skymail:manage.
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			state		query		string	false	"Comma-separated states"
//	@Param			page		query		int		false	"Page, from 1"	default(1)
//	@Param			page_size	query		int		false	"Sends per page"	default(50)	maximum(100)
//	@Success		200			{object}	send.SendPage
//	@Failure		400			{object}	apperrors.Problem	"mail.bad_query"
//	@Failure		401			{object}	apperrors.Problem
//	@Failure		403			{object}	apperrors.Problem
//	@Router			/v1/team/sends [get]
func (h *Send) TeamSends(c fiber.Ctx) error { return h.List(c) }

// TeamSend godoc
//
//	@Summary		One of my sends, from the team's mailbox
//	@Description	As GET /v1/me/sends/{id}: poll a send made from the team's mailbox. Someone else's is 404. Needs skymail:manage.
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		string	true	"Send id"
//	@Success		200	{object}	send.Send
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		404	{object}	apperrors.Problem	"mail.send_not_found"
//	@Router			/v1/team/sends/{id} [get]
func (h *Send) TeamSend(c fiber.Ctx) error { return h.Get(c) }
