package handlers

import (
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
)

var errBadReassignmentFilter = apperrors.New("mail.bad_reassignment_filter",
	"from_sub and to_sub are Keycloak subjects; state is open or revoked; limit is 1 to 100.", fiber.StatusBadRequest)

// defaultReassignments is a list's size when none is asked.
const defaultReassignments = 50

// Reassignments godoc
//
//	@Summary		List the reassignments
//	@Description	The leavers' mail given to successors (POST /v1/team/reassign), newest first: from_sub keeps one leaver's, to_sub one successor's, state=open the ones not taken back (revoked the others); at most limit (1–100, default 50). Each says how many messages it still gives. When a leaver takes their address back (it is theirs, pending or active, again), an open reassignment of theirs is the one to offer taking back (POST /v1/team/reassign/{id}/revoke): the Adresler screen asks for state=open once and matches from_sub with the owners. Needs skymail:manage (YK), skymail:addresses (YK, ADMIN) or skymail:read (DK, read-only).
//	@Tags			Team
//	@Produce		json
//	@Security		BearerAuth
//	@Param			from_sub	query		string	false	"The leaver"
//	@Param			to_sub		query		string	false	"The successor"
//	@Param			state		query		string	false	"open or revoked"	Enums(open, revoked)
//	@Param			limit		query		int		false	"1 to 100"			default(50)
//	@Success		200			{array}		mail.ReassignmentRecord
//	@Failure		400			{object}	apperrors.Problem	"mail.bad_reassignment_filter"
//	@Failure		401			{object}	apperrors.Problem
//	@Failure		403			{object}	apperrors.Problem
//	@Router			/v1/team/reassignments [get]
func (h *Mail) Reassignments(c fiber.Ctx) error {
	f := mail.ReassignmentFilter{Limit: defaultReassignments}
	subject := func(key string, into *string) bool {
		raw := strings.TrimSpace(c.Query(key))
		if raw == "" {
			return true
		}
		id, err := uuid.Parse(raw)
		if err != nil {
			return false
		}
		*into = id.String()
		return true
	}
	if !subject("from_sub", &f.FromSub) || !subject("to_sub", &f.ToSub) {
		return errBadReassignmentFilter
	}
	switch state := c.Query("state"); state {
	case "", mail.ReassignmentsOpen, mail.ReassignmentsRevoked:
		f.State = state
	default:
		return errBadReassignmentFilter
	}
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || strconv.Itoa(n) != raw || n < 1 || n > mail.MaxReassignments {
			return errBadReassignmentFilter
		}
		f.Limit = n
	}
	list, err := h.store.Reassignments(c.Context(), f)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(list)
}
