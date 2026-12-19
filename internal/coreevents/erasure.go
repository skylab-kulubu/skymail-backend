package coreevents

import (
	"context"
	"encoding/json"
	"errors"
	"mime"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skykit-go/events/outbox"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
	"github.com/skylab-kulubu/skymail-backend/internal/strictjson"
)

const (
	requestKey           = "core.account.erasure_requested"
	TypeErasureRequested = "com.yildizskylab." + requestKey
	requestSchema        = "tag:yildizskylab.com,2026:schema:" + requestKey + ":1"

	ReplyTable    = "account_erasure_replies"
	ReplyExchange = "skymail.events"
	replyKey      = "skymail.account.erasure_completed"
	replySource   = "https://mail.yildizskylab.com"
)

var (
	replyNamespace = uuid.MustParse("445fd243-f8b4-47b4-89b5-9086a85e5890")
	errRequest     = errors.New("erasure: invalid event")
	errDisabled    = events.Permanent(errors.New("erasure: event processing disabled"))
)

// Eraser performs a fresh membership check and completes or reads a
// receipt in the delivery transaction. No address lookup is needed.
type Eraser interface {
	EraseIn(context.Context, pgx.Tx, erasure.Command) (erasure.Receipt, error)
}

type erasureHandler struct {
	service Eraser
	box     outbox.Outbox
	timeout time.Duration
	wake    func()
}

// WithErasure enables erasure on the existing queue. A nil wake keeps the
// reply durable even when publishing is off.
func (h *Handler) WithErasure(service Eraser, box outbox.Outbox, timeout time.Duration, wake func()) *Handler {
	h.erasure = &erasureHandler{service, box, timeout, wake}
	return h
}

// The consumer logs IDs and types even on rejected deliveries. Validate
// the erasure envelope before recording or logging either attribute.
func (h *Handler) decodeCoreMessage(m events.Message) (events.Event, error) {
	e, err := events.DecodeCloudEvent(m)
	if err != nil || (e.Type != TypeErasureRequested && m.RoutingKey != requestKey) {
		return e, err
	}
	if h.erasure == nil {
		return events.Event{}, errDisabled
	}
	media, _, err := mime.ParseMediaType(m.ContentType)
	if err != nil || m.RoutingKey != requestKey || media != events.CloudEventsContentType || e.Time.IsZero() {
		return events.Event{}, errRequest
	}
	fields, ok := strictjson.Object(m.Body, []string{"specversion", "id", "source", "type", "time", "datacontenttype", "dataschema", "data"}, "traceparent")
	var ct string
	if !ok || json.Unmarshal(fields["datacontenttype"], &ct) != nil || ct != "application/json" {
		return events.Event{}, errRequest
	}
	if trace, present := fields["traceparent"]; present && (len(trace) == 0 || trace[0] != '"') {
		return events.Event{}, errRequest
	}
	if _, ok := requestCommand(e); !ok {
		return events.Event{}, errRequest
	}
	return e, nil
}

func requestCommand(e events.Event) (erasure.Command, bool) {
	if e.Type != TypeErasureRequested || e.Source != Source || e.DataSchema != requestSchema || e.Subject != "" {
		return erasure.Command{}, false
	}
	id, err := uuid.Parse(e.ID)
	if err != nil || id.String() != e.ID || id.Version() != 7 || id.Variant() != uuid.RFC4122 {
		return erasure.Command{}, false
	}
	c, ok := erasure.ParseRequest(e.Data)
	return c, ok && e.ID != c.Subject
}

func (h *Handler) erase(ctx context.Context, tx pgx.Tx, e events.Event) error {
	if h.erasure == nil {
		// Membership and access events share this queue. An early command
		// must survive in its DLQ instead of being acknowledged as unknown.
		return errDisabled
	}
	c, ok := requestCommand(e)
	if !ok {
		return events.Permanent(errRequest)
	}
	a := h.erasure
	c.Deadline = time.Now().Add(a.timeout)
	ctx, cancel := context.WithDeadline(ctx, c.Deadline)
	defer cancel()
	receipt, err := a.service.EraseIn(ctx, tx, c)
	switch {
	case errors.Is(err, erasure.ErrSubjectNotBlocked), errors.Is(err, erasure.ErrSubjectUnverifiable):
		return errors.New("erasure: awaiting confirmation from core")
	case errors.Is(err, erasure.ErrInProgress):
		return erasure.ErrInProgress
	case errors.Is(err, erasure.ErrMailboxUnavailable):
		return erasure.ErrMailboxUnavailable
	case err != nil || !receipt.ValidFor(c.RequestID):
		return errors.New("erasure: receipt unavailable")
	}
	msg, err := replyMessage(ctx, receipt, e.ID)
	if err != nil {
		return errors.New("erasure: reply unavailable")
	}
	inserted, err := a.box.Insert(ctx, tx, msg)
	if err != nil {
		return errors.New("erasure: reply could not be queued")
	}
	events.AfterCommit(ctx, func() {
		h.count(TypeErasureRequested, "completed")
		if inserted && a.wake != nil {
			a.wake()
		}
	})
	return nil
}

// Each new dispatch merits a new reply. A redelivery of that same
// dispatch has the same ID, including after the relay deleted the row.
func replyMessage(ctx context.Context, r erasure.Receipt, eventID string) (outbox.Message, error) {
	id := uuid.NewSHA1(replyNamespace, []byte(r.RequestID.String()+"/"+eventID))
	return outbox.NewMessage(ctx, outbox.Event{
		ID: id.String(), Source: replySource, RoutingKey: replyKey, Type: "com.yildizskylab." + replyKey,
		Time: r.CompletedAt, DataSchema: "tag:yildizskylab.com,2026:schema:" + replyKey + ":1",
		Data: struct {
			RequestID   uuid.UUID        `json:"request_id"`
			CompletedAt time.Time        `json:"completed_at"`
			Counts      map[string]int64 `json:"counts"`
		}{r.RequestID, r.CompletedAt.UTC(), r.Counts},
	})
}
