package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/mailnotify"
)

// Preferences serves the caller's choice of new mail notices (ticket 19,
// SPEC §9).
type Preferences struct {
	store *mailnotify.Store
	now   func() time.Time
}

// NewPreferences serves store.
func NewPreferences(store *mailnotify.Store, now func() time.Time) *Preferences {
	return &Preferences{store: store, now: now}
}

// PreferenceRequest is the body of PUT /v1/me/notification-preference.
type PreferenceRequest struct {
	// Mode: daily, instant or off.
	Mode string `json:"mode" enums:"daily,instant,off" example:"instant"`
}

// Mine godoc
//
//	@Summary		My new mail notices
//	@Description	How the caller is told of new mail in "Benim postalarım", by SkyNotify to their Primary e-mail: daily (the default; at 08:00 Istanbul, when new mail came in and is unread: how many conversations are unread and the sender and subject of the newest five, never a body or an attachment), instant (the same, at most every 10 minutes) or off. A YK member's daily count of info@ / Sahipsiz follows it too: off stops it. updated_at is absent while it is the default. Needs an active club address.
//	@Tags			Notifications
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	mailnotify.Preference
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem	"mail.no_active_address"
//	@Router			/v1/me/notification-preference [get]
func (h *Preferences) Mine(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	out, err := h.store.Get(c.Context(), sub)
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}

// PutMine godoc
//
//	@Summary		Set my new mail notices
//	@Description	Keeps the caller's choice: daily, instant or off (400 notification_preference.bad_request otherwise). Turning instant on, or turning notices back on after off, tells of mail that comes from then on; off also stops the notices queued for the caller and not sent yet. Answers it as kept. Needs an active club address.
//	@Tags			Notifications
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			body	body		handlers.PreferenceRequest	true	"The choice"
//	@Success		200		{object}	mailnotify.Preference
//	@Failure		400		{object}	apperrors.Problem	"notification_preference.bad_request"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem	"mail.no_active_address"
//	@Router			/v1/me/notification-preference [put]
func (h *Preferences) PutMine(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	var r PreferenceRequest
	dec := json.NewDecoder(bytes.NewReader(c.Body()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return mailnotify.ErrBad
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return mailnotify.ErrBad
	}
	out, err := h.store.Put(c.Context(), sub, r.Mode, h.now())
	if err != nil {
		return err
	}
	noStore(c)
	return c.JSON(out)
}
