// Package handlers serves SkyMail's /v1 routes.
package handlers

import (
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/membership"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
)

// maxName bounds a name sent for suggestions, in bytes.
const maxName = 200

var (
	errBadState = apperrors.New("address.bad_state_filter",
		"state is a comma-separated list of pending, active, released, available, removed.", fiber.StatusBadRequest)
	errBadAssign = apperrors.New("address.bad_request",
		"The body is {\"address\": \"ad.soyad@yildizskylab.com\", \"owner_sub\": \"<Keycloak subject, a UUID>\"}.", fiber.StatusBadRequest)
	errBadSuggest = apperrors.New("address.bad_suggestion_request",
		"The body is {\"given_name\": \"…\", \"family_name\": \"…\"} (each at most 200 bytes), with an optional owner_sub.", fiber.StatusBadRequest)
	errBadListFilter = apperrors.New("address.bad_filter",
		"in_yk is true or false; release_question is open.", fiber.StatusBadRequest)
	errBadAnswer = apperrors.New("address.bad_answer",
		"The body is {\"answer\": \"release\"} or {\"answer\": \"keep\"}.", fiber.StatusBadRequest)
)

// Addresses serves the club address mapping (SPEC §5).
type Addresses struct {
	store   *addresses.Store
	now     func() time.Time
	members membership.Resolver
	search  MemberSearcher
	yk      YKLister
	names   NameSource
	// searches is each YK member's search budget (GET /v1/members).
	searches searchBudget
}

// NewAddresses serves store; now is the clock (time.Now outside tests).
// Without WithMembers no address is assigned (503).
func NewAddresses(store *addresses.Store, now func() time.Time) *Addresses {
	return &Addresses{store: store, now: now}
}

// WithMembers asks core with members whether a person may be given an
// address (core.Client; nil: nobody may, 503).
func (h *Addresses) WithMembers(members membership.Resolver) *Addresses {
	h.members = members
	return h
}

func actor(c fiber.Ctx) (string, error) {
	caller, ok := middlewares.CallerOf(c)
	if !ok || caller.Subject == "" {
		return "", apperrors.ErrForbidden
	}
	return caller.Subject, nil
}

// pathAddress is the {address} of the path, decoded (a client may send the @
// as %40) and normalized.
func pathAddress(c fiber.Ctx) (string, error) {
	raw, err := url.PathUnescape(c.Params("address"))
	if err != nil {
		return "", addresses.ErrInvalid
	}
	address := addresses.Normalize(raw)
	if err := addresses.Validate(address); err != nil {
		return "", err
	}
	return address, nil
}

func noStore(c fiber.Ctx) {
	c.Set(fiber.HeaderCacheControl, "no-store")
}

// List godoc
//
//	@Summary		List the club addresses
//	@Description	Every club address SkyMail has, by address, with its owner's name ("Ad Soyad", owner_name) as core gives it now (asked with SkyMail's service account, kept 10 minutes in memory, never stored: left out for an owner core gives none, being erased, erased or no longer a Member, and for everyone while core does not answer; the list itself always comes), with what core last said of the owner of a pending or active one (in_yk, owner_erasing, owner_checked_at: at the assignment and every hour), its open release question and, when it is active, how far it is written to the owner's Keycloak account as their Club e-mail (account_sync: synced; pending, "Hesaba yazılıyor"; failed with error_class, e.g. address_taken, "Hesaba yazılamadı: adres başka bir hesapta"; tried again by itself). state keeps the ones in the listed states; in_yk=false the pending and active ones whose owner is not in YK ("YK'da değil"); release_question=open the ones with an open question ("Karar bekleyen"). Needs skymail:manage (YK), skymail:addresses (YK, ADMIN) or skymail:read (DK, read-only).
//	@Tags			Addresses
//	@Produce		json
//	@Security		BearerAuth
//	@Param			state				query		string	false	"Comma-separated states"	example(pending,active)
//	@Param			in_yk				query		bool	false	"true or false"
//	@Param			release_question	query		string	false	"open"	Enums(open)
//	@Success		200					{array}		addresses.Address
//	@Failure		400					{object}	apperrors.Problem	"address.bad_state_filter, address.bad_filter"
//	@Failure		401					{object}	apperrors.Problem
//	@Failure		403					{object}	apperrors.Problem
//	@Router			/v1/addresses [get]
func (h *Addresses) List(c fiber.Ctx) error {
	var f addresses.Filter
	if raw := strings.TrimSpace(c.Query("state")); raw != "" {
		for _, s := range strings.Split(raw, ",") {
			s = strings.TrimSpace(s)
			if !slices.Contains(addresses.States, s) {
				return errBadState
			}
			if !slices.Contains(f.States, s) {
				f.States = append(f.States, s)
			}
		}
	}
	switch raw := c.Query("in_yk"); raw {
	case "":
	case "true", "false":
		inYK := raw == "true"
		f.InYK = &inYK
	default:
		return errBadListFilter
	}
	switch c.Query("release_question") {
	case "":
	case "open":
		f.OpenQuestion = true
	default:
		return errBadListFilter
	}
	list, err := h.store.List(c.Context(), f)
	if err != nil {
		return err
	}
	h.ownerNames(c.Context(), list)
	noStore(c)
	return c.JSON(list)
}

// AssignRequest gives an address to a Member.
type AssignRequest struct {
	// The club address; trimmed and lower-cased.
	Address string `json:"address" example:"kagan.kivanc@yildizskylab.com"`
	// The Member's Keycloak subject.
	OwnerSub string `json:"owner_sub" example:"6f1c2b0e-8a52-4a3e-9d0e-1f2a3b4c5d6e"`
}

// Assign godoc
//
//	@Summary		Assign a club address
//	@Description	Gives the address to a Member (the club e-mail decision: anyone in UYELER whose account is open, in YK or not), as core says now (POST /v1/members/resolve): anyone else is 422 address.not_a_member (params.reason: account_gone, erasing, not_a_member, disabled); when core cannot be asked nothing is assigned: 503 address.membership_unavailable with Retry-After. A new or removed address is pending until a YK member confirms the alias in Exchange; a released or available one is active at once (its alias is still in Exchange), pending if its removal was asked for. A person has at most one pending or active address. A released address is kept 12 months for the person who had it: anyone else gets 409 address.quarantined. Function addresses (info, postmaster, yk, dk …) are 400 address.reserved. When the address becomes active the person is told by SkyNotify. Written to the audit log. Needs skymail:manage or skymail:addresses.
//	@Tags			Addresses
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			body	body		handlers.AssignRequest	true	"Address and person"
//	@Success		201		{object}	addresses.Address
//	@Failure		400		{object}	apperrors.Problem	"address.bad_request, address.invalid, address.reserved"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		409		{object}	apperrors.Problem	"address.taken, address.quarantined (params.quarantine_until), address.owner_has_address (params.address)"
//	@Failure		422		{object}	apperrors.Problem	"address.not_a_member (params.reason)"
//	@Failure		503		{object}	apperrors.Problem	"address.membership_unavailable"
//	@Router			/v1/addresses [post]
func (h *Addresses) Assign(c fiber.Ctx) error {
	who, err := actor(c)
	if err != nil {
		return err
	}
	var body AssignRequest
	if err := json.Unmarshal(c.Body(), &body); err != nil {
		return errBadAssign
	}
	owner, err := uuid.Parse(strings.TrimSpace(body.OwnerSub))
	if err != nil {
		return errBadAssign
	}
	address := addresses.Normalize(body.Address)
	// SkyMail's own refusals first (the address's form, taken, quarantined,
	// the person's other address): core is asked only about an assignment
	// that may happen. The transaction checks them again.
	if owner.String() == addresses.ErasedOwner {
		return addresses.ErrNotAMember.WithParams(map[string]any{"reason": addresses.ReasonAccountGone})
	}
	if err := h.mayAssign(c, address, owner.String()); err != nil {
		return err
	}
	m, err := h.askCore(c, owner.String())
	if err != nil {
		return err
	}
	a, err := h.store.AssignMember(c.Context(), who, address, owner.String(), m, h.now())
	if err != nil {
		return err
	}
	noStore(c)
	return c.Status(fiber.StatusCreated).JSON(a)
}

// mayAssign is whether address may be given to owner as SkyMail's rows
// stand: nil, or the reason not (ErrInvalid, ErrReserved, ErrTaken,
// ErrQuarantined, ErrOwnerHasAddress).
func (h *Addresses) mayAssign(c fiber.Ctx, address, owner string) error {
	if err := addresses.Validate(address); err != nil {
		return err
	}
	rows, err := h.store.Lookup(c.Context(), []string{address})
	if err != nil {
		return err
	}
	var row *addresses.Address
	if r, ok := rows[address]; ok {
		row = &r
	}
	if err := addresses.Availability(address, row, owner, h.now()); err != nil {
		return err
	}
	mine, err := h.store.Mine(c.Context(), owner)
	switch {
	case errors.Is(err, addresses.ErrNotAssigned):
		return nil
	case err != nil:
		return err
	}
	return addresses.ErrOwnerHasAddress.WithParams(map[string]any{"address": mine.Address})
}

// askCore is what core says of owner now; when core cannot say, the
// caller's change waits (503 address.membership_unavailable).
func (h *Addresses) askCore(c fiber.Ctx, owner string) (addresses.Membership, error) {
	m, err := membership.Check(c.Context(), h.members, owner)
	if err != nil {
		// The line names nobody: core's errors carry a status and a code.
		log.Warn().Ctx(c.Context()).Str("event", "address_membership_unavailable").Str("route", c.Route().Path).Str("error", err.Error()).
			Msg("core could not say whether the person is a Member; nothing was changed")
		return m, membership.Unavailable(err)
	}
	return m, nil
}

// AnswerRequest is YK's answer to a release question.
type AnswerRequest struct {
	Answer string `json:"answer" enums:"release,keep"`
}

// AnswerReleaseQuestion godoc
//
//	@Summary		Answer "X YK'dan çıktı, kulüp adresi bırakılsın mı?"
//	@Description	Leaving YK does not release an address: the hourly membership check asks YK instead (release_question on the address). release: active → released, as POST …/release (12 months' quarantine; the person is told). keep: the question closes and the address stays; it is not asked again until the person is in YK again and leaves again. Unanswered, the question stays open and the address active. Both are written to the audit log. 409 address.no_release_question when none is open. Needs skymail:manage or skymail:addresses (DK sees the question, does not answer it).
//	@Tags			Addresses
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			address	path		string					true	"The club address"	example(kagan.kivanc@yildizskylab.com)
//	@Param			body	body		handlers.AnswerRequest	true	"The answer"
//	@Success		200		{object}	addresses.Address
//	@Failure		400		{object}	apperrors.Problem	"address.invalid, address.bad_answer"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"address.not_found"
//	@Failure		409		{object}	apperrors.Problem	"address.no_release_question, address.wrong_state"
//	@Router			/v1/addresses/{address}/release-question [post]
func (h *Addresses) AnswerReleaseQuestion(c fiber.Ctx) error {
	var body AnswerRequest
	if err := json.Unmarshal(c.Body(), &body); err != nil || !slices.Contains(addresses.Answers, body.Answer) {
		return errBadAnswer
	}
	return h.change(c, func(who, address string) (addresses.Address, error) {
		return h.store.AnswerReleaseQuestion(c.Context(), who, address, body.Answer, h.now())
	})
}

// SuggestRequest is the person an address is suggested for.
type SuggestRequest struct {
	GivenName  string `json:"given_name" example:"Kağan"`
	FamilyName string `json:"family_name" example:"Kıvanç"`
	// When set, an address this person had and is in quarantine counts as
	// free for them.
	OwnerSub string `json:"owner_sub,omitempty"`
}

// Suggestion is a suggested address and whether it may be given.
type Suggestion struct {
	Address   string `json:"address" example:"kagan.kivanc@yildizskylab.com"`
	Available bool   `json:"available"`
	// Why it may not be given: address.taken or address.quarantined; empty
	// when available.
	Reason string `json:"reason,omitempty" enums:"address.taken,address.quarantined"`
	// For address.quarantined: until when.
	QuarantineUntil *time.Time `json:"quarantine_until,omitempty"`
}

// SuggestResponse is the suggestions, best first.
type SuggestResponse struct {
	Suggestions []Suggestion `json:"suggestions"`
}

// Suggest godoc
//
//	@Summary		Suggest club addresses for a name
//	@Description	ad.soyad@yildizskylab.com from the person's given and family names (from core): Turkish letters folded to ASCII, lower-case, parts joined by dots; then the first given name with the last family name, and the names run together. Reserved addresses are left out; each says whether it may be given now. When none is free YK chooses another form. The names travel in the body, not the URL. Needs skymail:manage or skymail:addresses.
//	@Tags			Addresses
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			body	body		handlers.SuggestRequest	true	"Names"
//	@Success		200		{object}	handlers.SuggestResponse
//	@Failure		400		{object}	apperrors.Problem	"address.bad_suggestion_request"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Router			/v1/addresses/suggestions [post]
func (h *Addresses) Suggest(c fiber.Ctx) error {
	var body SuggestRequest
	if err := json.Unmarshal(c.Body(), &body); err != nil || len(body.GivenName) > maxName || len(body.FamilyName) > maxName {
		return errBadSuggest
	}
	owner := ""
	if raw := strings.TrimSpace(body.OwnerSub); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return errBadSuggest
		}
		owner = id.String()
	}
	candidates := addresses.Suggestions(body.GivenName, body.FamilyName)
	rows, err := h.store.Lookup(c.Context(), candidates)
	if err != nil {
		return err
	}
	now := h.now()
	out := SuggestResponse{Suggestions: []Suggestion{}}
	for _, address := range candidates {
		var row *addresses.Address
		if r, ok := rows[address]; ok {
			row = &r
		}
		s := Suggestion{Address: address, Available: true}
		if err := addresses.Availability(address, row, owner, now); err != nil {
			s.Available = false
			var appErr *apperrors.AppError
			if errors.As(err, &appErr) {
				s.Reason = appErr.Code
			}
			if row != nil && s.Reason == addresses.ErrQuarantined.Code {
				s.QuarantineUntil = row.QuarantineUntil
			}
		}
		out.Suggestions = append(out.Suggestions, s)
	}
	noStore(c)
	return c.JSON(out)
}

// ConfirmExchange godoc
//
//	@Summary		Say the alias is in Exchange
//	@Description	pending → active, after the alias wizard added it to info@ (exchange plan): the person's "Benim postalarım" opens and they are told by SkyNotify. The owner is asked of core again: no longer a Member (or erased, being erased, sign-in off) is 422 address.not_a_member (params.reason; cancel the assignment with DELETE); when core cannot be asked the confirmation waits: 503 address.membership_unavailable with Retry-After, nothing changed. With EXCHANGE_ALIAS_MODE=auto the Exchange worker's result takes this same step by itself; confirming by hand supersedes the command still on its way. Written to the audit log. Needs skymail:manage or skymail:addresses.
//	@Tags			Addresses
//	@Produce		json
//	@Security		BearerAuth
//	@Param			address	path		string	true	"The club address"	example(kagan.kivanc@yildizskylab.com)
//	@Success		200		{object}	addresses.Address
//	@Failure		400		{object}	apperrors.Problem	"address.invalid"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"address.not_found"
//	@Failure		409		{object}	apperrors.Problem	"address.wrong_state (params.state)"
//	@Failure		422		{object}	apperrors.Problem	"address.not_a_member (params.reason)"
//	@Failure		503		{object}	apperrors.Problem	"address.membership_unavailable"
//	@Router			/v1/addresses/{address}/confirm-exchange [post]
func (h *Addresses) ConfirmExchange(c fiber.Ctx) error {
	return h.change(c, func(who, address string) (addresses.Address, error) {
		rows, err := h.store.Lookup(c.Context(), []string{address})
		if err != nil {
			return addresses.Address{}, err
		}
		row, ok := rows[address]
		if !ok {
			return addresses.Address{}, addresses.ErrNotFound
		}
		if row.State != addresses.StatePending || row.OwnerSub == nil {
			return addresses.Address{}, addresses.ErrWrongState.WithParams(map[string]any{"state": row.State})
		}
		m, err := h.askCore(c, *row.OwnerSub)
		if err != nil {
			return addresses.Address{}, err
		}
		return h.store.ConfirmMember(c.Context(), who, address, *row.OwnerSub, m, h.now())
	})
}

// RetryExchange godoc
//
//	@Summary		Send the address's Exchange command again
//	@Description	EXCHANGE_ALIAS_MODE=auto: a new command for an address whose last one failed for good (exchange.state failed, e.g. address_in_use once the other recipient was put right) or expired: added to info@ for a pending address, taken off for a released or available one whose removal was asked for. 409 address.exchange_manual in manual mode (use the exchange plan and confirm-exchange or confirm-removed), address.exchange_in_progress while a command is on its way, address.no_exchange_work when the address needs nothing in Exchange. Written to the audit log. Needs skymail:manage or skymail:addresses.
//	@Tags			Addresses
//	@Produce		json
//	@Security		BearerAuth
//	@Param			address	path		string	true	"The club address"	example(kagan.kivanc@yildizskylab.com)
//	@Success		200		{object}	addresses.Address
//	@Failure		400		{object}	apperrors.Problem	"address.invalid"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"address.not_found"
//	@Failure		409		{object}	apperrors.Problem	"address.exchange_manual, address.exchange_in_progress, address.no_exchange_work"
//	@Router			/v1/addresses/{address}/exchange-retry [post]
func (h *Addresses) RetryExchange(c fiber.Ctx) error {
	return h.change(c, func(who, address string) (addresses.Address, error) {
		return h.store.RetryExchange(c.Context(), who, address, h.now())
	})
}

// Release godoc
//
//	@Summary		Release an address
//	@Description	active → released: YK lets the address go (leaving YK alone does not: YK answers the release question). The alias stays in Exchange; mail to it is unowned ("bırakılmış adres") and nobody else is given it for 12 months (quarantine_until); the same person may take it back. The person's "Benim postalarım" closes at once and they are told by SkyNotify; an open release question closes. A pending address is cancelled with DELETE instead. Written to the audit log. Needs skymail:manage or skymail:addresses.
//	@Tags			Addresses
//	@Produce		json
//	@Security		BearerAuth
//	@Param			address	path		string	true	"The club address"	example(kagan.kivanc@yildizskylab.com)
//	@Success		200		{object}	addresses.Address
//	@Failure		400		{object}	apperrors.Problem	"address.invalid"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"address.not_found"
//	@Failure		409		{object}	apperrors.Problem	"address.wrong_state (params.state)"
//	@Router			/v1/addresses/{address}/release [post]
func (h *Addresses) Release(c fiber.Ctx) error {
	return h.change(c, func(who, address string) (addresses.Address, error) {
		return h.store.Release(c.Context(), who, address, h.now())
	})
}

// RequestRemoval godoc
//
//	@Summary		Ask for the alias to be taken off Exchange
//	@Description	For a released or available address (optional; SPEC §5): the exchange plan lists it for removal until confirm-removed; with EXCHANGE_ALIAS_MODE=auto the Exchange worker takes the alias off and its result makes the address removed. Asking again changes nothing. Release an active address first. Written to the audit log. Needs skymail:manage or skymail:addresses.
//	@Tags			Addresses
//	@Produce		json
//	@Security		BearerAuth
//	@Param			address	path		string	true	"The club address"	example(kagan.kivanc@yildizskylab.com)
//	@Success		200		{object}	addresses.Address
//	@Failure		400		{object}	apperrors.Problem	"address.invalid"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"address.not_found"
//	@Failure		409		{object}	apperrors.Problem	"address.wrong_state (params.state)"
//	@Router			/v1/addresses/{address}/request-removal [post]
func (h *Addresses) RequestRemoval(c fiber.Ctx) error {
	return h.change(c, func(who, address string) (addresses.Address, error) {
		return h.store.RequestRemoval(c.Context(), who, address, h.now())
	})
}

// ConfirmRemoved godoc
//
//	@Summary		Say the alias is off Exchange
//	@Description	released or available, with removal asked for → removed: mail to it bounces. A quarantine still running is kept. With EXCHANGE_ALIAS_MODE=auto the Exchange worker's result takes this same step by itself; confirming by hand supersedes the command still on its way. Written to the audit log. Needs skymail:manage or skymail:addresses.
//	@Tags			Addresses
//	@Produce		json
//	@Security		BearerAuth
//	@Param			address	path		string	true	"The club address"	example(kagan.kivanc@yildizskylab.com)
//	@Success		200		{object}	addresses.Address
//	@Failure		400		{object}	apperrors.Problem	"address.invalid"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"address.not_found"
//	@Failure		409		{object}	apperrors.Problem	"address.wrong_state (params.state, params.reason)"
//	@Router			/v1/addresses/{address}/confirm-removed [post]
func (h *Addresses) ConfirmRemoved(c fiber.Ctx) error {
	return h.change(c, func(who, address string) (addresses.Address, error) {
		return h.store.ConfirmRemoved(c.Context(), who, address, h.now())
	})
}

// Cancel godoc
//
//	@Summary		Cancel a pending assignment
//	@Description	A pending address only. A new address goes and is free at once (its alias was never confirmed in Exchange; a typo is not quarantined); if the wizard did add the alias, mail to it is unowned until the address is given again. An address given again from released, available or removed goes back to that state as it was, quarantine and removal request included. With EXCHANGE_ALIAS_MODE=auto an add command never sent is superseded; one that may have reached Exchange is followed by a remove. Written to the audit log. Needs skymail:manage or skymail:addresses.
//	@Tags			Addresses
//	@Security		BearerAuth
//	@Param			address	path	string	true	"The club address"	example(kagan.kivanc@yildizskylab.com)
//	@Success		204		"No Content"
//	@Failure		400		{object}	apperrors.Problem	"address.invalid"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		404		{object}	apperrors.Problem	"address.not_found"
//	@Failure		409		{object}	apperrors.Problem	"address.wrong_state (params.state)"
//	@Router			/v1/addresses/{address} [delete]
func (h *Addresses) Cancel(c fiber.Ctx) error {
	who, err := actor(c)
	if err != nil {
		return err
	}
	address, err := pathAddress(c)
	if err != nil {
		return err
	}
	if err := h.store.Cancel(c.Context(), who, address); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// ExchangePlan godoc
//
//	@Summary		The Exchange plan
//	@Description	What the alias wizard (hub ops) does on info@: add every pending address, take off the ones whose removal was asked for. Released and available addresses are never taken off unless asked. Not a secret; YK downloads it and gives it to the wizard, then confirms each line here. generated_at dates the plan: the wizard should not apply a plan older than the latest change. exchange_mode is EXCHANGE_ALIAS_MODE: manual, YK works from this plan and confirms each line; auto, the Exchange worker takes the aliases on and off by itself (the plan still lists what is on its way). Needs skymail:manage, skymail:addresses or skymail:read (DK, read-only).
//	@Tags			Addresses
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	addresses.ExchangePlan
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Router			/v1/addresses/exchange-plan [get]
func (h *Addresses) ExchangePlan(c fiber.Ctx) error {
	plan, err := h.store.Plan(c.Context(), h.now())
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(plan)
}

// Mine godoc
//
//	@Summary		My club address
//	@Description	The caller's pending or active address. "Benim postalarım" opens only when it is active. 404 address.not_assigned ("Adresin henüz atanmadı.") when there is none. Any SkyMail token, with a role or none (the address, not a role, opens "Benim postalarım").
//	@Tags			Addresses
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	addresses.Address
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		404	{object}	apperrors.Problem	"address.not_assigned"
//	@Router			/v1/me/address [get]
func (h *Addresses) Mine(c fiber.Ctx) error {
	who, err := actor(c)
	if err != nil {
		return err
	}
	a, err := h.store.Mine(c.Context(), who)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(a)
}

func (h *Addresses) change(c fiber.Ctx, do func(who, address string) (addresses.Address, error)) error {
	who, err := actor(c)
	if err != nil {
		return err
	}
	address, err := pathAddress(c)
	if err != nil {
		return err
	}
	a, err := do(who, address)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(a)
}
