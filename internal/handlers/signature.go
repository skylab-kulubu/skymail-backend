package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/signature"
)

// Signatures serves the signatures (SPEC §7.2, ticket 17): the caller's own
// and the team's.
type Signatures struct {
	store *signature.Store
	now   func() time.Time
}

// NewSignatures serves store.
func NewSignatures(store *signature.Store, now func() time.Time) *Signatures {
	return &Signatures{store: store, now: now}
}

// SignatureRequest is the body of PUT …/signature.
type SignatureRequest struct {
	// HTML: limited HTML (bold, italic, underline, links, lines), made safe
	// on the server; "" removes the signature.
	HTML string `json:"html" example:"<p><b>Kağan Kıvanç</b><br>SKY LAB Yönetim Kurulu</p>"`
}

func readSignature(c fiber.Ctx) (string, error) {
	var r SignatureRequest
	dec := json.NewDecoder(bytes.NewReader(c.Body()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return "", signature.ErrBad
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", signature.ErrBad
	}
	return signature.Clean(r.HTML)
}

// Mine godoc
//
//	@Summary		My signature
//	@Description	The caller's signature as kept (safe HTML; "" when there is none). The composer puts it in the body when it writes from the caller's address. Needs an active club address.
//	@Tags			Signatures
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	signature.Signature
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem	"mail.no_active_address"
//	@Router			/v1/me/signature [get]
func (h *Signatures) Mine(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	out, err := h.store.Get(c.Context(), signature.Person(sub))
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}

// PutMine godoc
//
//	@Summary		Set my signature
//	@Description	Keeps the caller's signature: limited HTML made safe on the server (bold, italic, underline, links http/https/mailto, lines; no other element, attribute or image: their text stays), at most 10 000 characters (400 signature.too_long). "" removes it. Answers it as kept. Needs an active club address.
//	@Tags			Signatures
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			body	body		handlers.SignatureRequest	true	"The signature"
//	@Success		200		{object}	signature.Signature
//	@Failure		400		{object}	apperrors.Problem	"signature.bad_request, signature.too_long"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem	"mail.no_active_address"
//	@Router			/v1/me/signature [put]
func (h *Signatures) PutMine(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	html, err := readSignature(c)
	if err != nil {
		return err
	}
	out, err := h.store.Put(c.Context(), signature.Person(sub), sub, html, h.now())
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}

// Team godoc
//
//	@Summary		The team's signature
//	@Description	info@'s signature, as kept: the composer puts it in the body when it writes from info@ (ticket 18). skymail:manage (bütün YK) or skymail:read (DK, read only).
//	@Tags			Signatures
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	signature.Signature
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Router			/v1/team/signature [get]
func (h *Signatures) Team(c fiber.Ctx) error {
	out, err := h.store.Get(c.Context(), signature.Team)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}

// PutTeam godoc
//
//	@Summary		Set the team's signature
//	@Description	Keeps info@'s signature, as PUT /v1/me/signature keeps a person's. skymail:manage (every YK member edits it).
//	@Tags			Signatures
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			body	body		handlers.SignatureRequest	true	"The signature"
//	@Success		200		{object}	signature.Signature
//	@Failure		400		{object}	apperrors.Problem	"signature.bad_request, signature.too_long"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Router			/v1/team/signature [put]
func (h *Signatures) PutTeam(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	html, err := readSignature(c)
	if err != nil {
		return err
	}
	out, err := h.store.Put(c.Context(), signature.Team, sub, html, h.now())
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}
