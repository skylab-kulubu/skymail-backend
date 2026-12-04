// Package coreevents is what SkyMail does with core's member events
// (ADR-0071's and ADR-0100's 2026-12-04 addenda, docs/core-events.md): an
// event on skymail.core names a person whose relations with the club
// changed (core.member.*, core.yk.*, core.account.*); when the person owns
// an active address, SkyMail asks core what holds now and applies the
// hourly check's rule to that person alone (membership.Job.Person). The
// event is a hint, the decision is taken on core's answer: the order of
// events does not matter, and the hourly check stays as the safety net.
package coreevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/skylab-kulubu/skymail-backend/internal/accessgate"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/events"
	"github.com/skylab-kulubu/skymail-backend/internal/membership"
)

const (
	// Queue is SkyMail's queue of core's events; ops declares it and binds
	// it to core.events' core.member.*, core.yk.* and core.account.*.
	Queue = "skymail.core"
	// Source is the CloudEvents source of core's events (core's fixed,
	// absolute URI; ADR-0071's catalogue addendum of 2026-12-04).
	Source = "https://api.yildizskylab.com"
	// SchemaVersion is the data's schema version SkyMail reads.
	SchemaVersion = 1
)

// TypeErasureStarted is core starting to erase an account: irreversible,
// the person's last event. Besides the check, it blocks the person on /v1
// (accessgate).
const TypeErasureStarted = "com.yildizskylab.core.account.erasure_started"

// Types are the CloudEvents types SkyMail acts on: every type core
// publishes today (reverse DNS; the routing key is the type without
// com.yildizskylab.). Any other type core may add later is unrelated
// (acked, not recorded).
var Types = map[string]bool{
	"com.yildizskylab.core.member.joined": true,
	"com.yildizskylab.core.member.left":   true,
	"com.yildizskylab.core.yk.joined":     true,
	"com.yildizskylab.core.yk.left":       true,
	TypeErasureStarted:                    true,
}

// results are what an event of a type SkyMail knows can come to (Prometheus'
// result); a type it does not know is unknown_type.
var results = []string{"checked", "no_address", "check_off"}

// outcomes are what a check can do to an address (addresses.Outcome…,
// membership.OutcomeHeld): their series start at 0.
var outcomes = []string{
	addresses.OutcomeUnchanged, addresses.OutcomeAccountGone, addresses.OutcomeNotAMember, addresses.OutcomeErasing,
	addresses.OutcomeDisabled, addresses.OutcomeQuestionOpened, addresses.OutcomeQuestionClosed, addresses.OutcomeMoved,
	membership.OutcomeHeld,
}

// Person is one person's check (membership.Job.Person), in the
// transaction that records the event as consumed.
type Person interface {
	Person(ctx context.Context, tx pgx.Tx, sub string, now time.Time) (membership.PersonReport, error)
}

// data is the events' data, schema version 1: the person and the version of
// the change (not read: SkyMail asks core what holds now).
type data struct {
	Sub     string `json:"sub"`
	Version int64  `json:"version"`
}

// Blocker records that a person's account is being erased (accessgate.Block
// in the event's transaction by default).
type Blocker func(ctx context.Context, tx pgx.Tx, sub string, now time.Time) error

func blockInTx(ctx context.Context, tx pgx.Tx, sub string, now time.Time) error {
	return accessgate.Block(ctx, tx, sub, accessgate.SourceCoreEvent, now)
}

// Handler acts on core's events and counts them for /v1/metrics. Counts
// only, never a person.
type Handler struct {
	person Person
	block  Blocker
	now    func() time.Time
	logf   func(string, ...any)

	mu       sync.Mutex
	events   map[string]int64
	outcomes map[string]int64
}

// NewHandler checks the people of core's events with person.
func NewHandler(person Person, now func() time.Time, logf func(string, ...any)) *Handler {
	if now == nil {
		now = time.Now
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	h := &Handler{person: person, block: blockInTx, now: now, logf: logf, events: map[string]int64{}, outcomes: map[string]int64{}}
	// Every series of a known type and outcome is there from the start, at
	// 0: a rate over it has a first sample, and an alert on it is not
	// silent until the first event.
	for t := range Types {
		for _, result := range results {
			h.events[t+"\x00"+result] = 0
		}
	}
	for _, outcome := range outcomes {
		h.outcomes[outcome] = 0
	}
	return h
}

// WithBlocker records blocks with block instead (tests).
func (h *Handler) WithBlocker(block Blocker) *Handler {
	h.block = block
	return h
}

// Subscription is skymail.core with h.
func (h *Handler) Subscription() events.Subscription {
	return events.Subscription{Queue: Queue, Handle: h.Handle}
}

// Handle checks the event's person (events.Handler) in tx, the
// transaction that records the event as consumed: the record and the
// address changes commit together, or neither (ADR-0071 karar 6).
//
//   - Not core's (another source), an unknown schema version, data without a
//     person: to the DLQ.
//   - A type SkyMail does not know, a person who owns no active address,
//     the check off: unrelated.
//   - core.account.erasure_started blocks the person on /v1 first
//     (accessgate.Block, in tx), whoever they are and whatever the check's
//     mode: that event is always recorded, its person checked as any
//     other's.
//   - core or the database not answering, or the release lock another
//     release holds: transient (tried again, then the delayed retries, then
//     the DLQ); nothing changed.
func (h *Handler) Handle(ctx context.Context, tx pgx.Tx, e events.Event) error {
	if e.Source != Source {
		return events.Permanent(fmt.Errorf("source %q is not core's", e.Source))
	}
	if e.DataSchema != "" {
		if v, ok := e.SchemaVersion(); !ok || v != SchemaVersion {
			return events.Permanent(fmt.Errorf("dataschema %q is not version %d", e.DataSchema, SchemaVersion))
		}
	}
	if !Types[e.Type] {
		h.count(e.Type, "unknown_type")
		return events.ErrUnrelated
	}
	var d data
	if err := json.Unmarshal(e.Data, &d); err != nil {
		return events.Permanent(errors.New("data is not the member event's"))
	}
	sub, err := uuid.Parse(d.Sub)
	if err != nil || sub == uuid.Nil || sub.String() != d.Sub {
		return events.Permanent(errors.New("data has no person (sub)"))
	}
	erasing := e.Type == TypeErasureStarted
	if erasing {
		if err := h.block(ctx, tx, d.Sub, h.now()); err != nil {
			return fmt.Errorf("blocking the event's person: %w", err)
		}
	}
	report, err := h.person.Person(ctx, tx, d.Sub, h.now())
	switch {
	case errors.Is(err, membership.ErrOff):
		return h.unrelated(ctx, e.Type, "check_off", erasing)
	case err != nil:
		// membership's and core's errors name nobody.
		return fmt.Errorf("checking the event's person: %w", err)
	case !report.Owner:
		return h.unrelated(ctx, e.Type, "no_address", erasing)
	}
	// Counted and told once the transaction commits: an attempt that
	// rolls back (the commit failing, a later step) is tried again and
	// counts then.
	events.AfterCommit(ctx, func() {
		h.count(e.Type, "checked")
		h.mu.Lock()
		for outcome, n := range report.Outcomes {
			h.outcomes[outcome] += int64(n)
		}
		h.mu.Unlock()
		outcomes, _ := json.Marshal(report.Outcomes)
		h.logf(`{"event":"core_member_event","type":%q,"id":%q,"mode":%q,"outcomes":%s}`, e.Type, e.ID, string(report.Mode), outcomes)
	})
	return nil
}

// unrelated is an event whose person is not checked (result check_off or
// no_address): unrelated, unless it blocked its person, which commits.
func (h *Handler) unrelated(ctx context.Context, eventType, result string, blocked bool) error {
	if !blocked {
		h.count(eventType, result)
		return events.ErrUnrelated
	}
	events.AfterCommit(ctx, func() { h.count(eventType, result) })
	return nil
}

// count counts an event of eventType, its CloudEvents type as core sent it
// (only core publishes on core.events, and the source is checked first):
// the label is always a CloudEvents type, a type SkyMail does not know too.
func (h *Handler) count(eventType, result string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events[eventType+"\x00"+result]++
}

// Prometheus is the events SkyMail acted on, by CloudEvents type and result
// (checked, no_address, check_off, unknown_type), and the outcomes their
// checks met (addresses.Outcome…, release_held). Every known type's and
// outcome's series start at 0.
func (h *Handler) Prometheus() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var b strings.Builder
	b.WriteString("# HELP skymail_core_events_total core's member events SkyMail handled, by type and result.\n# TYPE skymail_core_events_total counter\n")
	keys := make([]string, 0, len(h.events))
	for k := range h.events {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		t, result, _ := strings.Cut(k, "\x00")
		fmt.Fprintf(&b, "skymail_core_events_total{type=%q,result=%q} %d\n", t, result, h.events[k])
	}
	b.WriteString("# HELP skymail_core_event_outcomes_total What the checks of core's member events did to addresses, by outcome.\n# TYPE skymail_core_event_outcomes_total counter\n")
	keys = keys[:0]
	for k := range h.outcomes {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "skymail_core_event_outcomes_total{outcome=%q} %d\n", k, h.outcomes[k])
	}
	return b.String()
}
