package handlers

import "github.com/gofiber/fiber/v3"

// The team's drafts, "info@ / Sahipsiz"'s (ticket 41, SPEC §7.3, §8): every
// YK member (skymail:manage) sees, saves, sends and deletes every one; a
// save names the revision it changes (two members' windows: 409
// mail.draft_changed), updated_by says who changed it last. From info@ by
// default (a reply's: the address the message came to, SPEC §7.1) or the
// maker's own active club address. What a save uploads counts against the
// saver's bytes and the mailbox's; a send is a send from the team's
// mailbox (the sender's limits, as info@ the audit log). DK (skymail:read)
// reads them without their Bcc, each list and opening written to the audit
// log.

// TeamCreateDraft godoc
//
//	@Summary		New draft of the team's
//	@Description	As POST /v1/me/drafts, a draft of "info@ / Sahipsiz" (ticket 41): every YK member sees and changes it. from is info@ (the default; the From then carries no person's name) or the caller's own active club address (anything else: 403 mail.from_not_allowed); it is set when the draft is made. answers makes it a reply, a reply to all or a forward of a message the team sees (anyone else's: 404 mail.not_found), from the address it came to by default (the caller's own when it came to it, else info@), with the defaults of GET /v1/team/messages/{id}/compose. What it uploads counts against the caller's bytes of 5 minutes and the mailbox's. The team has 200 drafts at most (409 mail.too_many_drafts; counted with the insert, in every task). Needs skymail:manage (DK: 403).
//	@Tags			Team
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			body	body		send.DraftRequest	true	"What the draft says (revision and quote are a save's)"
//	@Success		201		{object}	send.DraftDetail
//	@Failure		400		{object}	apperrors.Problem	"mail.bad_message, mail.bad_recipient, mail.too_many_recipients, mail.bad_subject, mail.attachment_blocked, mail.bad_attachment"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem	"mail.from_not_allowed"
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found"
//	@Failure		409		{object}	apperrors.Problem	"mail.too_many_drafts, mail.original_gone"
//	@Failure		413		{object}	apperrors.Problem	"mail.too_large, mail.body_too_large"
//	@Failure		415		{object}	apperrors.Problem	"mail.unsupported_media_type"
//	@Failure		429		{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Failure		502		{object}	apperrors.Problem	"mail.draft_failed"
//	@Failure		503		{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/team/drafts [post]
func (h *Send) TeamCreateDraft(c fiber.Ctx) error { return h.CreateDraft(c) }

// TeamDrafts godoc
//
//	@Summary		The team's drafts
//	@Description	Every draft of "info@ / Sahipsiz", the latest saved first, as GET /v1/me/drafts: what each says but its body, updated_by the YK member who changed it last. A draft whose send may have gone out is no longer one. Needs skymail:manage, or skymail:read (DK: read-only, bcc always empty; each list written to the audit log first, mail.drafts_listed).
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			page		query		int	false	"Page, from 1"		default(1)
//	@Param			page_size	query		int	false	"Drafts per page"	default(50)	maximum(100)
//	@Success		200			{object}	send.DraftPage
//	@Failure		400			{object}	apperrors.Problem	"mail.bad_query"
//	@Failure		401			{object}	apperrors.Problem
//	@Failure		403			{object}	apperrors.Problem
//	@Router			/v1/team/drafts [get]
func (h *Send) TeamDrafts(c fiber.Ctx) error { return h.Drafts(c) }

// TeamDraft godoc
//
//	@Summary		One of the team's drafts
//	@Description	A draft of "info@ / Sahipsiz", opened, as GET /v1/me/drafts/{id}: what it says, its body (made safe) and its attachments, from info@. A person's draft, or one that was sent, is 404 mail.draft_not_found. Needs skymail:manage, or skymail:read (DK: read-only, bcc empty; written to the audit log before it is served, mail.draft_opened).
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		int	true	"The draft's id"
//	@Success		200	{object}	send.DraftDetail
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		404	{object}	apperrors.Problem	"mail.draft_not_found"
//	@Failure		503	{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/team/drafts/{id} [get]
func (h *Send) TeamDraft(c fiber.Ctx) error { return h.Draft(c) }

// TeamSaveDraft godoc
//
//	@Summary		Save a draft of the team's
//	@Description	As PATCH /v1/me/drafts/{id}, for any YK member, but revision is required (400 mail.revision_required): another member may have it open, and a save of an older revision is 409 mail.draft_changed (params.revision the draft's; open it again). Changes of one team's draft (saves, attachments, sends, deletes) run one at a time in every task of SkyMail (a lock in the database; 409 mail.draft_busy after 10 s), and a save is written only while no send of it may have gone. from cannot change (400 mail.bad_message): another member's save keeps the address it was made from. What it uploads counts against the caller's bytes of 5 minutes and the mailbox's. Answers the draft, one revision on, updated_by the caller. Needs skymail:manage.
//	@Tags			Team
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id		path		int					true	"The draft's id"
//	@Param			body	body		send.DraftRequest	true	"What changes and the revision it changes (answers is a new draft's)"
//	@Success		200		{object}	send.Draft
//	@Failure		400		{object}	apperrors.Problem	"mail.revision_required, mail.bad_message, mail.bad_recipient, mail.too_many_recipients, mail.bad_subject"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"mail.draft_not_found"
//	@Failure		409		{object}	apperrors.Problem	"mail.draft_changed, mail.draft_busy"
//	@Failure		413		{object}	apperrors.Problem	"mail.too_large, mail.body_too_large"
//	@Failure		415		{object}	apperrors.Problem	"mail.unsupported_media_type"
//	@Failure		429		{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Failure		502		{object}	apperrors.Problem	"mail.draft_failed"
//	@Failure		503		{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/team/drafts/{id} [patch]
func (h *Send) TeamSaveDraft(c fiber.Ctx) error { return h.SaveDraft(c) }

// TeamAddDraftAttachments godoc
//
//	@Summary		Add attachments to a draft of the team's
//	@Description	As POST /v1/me/drafts/{id}/attachments, for any YK member; what they upload counts against the caller's bytes of 5 minutes and the mailbox's. Answers the draft (one revision on, updated_by the caller) with its attachments. Needs skymail:manage.
//	@Tags			Team
//	@Accept			mpfd
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id			path		int		true	"The draft's id"
//	@Param			attachments	formData	file	true	"The files (one part each)"
//	@Success		200			{object}	send.DraftDetail
//	@Failure		400			{object}	apperrors.Problem	"mail.bad_message, mail.too_many_attachments, mail.attachment_blocked, mail.bad_attachment"
//	@Failure		401			{object}	apperrors.Problem
//	@Failure		403			{object}	apperrors.Problem
//	@Failure		404			{object}	apperrors.Problem	"mail.draft_not_found"
//	@Failure		409			{object}	apperrors.Problem	"mail.draft_changed, mail.draft_busy"
//	@Failure		413			{object}	apperrors.Problem	"mail.too_large"
//	@Failure		415			{object}	apperrors.Problem	"mail.unsupported_media_type"
//	@Failure		429			{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Failure		502			{object}	apperrors.Problem	"mail.draft_failed"
//	@Failure		503			{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/team/drafts/{id}/attachments [post]
func (h *Send) TeamAddDraftAttachments(c fiber.Ctx) error { return h.AddDraftAttachments(c) }

// TeamRemoveDraftAttachment godoc
//
//	@Summary		Take an attachment off a draft of the team's
//	@Description	As DELETE /v1/me/drafts/{id}/attachments/{aid}, for any YK member. Needs skymail:manage.
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		int		true	"The draft's id"
//	@Param			aid	path		string	true	"The attachment's id (attachments[].id)"
//	@Success		200	{object}	send.DraftDetail
//	@Failure		400	{object}	apperrors.Problem	"mail.bad_attachment"
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		404	{object}	apperrors.Problem	"mail.draft_not_found"
//	@Failure		409	{object}	apperrors.Problem	"mail.draft_changed, mail.draft_busy"
//	@Failure		502	{object}	apperrors.Problem	"mail.draft_failed"
//	@Failure		503	{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/team/drafts/{id}/attachments/{aid} [delete]
func (h *Send) TeamRemoveDraftAttachment(c fiber.Ctx) error { return h.RemoveDraftAttachment(c) }

// TeamSendDraft godoc
//
//	@Summary		Send a draft of the team's
//	@Description	As POST /v1/me/drafts/{id}/send, by any YK member, as a send from the team's mailbox (POST /v1/team/messages): revision is required (400 mail.revision_required), the revision the sender saw: another member saved it since, 409 mail.draft_changed (params.revision); the draft is marked the send's only while it is still that revision and no other send of it may have gone (else the send fails, nothing sent: 409 mail.draft_changed). What info@ has is checked again: its from must be the draft's (changed or missing there: 409 mail.draft_changed), its from info@ or the sender's own active club address (a draft made from another member's address: 403 mail.from_not_allowed; only they send it), the sender's own limits and the mailbox's, the draft marked the send's before Graph is asked. A send as info@ is written to the audit log (mail.team_sent: kind, the message it answers, draft_id; no content, no recipient). Poll it with GET /v1/team/sends/{id}. A reply's or a forward's draft with a quote gets the original quoted below its body just before the send, as the team sees it now (ticket 24: 409 mail.original_gone when it is gone, 413 mail.too_large past 25 MB; taken off again when the send fails). A draft whose send failed stays a draft; one whose send may have gone out is no longer one (never changed, never deleted). Needs skymail:manage.
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id				path		int		true	"The draft's id"
//	@Param			Idempotency-Key	header		string	true	"A new key per send (a UUID)"
//	@Param			revision		query		int		true	"The revision the sender saw"
//	@Success		202				{object}	send.Send
//	@Failure		400				{object}	apperrors.Problem	"mail.revision_required, mail.bad_query, mail.no_recipients, mail.too_many_recipients, mail.idempotency_key_required"
//	@Failure		401				{object}	apperrors.Problem
//	@Failure		403				{object}	apperrors.Problem	"mail.from_not_allowed, mail.no_active_address"
//	@Failure		404				{object}	apperrors.Problem	"mail.draft_not_found"
//	@Failure		409				{object}	apperrors.Problem	"mail.draft_changed, mail.send_as_denied, mail.send_in_progress, mail.draft_busy, mail.original_gone"
//	@Failure		413				{object}	apperrors.Problem	"mail.too_large"
//	@Failure		422				{object}	apperrors.Problem	"mail.idempotency_key_reused"
//	@Failure		429				{object}	apperrors.Problem	"mail.rate_limited, mail.mailbox_rate_limited"
//	@Failure		502				{object}	apperrors.Problem	"mail.send_failed"
//	@Failure		503				{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/team/drafts/{id}/send [post]
func (h *Send) TeamSendDraft(c fiber.Ctx) error { return h.SendDraft(c) }

// TeamDeleteDraft godoc
//
//	@Summary		Delete a draft of the team's
//	@Description	As DELETE /v1/me/drafts/{id}, by any YK member: deleted from info@ for good (only while info@ says it is a draft) and written to the audit log (mail.team_draft_deleted: who, when, which draft). revision (optional) is the revision the caller saw: another is 409 mail.draft_changed. One whose send may have gone out is 404 mail.draft_not_found: never deleted. Needs skymail:manage.
//	@Tags			Team
//	@Security		BearerAuth
//	@Param			id			path	int	true	"The draft's id"
//	@Param			revision	query	int	false	"The revision the caller saw"
//	@Success		204
//	@Failure		400	{object}	apperrors.Problem	"mail.bad_query"
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		404	{object}	apperrors.Problem	"mail.draft_not_found"
//	@Failure		409	{object}	apperrors.Problem	"mail.draft_busy, mail.draft_changed"
//	@Failure		502	{object}	apperrors.Problem	"mail.draft_failed"
//	@Failure		503	{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/team/drafts/{id} [delete]
func (h *Send) TeamDeleteDraft(c fiber.Ctx) error { return h.DeleteDraft(c) }
