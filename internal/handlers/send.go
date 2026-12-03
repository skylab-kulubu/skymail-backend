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

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
	"github.com/skylab-kulubu/skymail-backend/internal/send"
)

// MaxSendRequest bounds a send's request: the message's 25 MB of
// attachments and body, with room for the JSON's escaping and the
// multipart framing. The app's body limit is this (the API is the BFF's
// alone, on the Docker network).
const MaxSendRequest = 32 << 20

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

// Send serves sending from "Benim postalarım" (ticket 15, SPEC §7.1): a
// new message from the caller's own club address, and the record of their
// sends.
type Send struct {
	service *send.Service
}

// NewSend serves service.
func NewSend(service *send.Service) *Send { return &Send{service: service} }

// Create godoc
//
//	@Summary		Send a new message
//	@Description	Sends a new message from info@ as the caller's own active club address (SPEC §7.1): a Graph draft with from written out and SkyMail's send UUID, its attachments (an upload session from 3 MB), then send; no MIME. from must be the caller's active club address as it is (another address, info@ or a function name, a plus tag, a display name: 403 mail.from_not_allowed), and still be theirs and active just before the send (else 403 mail.no_active_address, nothing sent); the From's display name is the caller's own (from the token) and nothing else of the headers is taken (Reply-To, Sender or any other field: 400 mail.bad_message). Subject and names: no line breaks or control characters. An HTML body goes through the reading pane's allow-list (no script, event handler, form or frame; links http, https, mailto; images only remote http/https). Limits: To, Cc and Bcc together 1 to 100 distinct addresses (400 mail.too_many_recipients); 10 send requests a minute (the same key again counts too, unless it is still being sent) and 300 recipients in any 24 hours per person (429 mail.rate_limited, params.limit and Retry-After); attachments and body 25 MB (413 mail.too_large), body 1 MB, 25 attachments; programs and scripts are not sent (400 mail.attachment_blocked: by extension, as Gmail and Exchange Online Protection block them, or by content). Idempotency-Key is required, one per message: the same key with the same message again answers the first send (header Idempotent-Replayed: true) and never sends twice; one that failed passingly (Graph busy or down, a timeout: params.retryable, Retry-After) is tried again by the same request, 30 s after the last try, 3 tries at most, any other failure is only answered again; with another message it is 422 mail.idempotency_key_reused; while the first is still being sent, 409 mail.send_in_progress. Answers 202 with the send's record: sent, or unknown when Graph gave no clear answer (it may have gone out; do not send it again: the reader settles it). The reader later finds the sent copy by its UUID and checks its from: confirmed, or from_mismatch (the alarm; see GET /v1/me/sends). Graph refusing the address (ErrorSendAsDenied): 409 mail.send_as_denied ("Adresin Exchange'te henüz yok."). The request is application/json (a message without attachments, as handlers.SendRequest) or multipart/form-data: a part message (that JSON) and any number of parts attachments (files). Needs an active club address.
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
//	@Failure		413				{object}	apperrors.Problem	"mail.too_large, mail.body_too_large"
//	@Failure		415				{object}	apperrors.Problem	"mail.unsupported_media_type"
//	@Failure		422				{object}	apperrors.Problem	"mail.idempotency_key_reused"
//	@Failure		429				{object}	apperrors.Problem	"mail.rate_limited"
//	@Failure		502				{object}	apperrors.Problem	"mail.send_failed"
//	@Failure		503				{object}	apperrors.Problem	"mail.graph_busy, server.service_unavailable"
//	@Router			/v1/me/messages [post]
func (h *Send) Create(c fiber.Ctx) error {
	sub, err := actor(c)
	if err != nil {
		return err
	}
	own, err := ownAddress(c)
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
	m, files, err := readMessage(c)
	if err != nil {
		return err
	}
	p, err := send.Prepare(m, files, own, h.service.Limits())
	if err != nil {
		return err
	}
	caller, _ := middlewares.CallerOf(c)
	rec, replayed, err := h.service.Send(c.Context(), sub, caller.FullName, key, p)
	if err != nil {
		return err
	}
	if replayed {
		c.Set("Idempotent-Replayed", "true")
	}
	noStore(c)
	return c.Status(fiber.StatusAccepted).JSON(rec)
}

// SendRequest is the message of POST /v1/me/messages (the documentation's
// name for send.Message).
type SendRequest = send.Message

// readMessage reads the message and its attachments: JSON alone, or a
// multipart form with a message part and attachments parts. Anything else
// in it is refused.
func readMessage(c fiber.Ctx) (send.Message, []send.File, error) {
	var m send.Message
	mediaType, params, err := mime.ParseMediaType(c.Get(fiber.HeaderContentType))
	if err != nil {
		return m, nil, errUnsupportedType
	}
	switch strings.ToLower(mediaType) {
	case fiber.MIMEApplicationJSON:
		return m, nil, decodeMessage(c.Body(), &m)
	case fiber.MIMEMultipartForm:
	default:
		return m, nil, errUnsupportedType
	}
	if params["boundary"] == "" {
		return m, nil, send.ErrBadMessage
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
			return m, nil, send.ErrBadMessage
		}
		switch part.FormName() {
		case "message":
			if seenMessage {
				return m, nil, send.ErrBadMessage
			}
			seenMessage = true
			raw, err := io.ReadAll(io.LimitReader(part, maxMessagePart+1))
			if err != nil || len(raw) > maxMessagePart {
				return m, nil, send.ErrBadMessage
			}
			if err := decodeMessage(raw, &m); err != nil {
				return m, nil, err
			}
		case "attachments":
			if len(files) == send.MaxAttachments {
				return m, nil, send.ErrTooManyAttachments.WithParams(map[string]any{"limit": send.MaxAttachments})
			}
			data, err := io.ReadAll(io.LimitReader(part, send.MaxMessageSize+1))
			if err != nil {
				return m, nil, send.ErrBadMessage
			}
			if len(data) > send.MaxMessageSize {
				return m, nil, send.ErrTooLarge.WithParams(map[string]any{"limit_bytes": send.MaxMessageSize})
			}
			files = append(files, send.File{Name: part.FileName(), ContentType: part.Header.Get(fiber.HeaderContentType), Data: data})
		default:
			return m, nil, send.ErrBadMessage
		}
	}
	if !seenMessage {
		return m, nil, send.ErrBadMessage
	}
	return m, files, nil
}

// decodeMessage reads raw as one message: an unknown field or anything
// after it is refused.
func decodeMessage(raw []byte, m *send.Message) error {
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
