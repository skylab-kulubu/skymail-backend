package exchangesync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
)

// Handler takes the Exchange worker's results from skymail.alias
// (events.Handler): each in the transaction that records it as consumed, so
// a repeat (the same source and id: the worker's result id is its
// command's) has no second effect. It counts them for /v1/metrics: counts
// only, never an address.
type Handler struct {
	ask  addresses.MembershipOf
	now  func() time.Time
	logf func(string, ...any)
	logc func(context.Context, string, ...any)

	mu       sync.Mutex
	outcomes map[[2]string]int64
	failures map[string]int64
}

// NewHandler asks core with ask whether an added address's owner may still
// have it.
func NewHandler(ask addresses.MembershipOf, now func() time.Time, logf func(string, ...any)) *Handler {
	if now == nil {
		now = time.Now
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	h := &Handler{ask: ask, now: now, logf: logf, outcomes: map[[2]string]int64{}, failures: map[string]int64{}}
	h.logc = func(_ context.Context, format string, args ...any) { logf(format, args...) }
	for _, kind := range []string{exchangecmd.OutcomeAdded, exchangecmd.OutcomeRemoved, exchangecmd.OutcomeFailed} {
		for _, outcome := range addresses.ResultOutcomes {
			h.outcomes[[2]string{kind, outcome}] = 0
		}
	}
	for _, reason := range exchangecmd.Reasons {
		h.failures[reason] = 0
	}
	return h
}

// WithLogContext has the lines of an event's handling written with its
// context (the consumer span: trace_id and span_id on the line) by logc
// rather than by the Printf-like logf.
func (h *Handler) WithLogContext(logc func(ctx context.Context, format string, args ...any)) *Handler {
	if logc != nil {
		h.logc = logc
	}
	return h
}

// Subscription is skymail.alias with h.
func (h *Handler) Subscription() events.Subscription {
	return events.Subscription{Queue: exchangecmd.ResultQueue, Handle: h.Handle}
}

// Handle takes one result in tx (addresses.ApplyExchangeResult):
//
//   - not the worker's, an unknown type or schema version, data that does
//     not read, or a result that is not its command's: to the DLQ;
//   - a result of a command SkyMail no longer has: unrelated;
//   - core or the database not answering: transient (tried again, then the
//     delayed retries, then the DLQ); nothing changed.
func (h *Handler) Handle(ctx context.Context, tx pgx.Tx, e events.Event) error {
	r, err := exchangecmd.DecodeResult(e)
	if err != nil {
		return events.Permanent(err)
	}
	outcome, err := addresses.ApplyExchangeResult(ctx, tx, r, h.ask, h.now())
	switch {
	case errors.Is(err, addresses.ErrResultMismatch):
		return events.Permanent(err)
	case err != nil:
		return fmt.Errorf("exchange result %s of command %s: %w", e.ID, r.CommandID, err)
	case outcome == addresses.ResultUnknownCommand:
		h.logc(ctx, `{"event":"exchange_result","id":%q,"command":%q,"outcome":%q}`, e.ID, r.CommandID, outcome)
		return events.ErrUnrelated
	}
	events.AfterCommit(ctx, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.outcomes[[2]string{r.Outcome, outcome}]++
		if r.Outcome == exchangecmd.OutcomeFailed && outcome == addresses.ResultFailed {
			h.failures[r.Reason]++
		}
	})
	level := ""
	if outcome == addresses.ResultFailed || outcome == addresses.ResultNotConfirmed {
		level = `"level":"warn",`
	}
	h.logc(ctx, `{"event":"exchange_result",%s"id":%q,"command":%q,"result":%q,"version":%d,"already":%t,"reason":%q,"outcome":%q}`,
		level, e.ID, r.CommandID, r.Outcome, r.Version, r.Already, r.Reason, outcome)
	return nil
}

// Prometheus is the results' counts: by result and what it did, and the
// failures by reason (any increase is worth a look: the address waits for
// YK).
func (h *Handler) Prometheus() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var b strings.Builder
	b.WriteString("# TYPE skymail_exchange_results_total counter\n")
	for _, kind := range []string{exchangecmd.OutcomeAdded, exchangecmd.OutcomeRemoved, exchangecmd.OutcomeFailed} {
		for _, outcome := range addresses.ResultOutcomes {
			fmt.Fprintf(&b, "skymail_exchange_results_total{result=%q,outcome=%q} %d\n", kind, outcome, h.outcomes[[2]string{kind, outcome}])
		}
	}
	b.WriteString("# TYPE skymail_exchange_command_failures_total counter\n")
	for _, reason := range exchangecmd.Reasons {
		fmt.Fprintf(&b, "skymail_exchange_command_failures_total{reason=%q} %d\n", reason, h.failures[reason])
	}
	return b.String()
}
