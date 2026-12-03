package send

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
	"github.com/skylab-kulubu/skymail-backend/internal/reader"
)

// sendTimeout bounds Graph's part of one send (the draft, a 25 MB upload,
// the send): it runs on even when the client goes away, so the record
// always says how it ended.
const sendTimeout = 10 * time.Minute

// staleAfter: a send still sending this long after it was recorded was
// cut off (the task stopped); the next send of its sender marks it
// unknown.
const staleAfter = sendTimeout + time.Minute

// Errors of a send that Graph did not take. Their params carry the send's
// id; the record (GET /v1/me/sends/{id}) says the rest.
var (
	ErrSendAsDenied = apperrors.New("mail.send_as_denied", "Adresin Exchange'te henüz yok.", fiber.StatusConflict)
	ErrGraphBusy    = apperrors.New("mail.graph_busy", "Posta sunucusu şu an yoğun; biraz sonra yeniden dene.", fiber.StatusServiceUnavailable)
	ErrSendFailed   = apperrors.New("mail.send_failed", "İleti gönderilemedi.", fiber.StatusBadGateway)
	ErrInProgress   = apperrors.New("mail.send_in_progress", "Bu ileti gönderiliyor.", fiber.StatusConflict)
)

// Service sends from the mailbox (info@) through Graph.
type Service struct {
	store   *Store
	graph   *graph.Client
	mailbox string
	limits  Limits
	now     func() time.Time
	metrics *Metrics
	logger  zerolog.Logger
}

// Option changes a Service.
type Option func(*Service)

// WithMetrics counts into m.
func WithMetrics(m *Metrics) Option { return func(s *Service) { s.metrics = m } }

// WithLogger writes to logger.
func WithLogger(logger zerolog.Logger) Option { return func(s *Service) { s.logger = logger } }

// NewService sends from mailbox through client (nil: no Graph, every send
// is refused before it is recorded) within limits.
func NewService(store *Store, client *graph.Client, mailbox string, limits Limits, now func() time.Time, opts ...Option) *Service {
	s := &Service{store: store, graph: client, mailbox: strings.ToLower(mailbox), limits: limits, now: now, logger: zerolog.Nop()}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Available says there is a Graph to send through.
func (s *Service) Available() bool { return s.graph != nil }

// Limits are the limits the service keeps.
func (s *Service) Limits() Limits { return s.limits }

// Store is the service's record of sends.
func (s *Service) Store() *Store { return s.store }

// Send sends p as sub (display name name) under the client's key: recorded
// first (Reserve: the earlier send of the same key answers instead,
// replayed true), then Graph's draft with from and the send UUID, its
// attachments (an upload session from 3 MB), send. A step Graph refuses
// fails the send (the draft is deleted); a send Graph gave no clear
// answer to is unknown, not failed: it may have gone out, and the reader
// will find it.
func (s *Service) Send(ctx context.Context, sub, name, key string, p Prepared) (Send, bool, error) {
	if s.graph == nil {
		return Send{}, false, apperrors.ErrServiceUnavailable
	}
	rec, replayed, err := s.store.Reserve(ctx, sub, key, p, s.limits, s.now())
	if err != nil {
		if errors.Is(err, ErrRateLimited) {
			s.metrics.count("rate_limited")
		}
		return Send{}, false, err
	}
	if replayed {
		s.metrics.count("replayed")
		return rec, true, Outcome(rec)
	}

	// Graph's part runs to its end whatever the client does.
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sendTimeout)
	defer cancel()
	draft := graph.Message{
		From:          &graph.Recipient{EmailAddress: graph.EmailAddress{Name: displayName(name), Address: p.From}},
		ToRecipients:  p.To,
		CcRecipients:  p.Cc,
		BccRecipients: p.Bcc,
		Subject:       &p.Subject,
		Body:          &p.Body,
		Importance:    p.Importance,
		SingleValueExtendedProperties: []graph.ExtendedProperty{
			{ID: graph.SendIDProperty, Value: rec.ID.String()},
		},
	}
	draftID, err := s.graph.CreateDraft(gctx, s.mailbox, draft)
	if err != nil {
		return s.fail(gctx, rec, "", err)
	}
	if err := s.store.SetDraft(gctx, rec.ID, draftID, s.now()); err != nil {
		// Only the record of where the draft is; the send goes on.
		s.logger.Warn().Str("event", "send_draft_unrecorded").Str("send_id", rec.ID.String()).Str("error", reader.FailureClass(err)).Msg("the draft's id was not recorded")
	}
	for _, f := range p.Files {
		a := graph.Attachment{Name: f.Name, ContentType: f.ContentType, ContentBytes: f.Data}
		if len(f.Data) < graph.DirectAttachmentLimit {
			err = s.graph.AddAttachment(gctx, s.mailbox, draftID, a)
		} else {
			err = s.graph.UploadAttachment(gctx, s.mailbox, draftID, a)
		}
		if err != nil {
			return s.fail(gctx, rec, draftID, err)
		}
	}

	err = s.graph.SendDraft(gctx, s.mailbox, draftID)
	switch {
	case err == nil:
		rec, err = s.store.Finish(gctx, rec.ID, StateSent, "", s.now())
		if err != nil {
			return Send{}, false, err
		}
		s.metrics.count("sent")
		return rec, false, nil
	case graph.Refused(err):
		return s.fail(gctx, rec, draftID, err)
	}
	// It may have gone: never sent again, never reported failed.
	class := reader.FailureClass(err)
	s.logger.Warn().Str("event", "send_unknown").Str("send_id", rec.ID.String()).Str("error", class).Msg("Graph gave no clear answer to a send; the reader will find it if it went")
	s.metrics.count("unknown")
	rec, err = s.store.Finish(gctx, rec.ID, StateUnknown, class, s.now())
	if err != nil {
		return Send{}, false, err
	}
	return rec, false, nil
}

// fail records that cause stopped the send before it went out, deletes its
// draft (best effort), and answers the error the caller sees.
func (s *Service) fail(ctx context.Context, rec Send, draftID string, cause error) (Send, bool, error) {
	class := reader.FailureClass(cause)
	result, event := "failed", "send_failed"
	if graph.SendAsDenied(cause) {
		// The address is active here but not (yet) an alias in Exchange.
		result, event = "send_as_denied", "send_as_denied"
	}
	s.logger.Warn().Str("event", event).Str("send_id", rec.ID.String()).Str("error", class).Msg("a send failed; nothing went out")
	s.metrics.count(result)
	if draftID != "" {
		if err := s.graph.DeleteMessage(ctx, s.mailbox, draftID); err != nil {
			s.logger.Warn().Str("event", "send_draft_left").Str("send_id", rec.ID.String()).Str("error", reader.FailureClass(err)).Msg("the failed send's draft was not deleted")
		}
	}
	rec, err := s.store.Finish(ctx, rec.ID, StateFailed, class, s.now())
	if err != nil {
		return Send{}, false, err
	}
	return rec, false, Outcome(rec)
}

// Outcome is the error a send's record answers with: nil while it went or
// may have gone (sent, unknown, confirmed, from_mismatch), the reason it
// did not (failed), or that it is still being sent.
func Outcome(rec Send) error {
	params := map[string]any{"send_id": rec.ID.String()}
	switch rec.State {
	case StateSending:
		return ErrInProgress.WithParams(params).WithRetryAfter(2)
	case StateFailed:
	default:
		return nil
	}
	switch {
	case strings.Contains(rec.Error, "ErrorSendAsDenied"):
		return ErrSendAsDenied.WithParams(params)
	case strings.HasPrefix(rec.Error, "graph: 429"):
		return ErrGraphBusy.WithParams(params).WithRetryAfter(30)
	}
	return ErrSendFailed.WithParams(params)
}

// displayName is the caller's name as the From's display name: their
// own, from the token. One that could break a header, or that looks like
// an address (a name "info@yildizskylab.com" over kagan.kivanc@), is left
// out: the address alone shows.
func displayName(name string) string {
	name = strings.TrimSpace(name)
	if !headerText(name) || len([]rune(name)) > MaxName || strings.Contains(name, "@") {
		return ""
	}
	return name
}
