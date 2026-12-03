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
	"github.com/skylab-kulubu/skymail-backend/internal/mail"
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

// recordTimeout bounds writing down how a send ended (and deleting its
// draft): its own time, never what is left of Graph's, so a send whose
// Graph part ran out of time is still recorded instead of sitting in
// sending.
const recordTimeout = 30 * time.Second

// errAddressGone: between the record and the send the sender's address was
// released (or given to someone else); nothing is sent from it.
var errAddressGone = errors.New("address_not_active")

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
	// timeout bounds Graph's part of one send (sendTimeout).
	timeout time.Duration
}

// Option changes a Service.
type Option func(*Service)

// WithMetrics counts into m.
func WithMetrics(m *Metrics) Option { return func(s *Service) { s.metrics = m } }

// WithLogger writes to logger.
func WithLogger(logger zerolog.Logger) Option { return func(s *Service) { s.logger = logger } }

// WithSendTimeout bounds Graph's part of a send by d instead of
// sendTimeout (tests).
func WithSendTimeout(d time.Duration) Option { return func(s *Service) { s.timeout = d } }

// NewService sends from mailbox through client (nil: no Graph, every send
// is refused before it is recorded) within limits.
func NewService(store *Store, client *graph.Client, mailbox string, limits Limits, now func() time.Time, opts ...Option) *Service {
	s := &Service{store: store, graph: client, mailbox: strings.ToLower(mailbox), limits: limits, now: now, logger: zerolog.Nop(), timeout: sendTimeout}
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
// replayed true; a failed one is tried again), then Graph's draft with
// from and the send UUID, its attachments (an upload session from 3 MB),
// and, the address still the sender's and active, send. A step Graph
// refuses fails the send (the draft is deleted); a send Graph gave no
// clear answer to is unknown, not failed: it may have gone out, and the
// reader will find it. How it ended is recorded in time of its own.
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
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timeout)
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
		return s.fail(ctx, rec, "", err)
	}
	if err := s.record(ctx, func(ctx context.Context) error { return s.store.SetDraft(ctx, rec.ID, draftID, s.now()) }); err != nil {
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
			return s.fail(ctx, rec, draftID, err)
		}
	}

	// The address may have been released while the draft was written:
	// nothing goes out from an address that is no longer the sender's.
	var active bool
	if err := s.record(ctx, func(ctx context.Context) error {
		var err error
		active, err = s.store.StillActive(ctx, rec.ID, p.From)
		return err
	}); err != nil {
		return s.fail(ctx, rec, draftID, err)
	}
	if !active {
		return s.fail(ctx, rec, draftID, errAddressGone)
	}

	err = s.graph.SendDraft(gctx, s.mailbox, draftID)
	switch {
	case err == nil:
		if err := s.finish(ctx, &rec, StateSent, ""); err != nil {
			return Send{}, false, err
		}
		s.metrics.count("sent")
		return rec, false, nil
	case graph.Refused(err):
		return s.fail(ctx, rec, draftID, err)
	}
	// It may have gone: never sent again, never reported failed.
	class := reader.FailureClass(err)
	s.logger.Warn().Str("event", "send_unknown").Str("send_id", rec.ID.String()).Str("error", class).Msg("Graph gave no clear answer to a send; the reader will find it if it went")
	s.metrics.count("unknown")
	if err := s.finish(ctx, &rec, StateUnknown, class); err != nil {
		return Send{}, false, err
	}
	return rec, false, nil
}

// record runs a write of the send's record in time of its own
// (recordTimeout), whatever the client did and whatever is left of
// Graph's time.
func (s *Service) record(ctx context.Context, write func(context.Context) error) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	return write(rctx)
}

// finish records how the send ended into rec.
func (s *Service) finish(ctx context.Context, rec *Send, state, failure string) error {
	return s.record(ctx, func(ctx context.Context) error {
		got, err := s.store.Finish(ctx, rec.ID, state, failure, s.now())
		if err == nil {
			*rec = got
		}
		return err
	})
}

// fail records that cause stopped the send before it went out, deletes its
// draft (best effort), and answers the error the caller sees.
func (s *Service) fail(ctx context.Context, rec Send, draftID string, cause error) (Send, bool, error) {
	class := reader.FailureClass(cause)
	result, event := "failed", "send_failed"
	switch {
	case graph.SendAsDenied(cause):
		// The address is active here but not (yet) an alias in Exchange.
		result, event = "send_as_denied", "send_as_denied"
	case errors.Is(cause, errAddressGone):
		class, result, event = errAddressGone.Error(), "address_not_active", "send_address_not_active"
	}
	s.logger.Warn().Str("event", event).Str("send_id", rec.ID.String()).Str("error", class).Msg("a send failed; nothing went out")
	s.metrics.count(result)
	if draftID != "" {
		if err := s.record(ctx, func(ctx context.Context) error { return s.graph.DeleteMessage(ctx, s.mailbox, draftID) }); err != nil {
			s.logger.Warn().Str("event", "send_draft_left").Str("send_id", rec.ID.String()).Str("error", reader.FailureClass(err)).Msg("the failed send's draft was not deleted")
		}
	}
	if err := s.finish(ctx, &rec, StateFailed, class); err != nil {
		return Send{}, false, err
	}
	return rec, false, Outcome(rec)
}

// Outcome is the error a send's record answers with: nil while it went or
// may have gone (sent, unknown, confirmed, from_mismatch), the reason it
// did not (failed; the same request again tries it again), or that it is
// still being sent.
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
	case rec.Error == errAddressGone.Error():
		return mail.ErrNoActiveAddress.WithParams(params)
	case strings.HasPrefix(rec.Error, "graph: 429"):
		return ErrGraphBusy.WithParams(params).WithRetryAfter(30)
	}
	return ErrSendFailed.WithParams(params)
}

// displayName is the caller's name as the From's display name: their
// own, from the token. One that could break a header, that looks like an
// address (a name "info@yildizskylab.com" over kagan.kivanc@, with the
// full-width or small at sign too), carries angle brackets or quotes, or
// an encoded word (=?…?=) a client would decode, is left out: the address
// alone shows.
func displayName(name string) string {
	name = strings.TrimSpace(name)
	if !headerText(name) || len([]rune(name)) > MaxName ||
		strings.ContainsAny(name, "@\uff20\ufe6b<>\"") || strings.Contains(name, "=?") {
		return ""
	}
	return name
}
