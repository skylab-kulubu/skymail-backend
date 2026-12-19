// Package coreevents is what SkyMail does with core's member events
// (ADR 0071, ADR 0100, docs/core-events.md): an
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
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skymail-backend/internal/accessgate"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/membership"
)

const (
	// Queue is SkyMail's queue of core's events; ops declares it and binds
	// it to core.events' core.member.*, core.yk.* and core.account.*.
	Queue = "skymail.core"
	// Source is the CloudEvents source of core's events (core's fixed,
	// absolute URI; ADR 0071).
	Source = "https://api.yildizskylab.com"
	// SchemaVersion is the data's schema version SkyMail reads.
	SchemaVersion = 1
)

// TypeErasureStarted is core starting to erase an account: irreversible,
// the person's last event. Besides the check, it blocks the person on /v1
// (accessgate).
const TypeErasureStarted = "com.yildizskylab.core.account.erasure_started"

// TypeMemberJoined and TypeYKJoined are a person joining the club or YK;
// besides the check, SkyMail asks core about their account (accountAccess).
const (
	TypeMemberJoined = "com.yildizskylab.core.member.joined"
	TypeYKJoined     = "com.yildizskylab.core.yk.joined"
)

// TypeAccountDisabled and TypeAccountEnabled are Keycloak's account turned
// off and on again (core's normalised event; Microsoft Entra's continuous
// access evaluation pattern). SkyMail asks core what holds now and blocks
// the person on /v1 or takes the block away (accessgate; an erasure's block
// stays).
const (
	TypeAccountDisabled = "com.yildizskylab.core.account.disabled"
	TypeAccountEnabled  = "com.yildizskylab.core.account.enabled"
)

// Types are core's membership and access events. The erasure command
// has a separate data contract and switch (TypeErasureRequested). Other
// unknown types are acknowledged without recording them.
var Types = map[string]bool{
	TypeMemberJoined:                    true,
	"com.yildizskylab.core.member.left": true,
	TypeYKJoined:                        true,
	"com.yildizskylab.core.yk.left":     true,
	TypeErasureStarted:                  true,
	TypeAccountDisabled:                 true,
	TypeAccountEnabled:                  true,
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

// Accounts is core's answer about a person (core.Client.Resolve).
type Accounts interface {
	Resolve(ctx context.Context, subs []string) ([]core.Member, error)
}

// Access is the gate's record of a disabled account (accessgate.BlockDisabled
// and accessgate.Unblock in the event's transaction by default).
type Access interface {
	Disable(ctx context.Context, tx pgx.Tx, sub string, now time.Time) error
	Enable(ctx context.Context, tx pgx.Tx, sub string) error
}

type txAccess struct{}

func (txAccess) Disable(ctx context.Context, tx pgx.Tx, sub string, now time.Time) error {
	return accessgate.BlockDisabled(ctx, tx, sub, now)
}

func (txAccess) Enable(ctx context.Context, tx pgx.Tx, sub string) error {
	return accessgate.Unblock(ctx, tx, sub)
}

// Handler acts on core's events and counts them for /v1/metrics. Counts
// only, never a person.
type Handler struct {
	erasure  *erasureHandler
	person   Person
	block    Blocker
	accounts Accounts
	access   Access
	now      func() time.Time
	logf     func(string, ...any)
	logc     func(context.Context, string, ...any)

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
	h := &Handler{person: person, block: blockInTx, access: txAccess{}, now: now, logf: logf, events: map[string]int64{}, outcomes: map[string]int64{}}
	h.logc = func(_ context.Context, format string, args ...any) { logf(format, args...) }
	// Every series of a known type and outcome is there from the start, at
	// 0: a rate over it has a first sample, and an alert on it is not
	// silent until the first event.
	h.events[TypeErasureRequested+"\x00completed"] = 0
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

// WithAccounts asks core about the person of core.account.disabled and
// core.account.enabled with accounts (core.Client; without it those events
// fail as transient: SkyMail does not start the consumer without CORE_URL).
func (h *Handler) WithAccounts(accounts Accounts) *Handler {
	h.accounts = accounts
	return h
}

// WithAccess records disabled accounts' blocks with access instead (tests).
func (h *Handler) WithAccess(access Access) *Handler {
	h.access = access
	return h
}

// WithBlocker records blocks with block instead (tests).
func (h *Handler) WithBlocker(block Blocker) *Handler {
	h.block = block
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

// Subscription is skymail.core with h.
func (h *Handler) Subscription() events.Subscription {
	return events.Subscription{Queue: Queue, Decode: h.decodeCoreMessage, Handle: h.Handle}
}

// Handle checks the event's person (events.Handler) in tx, the
// transaction that records the event as consumed: the record and the
// address changes commit together, or neither (ADR 0071).
//
//   - Not core's (another source), an unknown schema version, data without a
//     person: to the DLQ.
//   - A type SkyMail does not know, a person who owns no active address,
//     the check off: unrelated.
//   - core.account.disabled and core.account.enabled block or unblock the
//     person by core's answer (accountAccess), and are always recorded;
//     core.member.joined and core.yk.joined do the same when SkyMail can
//     ask core (WithAccounts).
//   - core.account.erasure_started blocks the person on /v1 first
//     (accessgate.Block, in tx), whoever they are and whatever the check's
//     mode: that event is always recorded, its person checked as any
//     other's.
//   - core or the database not answering, or the release lock another
//     release holds: transient (tried again, then the delayed retries, then
//     the DLQ); nothing changed.
func (h *Handler) Handle(ctx context.Context, tx pgx.Tx, e events.Event) error {
	if e.Type == TypeErasureRequested {
		return h.erase(ctx, tx, e)
	}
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
	// A person who joins again is asked about their account too: core
	// publishes core.account.enabled only while it records them, so one
	// turned off, gone from every Group and turned on again before coming
	// back would otherwise keep their block (the record holds digests only:
	// SkyMail cannot ask core about it on its own).
	joined := e.Type == TypeMemberJoined || e.Type == TypeYKJoined
	account := e.Type == TypeAccountDisabled || e.Type == TypeAccountEnabled || (joined && h.accounts != nil)
	if account {
		if err := h.accountAccess(ctx, tx, d.Sub); err != nil {
			return err
		}
	}
	report, err := h.person.Person(ctx, tx, d.Sub, h.now())
	switch {
	case errors.Is(err, membership.ErrOff):
		return h.unrelated(ctx, e.Type, "check_off", erasing || account)
	case err != nil:
		// membership's and core's errors name nobody.
		return fmt.Errorf("checking the event's person: %w", err)
	case !report.Owner:
		return h.unrelated(ctx, e.Type, "no_address", erasing || account)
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
		h.logc(ctx, `{"event":"core_member_event","type":%q,"id":%q,"mode":%q,"outcomes":%s}`, e.Type, e.ID, string(report.Mode), outcomes)
	})
	return nil
}

// accountAccess applies core.account.disabled or core.account.enabled by
// core's answer now, whichever came: the order of events does not matter. A
// disabled account is blocked, an enabled one unblocked (an erasure's block
// stays); a person core no longer knows or is erasing is the erasure's
// business. core not answering is transient.
func (h *Handler) accountAccess(ctx context.Context, tx pgx.Tx, sub string) error {
	if h.accounts == nil {
		return errors.New("asking core about the event's account: CORE_URL is not set")
	}
	answers, err := h.accounts.Resolve(ctx, []string{sub})
	if err != nil {
		// core's errors name nobody.
		return fmt.Errorf("asking core about the event's account: %w", err)
	}
	if len(answers) != 1 {
		return errors.New("asking core about the event's account: no answer")
	}
	switch m := answers[0]; {
	case !m.Found || m.Erasing:
		return nil
	case !m.Enabled:
		if err := h.access.Disable(ctx, tx, sub, h.now()); err != nil {
			return fmt.Errorf("blocking the event's account: %w", err)
		}
	default:
		if err := h.access.Enable(ctx, tx, sub); err != nil {
			return fmt.Errorf("unblocking the event's account: %w", err)
		}
	}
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
