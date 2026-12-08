package send

import (
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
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

// A forward's attachment read again from info@ that is not sent (ticket
// 16): a program by its content, or the message past MaxMessageSize. And a
// reply's or a forward's draft that has an attachment SkyMail did not put
// on it just before it is sent: it is not sent.
var (
	errCarriedBlocked  = errors.New("attachment_blocked")
	errCarriedTooLarge = errors.New("too_large")
	errExtraAttachment = errors.New("unexpected_attachment")
)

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
	// recordTime bounds one write of a send's record (recordTimeout).
	recordTime time.Duration

	// near are the mailbox's limits whose use was at least NearLimit at
	// the last send: the warning is given once as it gets there.
	mu   sync.Mutex
	near map[string]bool
}

// NearLimit is the share of a mailbox's limit whose use is warned of
// (ticket 40): a log line send_mailbox_near_limit and
// skymail_send_mailbox_near_limit_total.
const NearLimit = 0.8

// Option changes a Service.
type Option func(*Service)

// WithMetrics counts into m.
func WithMetrics(m *Metrics) Option { return func(s *Service) { s.metrics = m } }

// WithLogger writes to logger.
func WithLogger(logger zerolog.Logger) Option { return func(s *Service) { s.logger = logger } }

// WithSendTimeout bounds Graph's part of a send by d instead of
// sendTimeout (tests).
func WithSendTimeout(d time.Duration) Option { return func(s *Service) { s.timeout = d } }

// WithRecordTimeout bounds one write of a send's record (record) by d
// instead of recordTimeout (tests).
func WithRecordTimeout(d time.Duration) Option { return func(s *Service) { s.recordTime = d } }

// NewService sends from mailbox through client (nil: no Graph, every send
// is refused before it is recorded) within limits.
func NewService(store *Store, client *graph.Client, mailbox string, limits Limits, now func() time.Time, opts ...Option) *Service {
	s := &Service{store: store, graph: client, mailbox: strings.ToLower(mailbox), limits: limits, now: now, logger: zerolog.Nop(),
		timeout: sendTimeout, recordTime: recordTimeout, near: map[string]bool{}}
	for _, opt := range opts {
		opt(s)
	}
	s.metrics.watch(func(ctx context.Context) (Usage, MailboxLimits, error) {
		u, err := s.store.MailboxUsage(ctx, s.now())
		return u, s.limits.Mailbox, err
	})
	return s
}

// Available says there is a Graph to send through.
func (s *Service) Available() bool { return s.graph != nil }

// Limits are the limits the service keeps.
func (s *Service) Limits() Limits { return s.limits }

// Store is the service's record of sends.
func (s *Service) Store() *Store { return s.store }

// Original is what a reply or a forward of the message id (its immutable id
// in info@) is made from: its subject, sender, Reply-To, recipients and
// when it was sent; with attachments, its attachments without their
// content too; with body, its body to quote (nil when it is too long to
// read). ErrOriginalGone when info@ no longer has it.
func (s *Service) Original(ctx context.Context, id string, attachments, body bool) (graph.Message, []graph.Attachment, *graph.ItemBody, error) {
	if s.graph == nil {
		return graph.Message{}, nil, nil, apperrors.ErrServiceUnavailable
	}
	o, err := s.graph.Original(ctx, s.mailbox, id)
	var list []graph.Attachment
	if err == nil && attachments {
		list, err = s.graph.Attachments(ctx, s.mailbox, id)
	}
	var text *graph.ItemBody
	if err == nil && body {
		var b graph.ItemBody
		switch b, err = s.graph.MessageBody(ctx, s.mailbox, id); {
		case err == nil:
			text = &b
		case errors.Is(err, graph.ErrTooLarge):
			err = nil
		}
	}
	switch {
	case errors.Is(err, graph.ErrGone):
		return o, nil, nil, ErrOriginalGone
	case err != nil:
		s.logger.Warn().Ctx(ctx).Str("event", "send_original_unread").Str("error", reader.FailureClass(err)).Msg("the message to answer was not read from Graph")
		return o, nil, nil, apperrors.ErrServiceUnavailable.WithRetryAfter(5)
	}
	return o, list, text, nil
}

// Mailbox is the mailbox the service sends from (info@).
func (s *Service) Mailbox() string { return s.mailbox }

// Respond sends p as sub's reply, reply to all or forward r (ticket 16), as
// Send sends a new message: recorded first, then Graph's draft answering
// the original from p.From, its attachments taken off, set to p (the
// original quoted below the text when r.Quote), p's attachments and a
// forward's carried ones added, then send.
func (s *Service) Respond(ctx context.Context, sub, name, key string, p Prepared, r Response) (Send, bool, error) {
	return s.send(ctx, sub, name, key, p, &r, "")
}

// Send sends p as sub (display name name) under the client's key: recorded
// first (Reserve: the earlier send of the same key answers instead,
// replayed true; a failed one is tried again), then Graph's draft with
// from and the send UUID, its attachments (an upload session from 3 MB),
// and, the address still the sender's and active, send. A step Graph
// refuses fails the send (the draft is deleted); a send Graph gave no
// clear answer to is unknown, not failed: it may have gone out, and the
// reader will find it. How it ended is recorded in time of its own.
func (s *Service) Send(ctx context.Context, sub, name, key string, p Prepared) (Send, bool, error) {
	return s.send(ctx, sub, name, key, p, nil, "")
}

// sendDraft is SendDraft: the saved draft's send.
func (s *Service) sendDraft(ctx context.Context, sub, name, key string, p Prepared, saved string) (Send, bool, error) {
	return s.send(ctx, sub, name, key, p, nil, saved)
}

// send is Send, Respond when r is a reply or a forward, and SendDraft when
// saved is a saved draft's id (sent as it is, the send UUID written on it;
// it is never deleted: a draft whose send failed stays a draft).
func (s *Service) send(ctx context.Context, sub, name, key string, p Prepared, r *Response, saved string) (Send, bool, error) {
	if s.graph == nil {
		return Send{}, false, apperrors.ErrServiceUnavailable
	}
	res, err := s.store.Reserve(ctx, sub, key, p, s.limits, s.now())
	if err != nil {
		var app *apperrors.AppError
		switch {
		case errors.Is(err, ErrMailboxRateLimited) && errors.As(err, &app):
			// Everyone is held: worth a line (no content, the limit).
			limit, _ := app.Params["limit"].(string)
			s.metrics.count("mailbox_rate_limited")
			s.metrics.mailboxLimited(limit)
			s.logger.Warn().Ctx(ctx).Str("event", "send_mailbox_limited").Str("limit", limit).Int("retry_after", app.RetryAfter).
				Msg("the mailbox's sending limit is reached; sends wait")
		case errors.Is(err, ErrRateLimited):
			s.metrics.count("rate_limited")
		}
		return Send{}, false, err
	}
	rec := res.Send
	if res.Replayed {
		s.metrics.count("replayed")
		return rec, true, Outcome(rec, s.now())
	}
	s.watchMailbox(res.Mailbox)
	if rec.Attempts > 1 {
		s.metrics.count("retried")
	}
	// fail stops the send. A saved draft's quote comes off its body first
	// (ticket 24), while the record still says sending: until the failure
	// is recorded the draft is nobody's to open or save, so no window ever
	// sees its body with the quote in it.
	fail := func(draftID string, cause error) (Send, bool, error) {
		if saved != "" && p.quote != nil {
			s.unquote(ctx, rec.ID, saved, *p.quote)
		}
		return s.fail(ctx, rec, draftID, cause)
	}

	// Graph's part runs to its end whatever the client does.
	gctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timeout)
	defer cancel()
	// As info@ the From carries no person's name: the mailbox's own shows.
	if p.asMailbox {
		name = ""
	}
	from := graph.Recipient{EmailAddress: graph.EmailAddress{Name: displayName(name), Address: p.From}}
	var draftID string
	switch {
	case saved != "":
		draftID = saved
		s.recordDraft(ctx, rec, draftID)
		// The draft is the send's before Graph is asked: while it is being
		// sent, and after unless it failed, it is not a draft (never
		// changed, never deleted).
		if err = s.record(ctx, func(ctx context.Context) error {
			return s.store.markDraftSending(ctx, saved, rec.ID, p.draftRevision, p.quoteMode())
		}); err == nil {
			err = s.graph.SetSendID(gctx, s.mailbox, draftID, rec.ID.String())
		}
		if err == nil && p.quote != nil {
			// The original goes below its body now (ticket 24); a failed
			// send takes it off again (fail).
			err = s.graph.SetBody(gctx, s.mailbox, draftID, p.quote.quoted)
		}
	case r == nil:
		draftID, err = s.graph.CreateDraft(gctx, s.mailbox, graph.Message{
			From:          &from,
			ToRecipients:  p.To,
			CcRecipients:  p.Cc,
			BccRecipients: p.Bcc,
			Subject:       &p.Subject,
			Body:          &p.Body,
			Importance:    p.Importance,
			SingleValueExtendedProperties: []graph.ExtendedProperty{
				{ID: graph.SendIDProperty, Value: rec.ID.String()},
			},
		})
		if err == nil {
			s.recordDraft(ctx, rec, draftID)
		}
	default:
		draftID, err = s.respond(gctx, rec, from, p, *r)
	}
	// What a failed send deletes: its own draft, never a saved one.
	drop := draftID
	if saved != "" {
		drop = ""
	}
	if err != nil {
		return fail(drop, err)
	}
	size := p.Size - p.AttachmentSum
	for _, f := range p.Files {
		size += int64(len(f.Data))
		if err := s.attach(gctx, draftID, f); err != nil {
			return fail(drop, err)
		}
	}
	if r != nil {
		// A forward's attachments, one at a time: read from info@, checked
		// by their content as new ones are, added again.
		for _, a := range r.Carried {
			f, err := s.carried(gctx, r.Original, a, MaxMessageSize-size)
			if err != nil {
				return fail(drop, err)
			}
			size += int64(len(f.Data))
			if err := s.attach(gctx, draftID, f); err != nil {
				return fail(drop, err)
			}
		}
		// Only the sender's attachments go: one Graph put on the draft
		// that is still there is never sent.
		if err := s.onlyOwn(gctx, draftID, len(p.Files)+len(r.Carried)); err != nil {
			return fail(draftID, err)
		}
	}

	// The address may have been released while the draft was written:
	// nothing goes out from an address that is no longer the sender's.
	// info@ itself is nobody's address: always the team's.
	active := p.asMailbox
	if !active {
		if err := s.record(ctx, func(ctx context.Context) error {
			var err error
			active, err = s.store.StillActive(ctx, rec.ID, p.From)
			return err
		}); err != nil {
			return fail(drop, err)
		}
	}
	if !active {
		return fail(drop, errAddressGone)
	}

	err = s.graph.SendDraft(gctx, s.mailbox, draftID)
	switch {
	case err == nil:
		if err := s.finish(ctx, &rec, StateSent, "", false); err != nil {
			return Send{}, false, err
		}
		s.metrics.count("sent")
		return rec, false, nil
	case graph.Refused(err):
		return fail(drop, err)
	}
	// It may have gone: never sent again, never reported failed.
	class := reader.FailureClass(err)
	s.logger.Warn().Ctx(ctx).Str("event", "send_unknown").Str("send_id", rec.ID.String()).Str("error", class).Msg("Graph gave no clear answer to a send; the reader will find it if it went")
	s.metrics.count("unknown")
	if err := s.finish(ctx, &rec, StateUnknown, class, false); err != nil {
		return Send{}, false, err
	}
	return rec, false, nil
}

// Busy answers a send of sub's under key that came while another of
// theirs is being sent: the same request still being sent is
// ErrInProgress, as Send answers it (poll the send), any other
// ErrConcurrent (one at a time; nothing is recorded).
func (s *Service) Busy(ctx context.Context, sub, key string) error {
	rec, sending, err := s.store.Sending(ctx, sub, key)
	if err != nil {
		return err
	}
	if sending {
		s.metrics.count("replayed")
		return Outcome(rec, s.now())
	}
	s.metrics.count("rate_limited")
	return ErrConcurrent
}

// watchMailbox warns once as the use of one of the mailbox's limits gets to
// NearLimit (the log line and the counter), again only after it went
// below.
func (s *Service) watchMailbox(u Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range u.of(s.limits.Mailbox) {
		near := l.max > 0 && float64(l.used) >= NearLimit*float64(l.max)
		if near && !s.near[l.name] {
			s.metrics.nearLimit(l.name)
			s.logger.Warn().Str("event", "send_mailbox_near_limit").Str("limit", l.name).Int64("used", l.used).Int64("max", l.max).
				Msg("the mailbox's sending is near its limit")
		}
		s.near[l.name] = near
	}
}

// respond writes the draft of r from from (ticket 16): Graph's reply,
// reply to all or forward; whatever Graph put on it taken off (a forward's
// attachments, a reply's inline images: only the sender's go, a forward's
// added again after the checks); then set to p: the recipients, the
// subject, the text with the original quoted below it as SkyMail writes it
// (r.Quote; Exchange's quote in the draft is never used), the importance,
// the send UUID. It answers the draft's id also when a later step failed,
// so the draft is deleted. A draft whose id Graph's answer did not give
// is left in Drafts: logged and counted, nothing sent.
func (s *Service) respond(ctx context.Context, rec Send, from graph.Recipient, p Prepared, r Response) (string, error) {
	draftID, err := s.graph.CreateResponse(ctx, s.mailbox, r.Original, r.Kind, from)
	if errors.Is(err, graph.ErrDraftUnread) {
		s.logger.Warn().Ctx(ctx).Str("event", "send_draft_orphaned").Str("send_id", rec.ID.String()).Msg("Graph made the draft but its id was not read; it is left in Drafts")
		s.metrics.draftLeft()
	}
	if err != nil {
		return "", err
	}
	s.recordDraft(ctx, rec, draftID)
	put, err := s.graph.Attachments(ctx, s.mailbox, draftID)
	if err != nil {
		return draftID, err
	}
	for _, a := range put {
		if err := s.graph.DeleteAttachment(ctx, s.mailbox, draftID, a.ID); err != nil {
			return draftID, err
		}
	}
	body := p.Body
	if r.Quote {
		body = Quoted(p.Body, r.quoted)
	} else if !strings.EqualFold(body.ContentType, ContentHTML) {
		body = graph.ItemBody{ContentType: ContentHTML, Content: plainHTML(body.Content)}
	}
	return draftID, s.graph.UpdateDraft(ctx, s.mailbox, draftID, graph.DraftChange{
		ToRecipients:  p.To,
		CcRecipients:  p.Cc,
		BccRecipients: p.Bcc,
		Subject:       p.Subject,
		Body:          &body,
		Importance:    p.Importance,
		SingleValueExtendedProperties: []graph.ExtendedProperty{
			{ID: graph.SendIDProperty, Value: rec.ID.String()},
		},
	})
}

// onlyOwn reads the draft's attachments again just before it is sent: more
// than want (the sender's and a forward's carried ones) is
// errExtraAttachment.
func (s *Service) onlyOwn(ctx context.Context, draftID string, want int) error {
	list, err := s.graph.Attachments(ctx, s.mailbox, draftID)
	if err != nil {
		return err
	}
	if len(list) > want {
		s.logger.Warn().Ctx(ctx).Str("event", "send_extra_attachment").Int("attachments", len(list)).Int("expected", want).Msg("the draft has an attachment SkyMail did not put on it; it is not sent")
		return errExtraAttachment
	}
	return nil
}

// recordDraft records where the send's draft is, as soon as it is there.
// Only the record: the send goes on without it.
func (s *Service) recordDraft(ctx context.Context, rec Send, draftID string) {
	if err := s.record(ctx, func(ctx context.Context) error { return s.store.SetDraft(ctx, rec.ID, draftID, s.now()) }); err != nil {
		s.logger.Warn().Ctx(ctx).Str("event", "send_draft_unrecorded").Str("send_id", rec.ID.String()).Str("error", reader.FailureClass(err)).Msg("the draft's id was not recorded")
	}
}

// attach adds f to the draft: in one request under 3 MB, else through an
// upload session.
func (s *Service) attach(ctx context.Context, draftID string, f File) error {
	a := graph.Attachment{Name: f.Name, ContentType: f.ContentType, ContentBytes: f.Data}
	if len(f.Data) < graph.DirectAttachmentLimit {
		return s.graph.AddAttachment(ctx, s.mailbox, draftID, a)
	}
	return s.graph.UploadAttachment(ctx, s.mailbox, draftID, a)
}

// carried reads the original's attachment a (its name and type made safe
// by Carry) for a forward, at most room bytes: a program by its content is
// errCarriedBlocked, a longer one errCarriedTooLarge.
func (s *Service) carried(ctx context.Context, original string, a graph.Attachment, room int64) (File, error) {
	body, err := s.graph.OpenAttachment(ctx, s.mailbox, original, a.ID)
	if err != nil {
		return File{}, err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, max(room, 0)+1))
	if err != nil {
		return File{}, err
	}
	if int64(len(data)) > room {
		return File{}, errCarriedTooLarge
	}
	if Blocked(a.Name, data) {
		return File{}, errCarriedBlocked
	}
	return File{Name: a.Name, ContentType: a.ContentType, Data: data}, nil
}

// record runs a write of the send's record in time of its own
// (recordTimeout), whatever the client did and whatever is left of
// Graph's time.
func (s *Service) record(ctx context.Context, write func(context.Context) error) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.recordTime)
	defer cancel()
	return write(rctx)
}

// finish records how the send ended into rec.
func (s *Service) finish(ctx context.Context, rec *Send, state, failure string, retryable bool) error {
	return s.record(ctx, func(ctx context.Context) error {
		got, err := s.store.Finish(ctx, rec.ID, state, failure, retryable, s.now())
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
	case errors.Is(cause, errCarriedBlocked), errors.Is(cause, errCarriedTooLarge), errors.Is(cause, errExtraAttachment),
		errors.Is(cause, errDraftMoved):
		class = cause.Error()
	}
	s.logger.Warn().Ctx(ctx).Str("event", event).Str("send_id", rec.ID.String()).Str("error", class).Msg("a send failed; nothing went out")
	s.metrics.count(result)
	if draftID != "" {
		if err := s.record(ctx, func(ctx context.Context) error { return s.graph.DeleteDraft(ctx, s.mailbox, draftID) }); err != nil {
			s.logger.Warn().Ctx(ctx).Str("event", "send_draft_left").Str("send_id", rec.ID.String()).Str("error", reader.FailureClass(err)).Msg("the failed send's draft was not deleted")
			s.metrics.draftLeft()
		}
	}
	if err := s.finish(ctx, &rec, StateFailed, class, passing(cause)); err != nil {
		return Send{}, false, err
	}
	return rec, false, Outcome(rec, s.now())
}

// passing says a failure may pass: Graph throttled (429), timed out (408)
// or could not serve (5xx), the request timed out, the network or the
// token failed, the database did. The same request may try such a send
// again. Graph refusing the message or the address (another 4xx,
// ErrorSendAsDenied), the address gone, a file too large or an upload
// URL off Graph's do not pass: they are only answered again.
func passing(err error) bool {
	var refused *graph.Error
	if errors.As(err, &refused) {
		return refused.Status == 429 || refused.Status == 408 || refused.Status >= 500
	}
	if errors.Is(err, errAddressGone) || errors.Is(err, graph.ErrTooLarge) || errors.Is(err, graph.ErrForeignUpload) ||
		errors.Is(err, errCarriedBlocked) || errors.Is(err, errCarriedTooLarge) || errors.Is(err, graph.ErrNotAResponse) ||
		errors.Is(err, errExtraAttachment) || errors.Is(err, graph.ErrTooManyPages) || errors.Is(err, errDraftMoved) {
		return false
	}
	switch class := reader.FailureClass(err); {
	case class == "timeout", class == "graph: network", class == "graph token", strings.HasPrefix(class, "database"):
		return true
	}
	return false
}

// Outcome is the error a send's record answers with at now: nil while it
// went or may have gone (sent, unknown, confirmed, from_mismatch), the
// reason it did not (failed), or that it is still being sent. A failure
// the same request may try again (retryable, attempts left) says when
// (Retry-After); one it may not has no Retry-After: a new message needs a
// new key.
func Outcome(rec Send, now time.Time) error {
	params := map[string]any{"send_id": rec.ID.String(), "attempts": rec.Attempts}
	switch rec.State {
	case StateSending:
		return ErrInProgress.WithParams(params).WithRetryAfter(2)
	case StateFailed:
	default:
		return nil
	}
	retry := rec.Retryable && rec.Attempts < MaxAttempts
	params["retryable"] = retry
	var e *apperrors.AppError
	switch {
	case strings.Contains(rec.Error, "ErrorSendAsDenied"):
		return ErrSendAsDenied.WithParams(params)
	case rec.Error == errAddressGone.Error():
		return mail.ErrNoActiveAddress.WithParams(params)
	case rec.Error == errCarriedBlocked.Error():
		return ErrAttachmentBlocked.WithParams(params)
	case rec.Error == errCarriedTooLarge.Error():
		params["limit_bytes"] = MaxMessageSize
		return ErrTooLarge.WithParams(params)
	case rec.Error == errDraftMoved.Error():
		return ErrDraftChanged.WithParams(params)
	case strings.HasPrefix(rec.Error, "graph: 413"):
		// Graph's own limit of a request (a saved draft's body with its
		// quote, ticket 24): too large to send so.
		params["limit_bytes"], params["part"] = graph.MaxJSONRequest, "body"
		return ErrTooLarge.WithParams(params)
	case strings.HasPrefix(rec.Error, "graph: 429"):
		e = ErrGraphBusy.WithParams(params)
	default:
		e = ErrSendFailed.WithParams(params)
	}
	if !retry {
		return e
	}
	wait := int(math.Ceil(rec.lastAttempt.Add(RetryGap).Sub(now).Seconds()))
	return e.WithRetryAfter(max(wait, 1))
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
