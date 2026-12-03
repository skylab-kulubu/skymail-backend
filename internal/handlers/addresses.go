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
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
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
)

// Addresses serves the club address mapping (SPEC §5).
type Addresses struct {
	store *addresses.Store
	now   func() time.Time
}

// NewAddresses serves store; now is the clock (time.Now outside tests).
func NewAddresses(store *addresses.Store, now func() time.Time) *Addresses {
	return &Addresses{store: store, now: now}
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
//	@Description	Every club address SkyMail has, by address; state keeps the ones in the listed states. YK members without an address come from core with ticket 11. Needs skymail:manage (YK) or skymail:read (DK, read-only).
//	@Tags			Addresses
//	@Produce		json
//	@Security		BearerAuth
//	@Param			state	query		string	false	"Comma-separated states"	example(pending,active)
//	@Success		200		{array}		addresses.Address
//	@Failure		400		{object}	apperrors.Problem	"address.bad_state_filter"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Router			/v1/addresses [get]
func (h *Addresses) List(c fiber.Ctx) error {
	var states []string
	if raw := strings.TrimSpace(c.Query("state")); raw != "" {
		for _, s := range strings.Split(raw, ",") {
			s = strings.TrimSpace(s)
			if !slices.Contains(addresses.States, s) {
				return errBadState
			}
			if !slices.Contains(states, s) {
				states = append(states, s)
			}
		}
	}
	list, err := h.store.List(c.Context(), states)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(list)
}

// AssignRequest gives an address to a YK member.
type AssignRequest struct {
	// The club address; trimmed and lower-cased.
	Address string `json:"address" example:"kagan.kivanc@yildizskylab.com"`
	// The YK member's Keycloak subject.
	OwnerSub string `json:"owner_sub" example:"6f1c2b0e-8a52-4a3e-9d0e-1f2a3b4c5d6e"`
}

// Assign godoc
//
//	@Summary		Assign a club address
//	@Description	Gives the address to a YK member. A new or removed address is pending until a YK member confirms the alias in Exchange; a released or available one is active at once (its alias is still in Exchange), pending if its removal was asked for. A person has at most one pending or active address. A released address is kept 12 months for the person who had it: anyone else gets 409 address.quarantined. Function addresses (info, postmaster, yk, dk …) are 400 address.reserved. Written to the audit log. Needs skymail:manage.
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
	a, err := h.store.Assign(c.Context(), who, address, owner.String(), h.now())
	if err != nil {
		return err
	}
	noStore(c)
	return c.Status(fiber.StatusCreated).JSON(a)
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
//	@Description	ad.soyad@yildizskylab.com from the person's given and family names (from core): Turkish letters folded to ASCII, lower-case, parts joined by dots; then the first given name with the last family name, and the names run together. Reserved addresses are left out; each says whether it may be given now. When none is free YK chooses another form. The names travel in the body, not the URL. Needs skymail:manage.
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
//	@Description	pending → active, after the alias wizard added it to info@ (exchange plan). Written to the audit log. Needs skymail:manage.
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
//	@Router			/v1/addresses/{address}/confirm-exchange [post]
func (h *Addresses) ConfirmExchange(c fiber.Ctx) error {
	return h.change(c, func(who, address string) (addresses.Address, error) {
		return h.store.ConfirmExchange(c.Context(), who, address, h.now())
	})
}

// Release godoc
//
//	@Summary		Release an address
//	@Description	active → released: the person left YK, or YK lets the address go. The alias stays in Exchange; mail to it is unowned ("bırakılmış adres") and nobody else is given it for 12 months (quarantine_until); the same person may take it back. A pending address is cancelled with DELETE instead. Written to the audit log. Needs skymail:manage.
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
//	@Description	For a released or available address (optional; SPEC §5): the exchange plan lists it for removal until confirm-removed. Asking again changes nothing. Release an active address first. Written to the audit log. Needs skymail:manage.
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
//	@Description	released or available, with removal asked for → removed: mail to it bounces. A quarantine still running is kept. Written to the audit log. Needs skymail:manage.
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
//	@Description	A pending address only. A new address goes and is free at once (its alias was never confirmed in Exchange; a typo is not quarantined); if the wizard did add the alias, mail to it is unowned until the address is given again. An address given again from released, available or removed goes back to that state as it was, quarantine and removal request included. Written to the audit log. Needs skymail:manage.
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
//	@Description	What the alias wizard (hub ops) does on info@: add every pending address, take off the ones whose removal was asked for. Released and available addresses are never taken off unless asked. Not a secret; YK downloads it and gives it to the wizard, then confirms each line here. generated_at dates the plan: the wizard should not apply a plan older than the latest change. Needs skymail:manage or skymail:read (DK, read-only).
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
//	@Description	The caller's pending or active address. "Benim postalarım" opens only when it is active. 404 address.not_assigned ("Adresin henüz atanmadı.") when there is none. Needs skymail:use.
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
