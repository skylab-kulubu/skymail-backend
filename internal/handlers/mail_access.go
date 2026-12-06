package handlers

import (
	"slices"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
)

// accessActions are the audit log's lines of DK reading someone else's
// mail (SPEC §4: who, when, which message): opening a conversation, a
// message, an attachment, a remote image or a draft, listing a view or its
// drafts, searching it. Nothing else of the log is shown.
var accessActions = []string{
	mail.AuditThreadOpened,
	mail.AuditMessageOpened,
	mail.AuditAttachmentOpened,
	mail.AuditRemoteImageOpened,
	mail.AuditThreadsListed,
	mail.AuditSearched,
	send.AuditDraftsListed,
	send.AuditDraftOpened,
}

// MailAccess godoc
//
//	@Summary		DK's reading of others' mail
//	@Description	The audit log's lines of DK reading someone else's mail (SPEC §4: who, when, which message), newest first: an address holder's "Benim postalarım" (box person, whose in person_sub) or "info@ / Sahipsiz" (box team). Each line is one conversation, message, attachment, remote image or draft opened (its id), or one list or search (details: the folder, the page, the filters and the text searched for), with who read it and when. Names ("Ad Soyad") from core, left out when core gives none. Never the mail's content; a person's own reading and YK's of the team box are not logged. Pages of page_size (1–100, default 50); has_more says a next page follows. Needs skymail:manage (YK) or skymail:read (DK).
//	@Tags			Audit
//	@Produce		json
//	@Security		BearerAuth
//	@Param			page		query		int	false	"Page, from 1"		default(1)
//	@Param			page_size	query		int	false	"Lines per page"	default(50)	maximum(100)
//	@Success		200			{object}	mail.AccessPage
//	@Failure		400			{object}	apperrors.Problem	"mail.bad_query"
//	@Failure		401			{object}	apperrors.Problem
//	@Failure		403			{object}	apperrors.Problem
//	@Router			/v1/audit/mail-access [get]
func (h *Mail) MailAccess(c fiber.Ctx) error {
	page, err := queryInt(c, "page", 1, 1<<20)
	if err != nil {
		return err
	}
	size, err := queryInt(c, "page_size", mail.DefaultPageSize, mail.MaxAccessPage)
	if err != nil {
		return err
	}
	out, err := h.store.MailAccess(c.Context(), accessActions, page, size)
	if err != nil {
		return err
	}
	if h.names != nil && len(out.Items) > 0 {
		subs := []string{}
		for _, a := range out.Items {
			for _, sub := range []string{a.ActorSub, a.PersonSub} {
				if sub != "" && !slices.Contains(subs, sub) {
					subs = append(subs, sub)
				}
			}
		}
		names := h.names.Of(c.Context(), subs)
		for i := range out.Items {
			out.Items[i].ActorName = names[out.Items[i].ActorSub]
			if out.Items[i].PersonSub != "" {
				out.Items[i].PersonName = names[out.Items[i].PersonSub]
			}
		}
	}
	noStore(c)
	return c.JSON(out)
}
