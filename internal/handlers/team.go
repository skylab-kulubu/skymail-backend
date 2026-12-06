package handlers

import (
	"encoding/json"
	"slices"
	"strconv"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
)

// The team's mailbox, "info@ / Sahipsiz" (ticket 18, SPEC §6.4, §8): every
// YK member (skymail:manage) reads it, acts in it (one state for all of
// YK), gives its messages to people and sends as info@; DK (skymail:read)
// reads it, each list, search and opening written to the audit log, and
// changes nothing.

var (
	errBadAssignment = apperrors.New("mail.bad_assignment",
		"The body is {\"addresses\": [\"ad.soyad@yildizskylab.com\", ...]}: 1 to 20 addresses.", fiber.StatusBadRequest)
	errBadReassign = apperrors.New("mail.bad_reassignment",
		"The body is {\"from_sub\": \"<leaver's subject>\", \"to_sub\": \"<successor's subject>\"}: two different Keycloak subjects.", fiber.StatusBadRequest)
	// skymail:addresses reads no mail (ADMIN): giving a leaver's mail to
	// oneself would be reading it.
	errReassignToSelf = apperrors.New("mail.reassign_to_self",
		"skymail:addresses gives a leaver's mail to someone else, never to the caller.", fiber.StatusForbidden)
)

// Team opens the team's view: for YK (skymail:manage) to act in, for DK
// (skymail:read) to read. The routes ask for the role.
func (h *Mail) Team(c fiber.Ctx) error {
	caller, ok := middlewares.CallerOf(c)
	if !ok || caller.Subject == "" {
		return apperrors.ErrForbidden
	}
	c.Locals(scopeKey, mail.TeamScope(caller.Subject, slices.Contains(caller.Roles, middlewares.RoleManage)))
	return c.Next()
}

// TeamThreads godoc
//
//	@Summary		The team's conversations
//	@Description	A page of "info@ / Sahipsiz"'s conversations in a view, newest first, as GET /v1/me/threads lists a person's: a conversation is in the view when one of the messages the team sees in it is, its row worked out from those alone. Views: open (default: what came to info@ or to nobody, not given to anyone, archived, junk or in the trash), assigned (given to someone, not archived or trashed), starred, sent (sent as info@), drafts (empty), archive, junk, trash. source narrows to what came to info@ (info: to it, sent as it, or a reply in its conversation) or to nobody (unowned: a Bcc, a released address, no address). assigned_to lists the addresses its messages were given to. The filters of the list apply. The state is the team's, one for all of YK. Needs skymail:manage, or skymail:read (DK: read-only; each list is written to the audit log, mail.threads_listed; messages hidden by emptying the team's trash are listed in its trash, marked hidden).
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			view			query		string	false	"View"	Enums(open, assigned, starred, sent, drafts, archive, junk, trash)	default(open)
//	@Param			source			query		string	false	"Only what came to info@, or to nobody"	Enums(info, unowned)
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
//	@Failure		403				{object}	apperrors.Problem
//	@Router			/v1/team/threads [get]
func (h *Mail) TeamThreads(c fiber.Ctx) error { return h.threads(c) }

// TeamThread godoc
//
//	@Summary		A conversation of the team's
//	@Description	The messages the team sees in the conversation, oldest first, without their bodies, as GET /v1/me/threads/{id}. Each message has its hint (bcc: info@ was a Bcc; released_address: it came to an address nobody had then; info: it came to info@) and assigned_to (whom it was given to); never via, and a Bcc list only to the YK member who sent it through SkyMail. writable: true for YK, false for DK. Opening changes no state. Needs skymail:manage, or skymail:read (DK; written to the audit log, mail.thread_opened).
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		int	true	"Conversation id"
//	@Success		200	{object}	mail.Thread
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		404	{object}	apperrors.Problem	"mail.not_found"
//	@Router			/v1/team/threads/{id} [get]
func (h *Mail) TeamThread(c fiber.Ctx) error { return h.thread(c) }

// TeamMessage godoc
//
//	@Summary		A message of the team's
//	@Description	The message with its body, made safe on the server, as GET /v1/me/messages/{id}; with hint and assigned_to as in the conversation. Opening does not mark it read (POST …/read does, for all of YK). 404 for a message the team does not see. Needs skymail:manage, or skymail:read (DK; written to the audit log before it is served, mail.message_opened).
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		int	true	"Message id"
//	@Success		200	{object}	handlers.MessageDetail
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		404	{object}	apperrors.Problem	"mail.not_found"
//	@Failure		503	{object}	apperrors.Problem
//	@Router			/v1/team/messages/{id} [get]
func (h *Mail) TeamMessage(c fiber.Ctx) error { return h.message(c) }

// TeamAttachment godoc
//
//	@Summary		An attachment of the team's message
//	@Description	As GET /v1/me/messages/{id}/attachments/{aid}, of a message the team sees. Needs skymail:manage, or skymail:read (DK; written to the audit log before it is served, mail.attachment_opened).
//	@Tags			Team
//	@Produce		octet-stream
//	@Security		BearerAuth
//	@Param			id		path		int		true	"Message id"
//	@Param			aid		path		string	true	"Attachment id"
//	@Param			inline	query		int		false	"1: show an image in the page"
//	@Success		200		{file}		file
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found, mail.attachment_not_found"
//	@Failure		503		{object}	apperrors.Problem
//	@Router			/v1/team/messages/{id}/attachments/{aid} [get]
func (h *Mail) TeamAttachment(c fiber.Ctx) error { return h.attachment(c) }

// TeamRemoteImage godoc
//
//	@Summary		A remote image of the team's message, through SkyMail
//	@Description	As GET /v1/me/messages/{id}/remote-images/{n}, of a message the team sees. Needs skymail:manage, or skymail:read (DK; written to the audit log before it is fetched, mail.remote_image_opened).
//	@Tags			Team
//	@Produce		png
//	@Security		BearerAuth
//	@Param			id	path		int	true	"Message id"
//	@Param			n	path		int	true	"Index in remote_images"
//	@Success		200	{file}		file
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		404	{object}	apperrors.Problem	"mail.not_found, mail.image_unavailable"
//	@Router			/v1/team/messages/{id}/remote-images/{n} [get]
func (h *Mail) TeamRemoteImage(c fiber.Ctx) error { return h.remoteImage(c) }

// TeamSearch godoc
//
//	@Summary		Search the team's mail
//	@Description	GET /v1/me/search over "info@ / Sahipsiz": only the messages the team sees; Bcc lists are not searched. Without view every view but junk and the trash; source and the list's filters apply. Needs skymail:manage, or skymail:read (DK; each search written to the audit log first, mail.searched).
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			q				query		string	true	"Text searched for"
//	@Param			view			query		string	false	"Only this view"	Enums(open, assigned, starred, sent, drafts, archive, junk, trash)
//	@Param			source			query		string	false	"Only what came to info@, or to nobody"	Enums(info, unowned)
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
//	@Router			/v1/team/search [get]
func (h *Mail) TeamSearch(c fiber.Ctx) error { return h.search(c) }

// TeamCounts godoc
//
//	@Summary		The team's unread counts
//	@Description	The unread conversations of each of the team's views: the badges. The state is the team's, one for all of YK. Needs skymail:manage or skymail:read.
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	mail.TeamCounts
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Router			/v1/team/counts [get]
func (h *Mail) TeamCounts(c fiber.Ctx) error { return h.Counts(c) }

// TeamSetState godoc
//
//	@Summary		Change the team's state of a message
//	@Description	read, unread, star, unstar, archive, unarchive, trash, restore, as POST /v1/me/messages/{id}/{action}, but the state is the team's: one for all of YK (SPEC §6.4, as Outlook's shared mailbox and Front's team inbox), who changed it last kept. info@'s own state in Exchange never changes. Trashing is written to the audit log (mail.team_trashed: who, when, which message). Needs skymail:manage (DK: 403).
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id		path		int		true	"Message id"
//	@Param			action	path		string	true	"The change"	Enums(read, unread, star, unstar, archive, unarchive, trash, restore)
//	@Success		200		{object}	mail.Message
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found"
//	@Router			/v1/team/messages/{id}/{action} [post]
func (h *Mail) TeamSetState(c fiber.Ctx) error { return h.SetState(c) }

// TeamBatch godoc
//
//	@Summary		Change the team's state of many messages
//	@Description	As POST /v1/me/messages/batch, in the team's view: one change for the messages and conversations listed, at most 500 ids, all or nothing. Each message trashed is written to the audit log. Needs skymail:manage.
//	@Tags			Team
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			body	body		handlers.BatchRequest	true	"The change and the ids"
//	@Success		200		{object}	handlers.BatchResponse
//	@Failure		400		{object}	apperrors.Problem	"mail.bad_batch"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found"
//	@Router			/v1/team/messages/batch [post]
func (h *Mail) TeamBatch(c fiber.Ctx) error { return h.Batch(c) }

// TeamEmptyTrash godoc
//
//	@Summary		Empty the team's trash
//	@Description	Hides every message in the team's trash from the team's view for good, for all of YK (SPEC §6.4): it stays in info@ and in every other view. DK still sees it in the team's trash, marked hidden. Written to the audit log (mail.team_trash_emptied, with the messages). Needs skymail:manage.
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	handlers.EmptyTrashResponse
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Router			/v1/team/trash/empty [post]
func (h *Mail) TeamEmptyTrash(c fiber.Ctx) error { return h.EmptyTrash(c) }

// AssignmentRequest names the active club addresses a message is given to, or
// taken back from.
type AssignmentRequest struct {
	Addresses []string `json:"addresses" example:"kagan.kivanc@yildizskylab.com"`
}

// AssignmentResponse is whom the message is given to now.
type AssignmentResponse struct {
	AssignedTo []mail.Assignee `json:"assigned_to"`
}

func readAssign(c fiber.Ctx) ([]string, error) {
	var body AssignmentRequest
	if err := decodeMessage(c.Body(), &body); err != nil {
		return nil, errBadAssignment
	}
	out := []string{}
	for _, a := range body.Addresses {
		a = mail.NormalizeAddress(a)
		if a == "" || len(a) > 320 {
			return nil, errBadAssignment
		}
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	if len(out) == 0 || len(out) > mail.MaxAssignees {
		return nil, errBadAssignment
	}
	return out, nil
}

// Assign godoc
//
//	@Summary		Give a message of the team's to people
//	@Description	Gives the message to the owners of one or more active club addresses (SPEC §8): it is in their "Benim postalarım" from now on (via assigned, unless they saw it already), a reply to it reaches them too, and the team sees "Atanan: <address>" (assigned_to) and finds it under assigned instead of open. Giving it again to someone who has it changes nothing. All or nothing: an address that is not an active club address (none, pending, released) is 409 mail.assignee_not_active (params.address). Each new assignment is written to the audit log (mail.assigned: who, when, which message, to whom). A message the team does not see: 404. Needs skymail:manage (DK: 403).
//	@Tags			Team
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id		path		int						true	"Message id"
//	@Param			body	body		handlers.AssignmentRequest	true	"The addresses"
//	@Success		200		{object}	handlers.AssignmentResponse
//	@Failure		400		{object}	apperrors.Problem	"mail.bad_assignment"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found"
//	@Failure		409		{object}	apperrors.Problem	"mail.assignee_not_active"
//	@Router			/v1/team/messages/{id}/assign [post]
func (h *Mail) Assign(c fiber.Ctx) error {
	who, err := actor(c)
	if err != nil {
		return err
	}
	id, err := pathID(c, "id")
	if err != nil {
		return err
	}
	addresses, err := readAssign(c)
	if err != nil {
		return err
	}
	list, err := h.store.Assign(c.Context(), who, id, addresses, h.now())
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(AssignmentResponse{AssignedTo: list})
}

// Unassign godoc
//
//	@Summary		Take a message of the team's back
//	@Description	Takes the conversation's assignment back from the addresses: the assignment the message carries, the one it came from when a reply took it over (its origin), and every one replies took over from that origin. The person loses each of those messages from their "Benim postalarım" (with their state of it) unless they see it for another reason (they were a recipient), and later replies no longer reach them. An address it was not given to changes nothing. Each one taken back is written to the audit log (mail.unassigned: origin_message when it was not this message, inherited_messages). A message the team does not see: 404. Needs skymail:manage.
//	@Tags			Team
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id		path		int						true	"Message id"
//	@Param			body	body		handlers.AssignmentRequest	true	"The addresses"
//	@Success		200		{object}	handlers.AssignmentResponse
//	@Failure		400		{object}	apperrors.Problem	"mail.bad_assignment"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"mail.not_found"
//	@Router			/v1/team/messages/{id}/unassign [post]
func (h *Mail) Unassign(c fiber.Ctx) error {
	who, err := actor(c)
	if err != nil {
		return err
	}
	id, err := pathID(c, "id")
	if err != nil {
		return err
	}
	addresses, err := readAssign(c)
	if err != nil {
		return err
	}
	list, err := h.store.Unassign(c.Context(), who, id, addresses)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(AssignmentResponse{AssignedTo: list})
}

// ReassignRequest names a leaver and their successor.
type ReassignRequest struct {
	FromSub string `json:"from_sub" example:"6f1c2b0e-8a52-4a3e-9d0e-1f2a3b4c5d6e"`
	ToSub   string `json:"to_sub" example:"0b7d3c1a-2e4f-4a6b-8c9d-0e1f2a3b4c5d"`
}

// Reassign godoc
//
//	@Summary		Give a leaver's mail to a successor
//	@Description	Gives every message of the leaver's "Benim postalarım" (but what they hid by emptying their trash) to the successor's active address, as the assignments of one reassignment (SPEC §8, §10): the successor reads them in their own "Benim postalarım" (via assigned). The leaver must have had a club address (404 mail.person_not_found) and have none pending or active now (409 mail.person_still_active: their mail is still theirs; release the address first); the successor must have an active one (409 mail.assignee_not_active). The leaver's view stays (DK still reads it). Answers the reassignment's id (POST /v1/team/reassign/{id}/revoke takes it back) and how many messages it gave. Written to the audit log, one line (mail.reassigned, target reassignment:<id>: the leaver, the successor, the messages). Needs skymail:manage or skymail:addresses; with skymail:addresses alone (ADMIN, who reads no mail) the successor is never the caller (403 mail.reassign_to_self).
//	@Tags			Team
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			body	body		handlers.ReassignRequest	true	"The leaver and the successor"
//	@Success		200		{object}	mail.Reassignment
//	@Failure		400		{object}	apperrors.Problem	"mail.bad_reassignment"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem	"mail.reassign_to_self"
//	@Failure		404		{object}	apperrors.Problem	"mail.person_not_found"
//	@Failure		409		{object}	apperrors.Problem	"mail.person_still_active, mail.assignee_not_active"
//	@Router			/v1/team/reassign [post]
func (h *Mail) Reassign(c fiber.Ctx) error {
	who, err := actor(c)
	if err != nil {
		return err
	}
	var body ReassignRequest
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return errBadReassign
	}
	from, err1 := uuid.Parse(body.FromSub)
	to, err2 := uuid.Parse(body.ToSub)
	if err1 != nil || err2 != nil || from == to {
		return errBadReassign
	}
	if caller, _ := middlewares.CallerOf(c); to.String() == who && !slices.Contains(caller.Roles, middlewares.RoleManage) {
		return errReassignToSelf
	}
	out, err := h.store.Reassign(c.Context(), who, from.String(), to.String(), h.now())
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}

// Revoke godoc
//
//	@Summary		Take a leaver's mail back from the successor
//	@Description	Takes back exactly the assignments of the reassignment (POST /v1/team/reassign): the successor no longer sees those messages, unless they see them for another reason (a recipient, another assignment). 404 mail.reassignment_not_found when it does not exist or was revoked already. Written to the audit log (mail.reassignment_revoked, with the messages). Needs skymail:manage or skymail:addresses (ADMIN: gives the mail, reads none of it).
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path	int	true	"Reassignment id"
//	@Success		204
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		404	{object}	apperrors.Problem	"mail.reassignment_not_found"
//	@Router			/v1/team/reassign/{id}/revoke [post]
func (h *Mail) Revoke(c fiber.Ctx) error {
	who, err := actor(c)
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil || id < 1 {
		return mail.ErrReassignmentNotFound
	}
	if err := h.store.Revoke(c.Context(), who, id, h.now()); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}
