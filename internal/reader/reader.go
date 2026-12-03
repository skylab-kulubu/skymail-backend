// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/bouncereader/reader.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package reader

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/graph"
)

// The reader's timing (SPEC §6.1).
const (
	// PollInterval is how often the mailbox is read.
	PollInterval = time.Minute
	// Overlap is how far before the watermark each poll starts: a message
	// Graph lists late is still read.
	Overlap = 15 * time.Minute
	// ReconcileWindow is what the nightly pass reads again, and what the
	// very first poll reads.
	ReconcileWindow = 7 * 24 * time.Hour
	// reconcileHour is the hour (Turkey's time) from which the nightly pass
	// is due.
	reconcileHour = 3
	// maxPages bounds one pass: 2000 pages of 50 is far more than 7 days of
	// the club's mail.
	maxPages = 2000
	// MaxBodyText is the plain text kept for search (SPEC §6.1: 100 KB).
	MaxBodyText = 100 << 10
)

// turkey is Turkey's time (UTC+3 all year since 2016); the nightly pass
// goes by it.
var turkey = time.FixedZone("TRT", 3*60*60)

// Reader reads one mailbox into the index. Make it with New.
type Reader struct {
	store   *Store
	graph   *graph.Client
	mailbox string
	mode    Mode
	every   time.Duration
	now     func() time.Time
	logger  zerolog.Logger
	metrics *Metrics

	sentFolder, junkFolder string
}

// Option changes a Reader.
type Option func(*Reader)

// WithClock reads the time from now (tests).
func WithClock(now func() time.Time) Option { return func(r *Reader) { r.now = now } }

// WithLogger writes to logger.
func WithLogger(logger zerolog.Logger) Option { return func(r *Reader) { r.logger = logger } }

// WithInterval polls every interval instead of PollInterval.
func WithInterval(interval time.Duration) Option { return func(r *Reader) { r.every = interval } }

// WithMetrics counts into m.
func WithMetrics(m *Metrics) Option { return func(r *Reader) { r.metrics = m } }

// New is the reader of mailbox (info@) through client, in mode.
func New(store *Store, client *graph.Client, mailbox string, mode Mode, opts ...Option) *Reader {
	r := &Reader{
		store:   store,
		graph:   client,
		mailbox: strings.ToLower(mailbox),
		mode:    mode,
		every:   PollInterval,
		now:     time.Now,
		logger:  zerolog.Nop(),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Run polls at once and then every interval until ctx ends. Off, it returns
// at once.
func (r *Reader) Run(ctx context.Context) {
	if r.mode != ModeDryRun && r.mode != ModeOn {
		return
	}
	ticker := time.NewTicker(r.every)
	defer ticker.Stop()
	for {
		_ = r.Poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Counts are what one poll did.
type Counts struct {
	Messages map[string]int64
	Classes  map[string]int64
	Hints    map[string]int64
	// Lag is how late the newest indexed message was indexed.
	Lag    time.Duration
	lagSet bool
	newest time.Time
}

func newCounts() Counts {
	return Counts{Messages: map[string]int64{}, Classes: map[string]int64{}, Hints: map[string]int64{}}
}

func (c *Counts) classified(r Result) {
	c.Classes[r.Class]++
	if r.Hint != "" {
		c.Hints[r.Hint]++
	}
}

// Poll reads the mailbox once, holding the reader's advisory lock; another
// process holding it skips this poll. It reads from Overlap before the
// watermark (the first poll: the last ReconcileWindow), then, once a night,
// the last ReconcileWindow again.
func (r *Reader) Poll(ctx context.Context) error {
	var counts Counts
	ran, err := r.store.WithLock(ctx, func(ctx context.Context) error {
		var err error
		counts, err = r.poll(ctx)
		return err
	})
	switch {
	case !ran && err == nil:
		r.metrics.poll("skipped", r.now())
		r.logger.Debug().Msg("reader: another task is polling")
	case err != nil:
		r.metrics.poll("failed", r.now())
		if ctx.Err() == nil {
			r.logger.Warn().Str("error", FailureClass(err)).Msg("reader: the poll failed; the next one tries again")
		}
	default:
		r.metrics.poll("ok", r.now())
	}
	r.metrics.add(counts)
	return err
}

func (r *Reader) poll(ctx context.Context) (Counts, error) {
	counts := newCounts()
	started := r.now()
	fail := func(err error) (Counts, error) {
		if rerr := r.store.RecordPoll(context.WithoutCancel(ctx), r.mailbox, r.mode, started, FailureClass(err)); rerr != nil {
			r.logger.Warn().Str("error", FailureClass(rerr)).Msg("reader: the failed poll could not be recorded")
		}
		return counts, err
	}
	if err := r.folders(ctx); err != nil {
		return fail(err)
	}
	state, err := r.store.State(ctx, r.mailbox, r.mode)
	if err != nil {
		return fail(err)
	}
	// The very first poll reads the last ReconcileWindow and counts as the
	// night's pass; an empty mailbox keeps no watermark and is read whole.
	first := state.Watermark == nil && state.LastReconciledAt == nil
	since := started.Add(-ReconcileWindow)
	if state.Watermark != nil {
		since = state.Watermark.Add(-Overlap)
	}
	if err := r.pass(ctx, since, state.Watermark, &counts); err != nil {
		return fail(err)
	}
	if r.mode == ModeOn && (first || r.reconcileDue(state.LastReconciledAt, started)) {
		if !first {
			if err := r.pass(ctx, started.Add(-ReconcileWindow), nil, &counts); err != nil {
				return fail(err)
			}
		}
		if err := r.store.RecordReconciled(ctx, r.mailbox, r.mode, started); err != nil {
			return fail(err)
		}
		r.metrics.reconcile()
	}
	if err := r.store.RecordPoll(ctx, r.mailbox, r.mode, started, ""); err != nil {
		return counts, err
	}
	if counts.Messages["indexed"]+counts.Messages["duplicate"]+counts.Messages["would_index"] > 0 {
		ev := r.logger.Info().Str("mode", string(r.mode))
		for k, v := range counts.Messages {
			ev = ev.Int64(k, v)
		}
		for k, v := range counts.Classes {
			ev = ev.Int64("class_"+k, v)
		}
		ev.Msg("reader: read the mailbox")
	}
	return counts, nil
}

// reconcileDue says the nightly pass is due: it is past reconcileHour in
// Turkey and the last one was on an earlier day.
func (r *Reader) reconcileDue(last *time.Time, now time.Time) bool {
	local := now.In(turkey)
	if local.Hour() < reconcileHour {
		return false
	}
	if last == nil {
		return true
	}
	y1, m1, d1 := last.In(turkey).Date()
	y2, m2, d2 := local.Date()
	return y1 != y2 || m1 != m2 || d1 != d2
}

// folders reads the ids of Sent Items and Junk Email once: an item in the
// first was sent from the mailbox, one in the second is junk.
func (r *Reader) folders(ctx context.Context) error {
	if r.sentFolder != "" && r.junkFolder != "" {
		return nil
	}
	sent, err := r.graph.FolderID(ctx, r.mailbox, graph.FolderSentItems)
	if err != nil {
		return err
	}
	junk, err := r.graph.FolderID(ctx, r.mailbox, graph.FolderJunk)
	if err != nil {
		return err
	}
	r.sentFolder, r.junkFolder = sent, junk
	return nil
}

// pass reads every message received at or after since, page by page, and
// moves the watermark after each page. previous is the watermark the poll
// started from: a dry run counts only what came after it, so the overlap is
// not counted twice.
func (r *Reader) pass(ctx context.Context, since time.Time, previous *time.Time, counts *Counts) error {
	link := r.graph.MessagesSince(r.mailbox, since)
	for pages := 0; ; pages++ {
		if pages == maxPages {
			return errors.New("reader: too many pages in one pass")
		}
		page, err := r.graph.Messages(ctx, link)
		if err != nil {
			return err
		}
		var newest time.Time
		if err := r.page(ctx, page.Messages, previous, counts, &newest); err != nil {
			return err
		}
		if !newest.IsZero() {
			if err := r.store.Advance(ctx, r.mailbox, r.mode, newest); err != nil {
				return err
			}
		}
		if page.Next == "" {
			return nil
		}
		link = page.Next
	}
}

func (r *Reader) page(ctx context.Context, messages []graph.Message, previous *time.Time, counts *Counts, newest *time.Time) error {
	ids := make([]string, 0, len(messages))
	for _, m := range messages {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	known, err := r.store.Known(ctx, ids)
	if err != nil {
		return err
	}
	for _, m := range messages {
		if m.ID == "" || m.ReceivedDateTime == nil {
			continue
		}
		if m.ReceivedDateTime.After(*newest) {
			*newest = *m.ReceivedDateTime
		}
		if m.Draft() {
			counts.Messages["draft"]++
			continue
		}
		it := r.item(m)
		if k, ok := known[m.ID]; ok {
			counts.Messages["known"]++
			if r.mode == ModeOn && k.Junk != it.Junk {
				if err := r.store.SetJunk(ctx, k.ID, it.Junk); err != nil {
					return err
				}
				counts.Messages["junk_changed"]++
			}
			continue
		}
		if r.mode == ModeDryRun {
			if previous != nil && !it.ReceivedAt.After(*previous) {
				continue
			}
			res, err := r.store.Classify(ctx, r.mailbox, it)
			if err != nil {
				return err
			}
			counts.Messages["would_index"]++
			if !res.Duplicate {
				counts.classified(res.Result)
			}
			continue
		}
		text, err := r.graph.BodyText(ctx, r.mailbox, m.ID)
		switch {
		case errors.Is(err, graph.ErrGone):
			counts.Messages["gone"]++
			continue
		case errors.Is(err, graph.ErrTooLarge):
			counts.Messages["body_too_large"]++
			text = ""
		case err != nil:
			return err
		}
		it.BodyText = graph.Truncate(text, MaxBodyText)
		res, err := r.store.Index(ctx, r.mailbox, it)
		if dataError(err) {
			// A message the index cannot hold must not stop the reader for
			// good: it is counted and passed over (it stays in info@).
			counts.Messages["unindexable"]++
			r.logger.Warn().Str("error", FailureClass(err)).Msg("reader: a message could not be indexed; passed over")
			continue
		}
		if err != nil {
			return err
		}
		if res.Duplicate {
			counts.Messages["duplicate"]++
			continue
		}
		counts.Messages["indexed"]++
		counts.classified(res.Result)
		if it.ReceivedAt.After(counts.newest) {
			counts.newest = it.ReceivedAt
			counts.Lag = r.now().Sub(it.ReceivedAt)
			counts.lagSet = true
		}
	}
	return nil
}

// item is m as the index keeps it.
func (r *Reader) item(m graph.Message) Item {
	it := Item{
		GraphID:           m.ID,
		InternetMessageID: strings.TrimSpace(graph.Truncate(m.InternetMessageID, 998)),
		Direction:         DirectionReceived,
		ReceivedAt:        m.ReceivedDateTime.UTC(),
		Preview:           graph.Truncate(m.BodyPreview, 1024),
		Importance:        "normal",
		To:                emailAddresses(m.ToRecipients),
		Cc:                emailAddresses(m.CcRecipients),
	}
	if m.ParentFolderID != "" && m.ParentFolderID == r.sentFolder {
		it.Direction = DirectionSent
		it.Bcc = emailAddresses(m.BccRecipients)
	}
	if m.Subject != nil {
		it.Subject = graph.Truncate(*m.Subject, 4096)
	}
	if m.From != nil {
		it.From = address(m.From.EmailAddress.Address)
		it.FromName = graph.Truncate(m.From.EmailAddress.Name, 512)
	}
	if m.Sender != nil {
		it.Sender = address(m.Sender.EmailAddress.Address)
	}
	if m.HasAttachments != nil {
		it.HasAttachments = *m.HasAttachments
	}
	switch m.Importance {
	case "low", "high":
		it.Importance = m.Importance
	}
	if scl := firstNonEmpty(m.Header(graph.HeaderSCL), m.Property(graph.SCLProperty)); scl != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(scl)); err == nil && n >= -1 && n <= 9 {
			it.SCL = &n
		}
	}
	it.Junk = (m.ParentFolderID != "" && m.ParentFolderID == r.junkFolder) || (it.SCL != nil && *it.SCL >= 5)
	it.P2Bcc = strings.EqualFold(strings.TrimSpace(m.Header(graph.HeaderP2Type)), "Bcc")
	if id, err := uuid.Parse(strings.TrimSpace(m.Property(graph.SendIDProperty))); err == nil {
		it.SendID = &id
	}
	if ids := graph.MessageIDs(clean(firstNonEmpty(m.Header(graph.HeaderInReplyTo), m.Property(graph.InReplyToProperty)))); len(ids) > 0 {
		it.InReplyTo = ids[0]
	}
	refs := graph.MessageIDs(clean(firstNonEmpty(m.Header(graph.HeaderReferences), m.Property(graph.ReferencesProperty))))
	if len(refs) > 100 {
		// The nearest hundred: a reply is placed by the last ones.
		refs = refs[len(refs)-100:]
	}
	it.References = refs
	return it
}

// address is an address as the index keeps it: trimmed, lower-case, valid
// UTF-8 without NUL (PostgreSQL text and jsonb take no NUL).
func address(raw string) string {
	return graph.Truncate(strings.ToLower(strings.TrimSpace(raw)), 320)
}

// clean is a header value PostgreSQL can hold.
func clean(raw string) string { return graph.Truncate(raw, 64<<10) }

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func emailAddresses(rs []graph.Recipient) []graph.EmailAddress {
	out := []graph.EmailAddress{}
	seen := map[string]bool{}
	for _, r := range rs {
		a := address(r.EmailAddress.Address)
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, graph.EmailAddress{Name: graph.Truncate(r.EmailAddress.Name, 512), Address: a})
	}
	return out
}

// dataError says err is PostgreSQL refusing the data (SQLSTATE class 22,
// a data exception, or 23, a constraint): the message, not the database,
// is at fault.
func dataError(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23"))
}

// FailureClass is what a failure may be logged and recorded as: Graph's
// status and error code, a database error's SQLSTATE, a timeout, or a
// fixed message of this package. Never an address, a subject or a URL.
func FailureClass(err error) string {
	var refused *graph.Error
	var pgErr *pgconn.PgError
	var urlErr *url.Error
	switch {
	case err == nil:
		return ""
	case errors.As(err, &refused):
		return refused.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, graph.ErrToken):
		return "graph token"
	case errors.Is(err, graph.ErrForeignLink), errors.Is(err, graph.ErrTooLarge), errors.Is(err, graph.ErrGone):
		return err.Error()
	case errors.As(err, &pgErr):
		return "database " + pgErr.Code
	case errors.As(err, &urlErr):
		return "graph: network"
	case strings.HasPrefix(err.Error(), "graph: "):
		return "graph: network"
	case strings.HasPrefix(err.Error(), "reader: "):
		return err.Error()
	default:
		return "database"
	}
}
