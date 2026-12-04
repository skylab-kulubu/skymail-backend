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

// Types are the CloudEvents types SkyMail acts on: every type core
// publishes today (reverse DNS; the routing key is the type without
// com.yildizskylab.). Any other type core may add later is unrelated
// (acked, not recorded).
var Types = map[string]bool{
	"com.yildizskylab.core.member.joined":           true,
	"com.yildizskylab.core.member.left":             true,
	"com.yildizskylab.core.yk.joined":               true,
	"com.yildizskylab.core.yk.left":                 true,
	"com.yildizskylab.core.account.erasure_started": true,
}

// Person is one person's check (membership.Job.Person).
type Person interface {
	Person(ctx context.Context, sub string, now time.Time) (membership.PersonReport, error)
}

// data is the events' data, schema version 1: the person and the version of
// the change (not read: SkyMail asks core what holds now).
type data struct {
	Sub     string `json:"sub"`
	Version int64  `json:"version"`
}

// Handler acts on core's events and counts them for /v1/metrics. Counts
// only, never a person.
type Handler struct {
	person Person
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
	return &Handler{person: person, now: now, logf: logf, events: map[string]int64{}, outcomes: map[string]int64{}}
}

// Subscription is skymail.core with h.
func (h *Handler) Subscription() events.Subscription {
	return events.Subscription{Queue: Queue, Handle: h.Handle}
}

// Handle checks the event's person (events.Handler). The person's check
// writes through the address store in transactions of its own, not tx: the
// consumed event's record and the address change are not one transaction
// (a deviation on purpose, core's core.forms makes the same one). What
// closes the gap is the rule being safe to repeat: an event handed over
// again finds the addresses as the first left them and changes nothing.
//
//   - Not core's (another source), an unknown schema version, data without a
//     person: to the DLQ.
//   - A type SkyMail does not know, a person who owns no active address,
//     the check off: unrelated.
//   - core or the database not answering: transient (tried again, then the
//     delayed retries, then the DLQ); nothing core did not answer for
//     changed.
func (h *Handler) Handle(ctx context.Context, _ pgx.Tx, e events.Event) error {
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
	report, err := h.person.Person(ctx, d.Sub, h.now())
	switch {
	case errors.Is(err, membership.ErrOff):
		h.count(e.Type, "check_off")
		return events.ErrUnrelated
	case err != nil:
		// membership's and core's errors name nobody.
		return fmt.Errorf("checking the event's person: %w", err)
	case !report.Owner:
		h.count(e.Type, "no_address")
		return events.ErrUnrelated
	}
	h.count(e.Type, "checked")
	h.mu.Lock()
	for outcome, n := range report.Outcomes {
		h.outcomes[outcome] += int64(n)
	}
	h.mu.Unlock()
	outcomes, _ := json.Marshal(report.Outcomes)
	h.logf(`{"event":"core_member_event","type":%q,"id":%q,"mode":%q,"outcomes":%s}`, e.Type, e.ID, string(report.Mode), outcomes)
	return nil
}

func (h *Handler) count(eventType, result string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !Types[eventType] {
		eventType = "other"
	}
	h.events[eventType+"\x00"+result]++
}

// Prometheus is the events SkyMail acted on, by type and result
// (checked, no_address, check_off, unknown_type), and the outcomes their
// checks met (addresses.Outcome…, release_held).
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
