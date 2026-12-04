package exchangecmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skylab-kulubu/skymail-backend/internal/events"
)

// ContentType is the AMQP content-type of every message: in binary mode it
// is the data's (datacontenttype).
const ContentType = "application/json"

// The CloudEvents attributes' header names in binary mode ("_", the
// binding's separator).
const (
	headerSpecVersion = "cloudEvents_specversion"
	headerID          = "cloudEvents_id"
	headerSource      = "cloudEvents_source"
	headerType        = "cloudEvents_type"
	headerTime        = "cloudEvents_time"
	headerDataSchema  = "cloudEvents_dataschema"
	headerTraceParent = "cloudEvents_traceparent"
)

// Command is one command, decoded or to encode. It names no address: the
// worker reads it from the command's record (Claim).
type Command struct {
	// ID is the exchange_commands row's id: the CloudEvents id, the AMQP
	// message-id and the claim check (ClaimPath); the same on every publish
	// of the row.
	ID        uuid.UUID
	Operation Operation
	// Version is the address's command sequence: each command of an
	// address has a larger one, and its result carries it back.
	Version int64
	// CreatedAt is the CloudEvents time; ExpiresAt is after which the
	// worker does not apply it (CreatedAt + CommandLifetime).
	CreatedAt time.Time
	ExpiresAt time.Time
	// TraceParent is the W3C traceparent of the request that caused it;
	// empty in background work.
	TraceParent string
}

// Type is the command's CloudEvents type.
func (c Command) Type() string { return CloudType(c.Operation.Key()) }

// Expired says whether c may no longer be applied at now.
func (c Command) Expired(now time.Time) bool { return !now.Before(c.ExpiresAt) }

// commandData is a command's data, schema version 1.
type commandData struct {
	Version   int64  `json:"version"`
	ExpiresAt string `json:"expires_at"`
}

// EncodeCommand is c as the backend publishes it on CommandExchange: its
// routing key and the AMQP message.
func EncodeCommand(c Command) (string, amqp.Publishing, error) {
	if !c.Operation.Valid() {
		return "", amqp.Publishing{}, fmt.Errorf("exchangecmd: operation %q", c.Operation)
	}
	if c.ID == uuid.Nil || c.Version < 1 || c.CreatedAt.IsZero() || c.ExpiresAt.IsZero() {
		return "", amqp.Publishing{}, errors.New("exchangecmd: a command needs an id, a version, a time and an expiry")
	}
	body, err := json.Marshal(commandData{Version: c.Version, ExpiresAt: formatTime(c.ExpiresAt)})
	if err != nil {
		return "", amqp.Publishing{}, err
	}
	routingKey := c.Operation.Key()
	return routingKey, publishing(c.ID, routingKey, CommandSource, CommandAppID, c.CreatedAt, c.TraceParent, body), nil
}

// publishing is the AMQP message of a binary-mode CloudEvent.
func publishing(id uuid.UUID, key, source, appID string, at time.Time, traceParent string, body []byte) amqp.Publishing {
	headers := amqp.Table{
		headerSpecVersion: "1.0",
		headerID:          id.String(),
		headerSource:      source,
		headerType:        CloudType(key),
		headerTime:        formatTime(at),
		headerDataSchema:  DataSchema(key),
	}
	if traceParent != "" {
		headers[headerTraceParent] = traceParent
	}
	return amqp.Publishing{
		Headers:      headers,
		ContentType:  ContentType,
		DeliveryMode: amqp.Persistent,
		MessageId:    id.String(),
		Type:         CloudType(key),
		AppId:        appID,
		Timestamp:    at.UTC(),
		Body:         body,
	}
}

// formatTime is a time as the messages carry it: RFC 3339, UTC.
func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// ErrNotACommand is a delivery the worker cannot report on: not SkyMail's,
// not a command type, an id that is no UUID, an unknown schema version, or
// data without a version. It goes to the DLQ without a result.
var ErrNotACommand = errors.New("exchangecmd: not a command the worker can answer")

// CommandError is a command the worker can name (its id, operation and
// version) but not apply, for good: it answers with a failed result of
// Reason. The text names no address.
type CommandError struct {
	Command Command
	Reason  string
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("command %s: %s", e.Command.ID, e.Reason)
}

// DecodeCommand reads a command from e (events.DecodeCloudEvent's).
// ErrNotACommand (wrapped) or a *CommandError when it cannot be applied.
// Whether it expired is the caller's (Command.Expired): it is asked again
// before each try. Fields of the data it does not know are left alone
// (tolerant reader).
func DecodeCommand(e events.Event) (Command, error) {
	if e.Source != CommandSource {
		return Command{}, fmt.Errorf("%w: source %q", ErrNotACommand, e.Source)
	}
	op, ok := operationOf(e.Type)
	if !ok {
		return Command{}, fmt.Errorf("%w: type %q", ErrNotACommand, e.Type)
	}
	id, err := uuid.Parse(e.ID)
	if err != nil {
		return Command{}, fmt.Errorf("%w: id is not a UUID", ErrNotACommand)
	}
	if e.DataSchema != DataSchema(op.Key()) {
		return Command{}, fmt.Errorf("%w: dataschema %q", ErrNotACommand, e.DataSchema)
	}
	var d commandData
	if err := json.Unmarshal(e.Data, &d); err != nil || d.Version < 1 {
		return Command{}, fmt.Errorf("%w: data without a version", ErrNotACommand)
	}
	c := Command{ID: id, Operation: op, Version: d.Version, CreatedAt: e.Time, TraceParent: e.TraceParent}
	fail := func(reason string) (Command, error) { return c, &CommandError{Command: c, Reason: reason} }
	expires, err := time.Parse(time.RFC3339Nano, d.ExpiresAt)
	if err != nil {
		return fail(ReasonRejected)
	}
	c.ExpiresAt = expires.UTC()
	return c, nil
}

// Claim is a command's record as SkyMail's API gives it to the worker (GET
// ClaimPath, while the command is live): the claim check's other half. The
// address is the only personal datum the worker ever holds; it never goes
// into a log line, a metric or a result.
type Claim struct {
	ID        uuid.UUID `json:"id"`
	Operation Operation `json:"operation"`
	Address   string    `json:"address"`
	Version   int64     `json:"version"`
}

// String keeps the address out of a log line.
func (c Claim) String() string {
	return fmt.Sprintf("exchangecmd.Claim{%s %s v%d}", c.ID, c.Operation, c.Version)
}

// GoString keeps %#v from printing the address.
func (c Claim) GoString() string { return c.String() }

// Check says whether claim is cmd's record and its address an alias the
// worker may set on domain (its mailbox's): a *CommandError of
// ReasonRejected when the record is another command's, or another
// operation or version of it, ReasonInvalidAlias when the address is not a
// club address on domain or a reserved name. The text names no address.
func (c Claim) Check(cmd Command, domain string) error {
	if c.ID != cmd.ID || c.Operation != cmd.Operation || c.Version != cmd.Version {
		return &CommandError{Command: cmd, Reason: ReasonRejected}
	}
	if !ValidAlias(c.Address, domain) {
		return &CommandError{Command: cmd, Reason: ReasonInvalidAlias}
	}
	return nil
}

// The outcomes of a result.
const (
	OutcomeAdded   = "added"
	OutcomeRemoved = "removed"
	OutcomeFailed  = "failed"
)

// Result is what the worker says of a command: added or removed (already:
// Exchange had it so before), or failed for good with Reason.
type Result struct {
	CommandID uuid.UUID
	Version   int64
	Outcome   string
	Already   bool
	// Operation and Reason are a failed result's.
	Operation Operation
	Reason    string
	// Time is when the worker decided it (the CloudEvents time).
	Time        time.Time
	TraceParent string
}

// Done is c's result once Exchange has it the way c asks.
func Done(c Command, already bool, at time.Time) Result {
	outcome := OutcomeAdded
	if c.Operation == OperationRemove {
		outcome = OutcomeRemoved
	}
	return Result{CommandID: c.ID, Version: c.Version, Outcome: outcome, Already: already, Time: at, TraceParent: c.TraceParent}
}

// Failed is c's result when it cannot be applied for reason.
func Failed(c Command, reason string, at time.Time) Result {
	return Result{CommandID: c.ID, Version: c.Version, Outcome: OutcomeFailed, Operation: c.Operation, Reason: reason, Time: at, TraceParent: c.TraceParent}
}

// ID is the result's CloudEvents id (ResultID of its command).
func (r Result) ID() uuid.UUID { return ResultID(r.CommandID) }

// Key is the result's routing key.
func (r Result) Key() string {
	switch r.Outcome {
	case OutcomeRemoved:
		return KeyRemoved
	case OutcomeFailed:
		return KeyFailed
	}
	return KeyAdded
}

// doneData and failedData are the results' data, schema version 1.
type doneData struct {
	CommandID string `json:"command_id"`
	Version   int64  `json:"version"`
	Already   bool   `json:"already"`
}

type failedData struct {
	CommandID string    `json:"command_id"`
	Version   int64     `json:"version"`
	Operation Operation `json:"operation"`
	Reason    string    `json:"reason"`
}

// EncodeResult is r as the worker publishes it on ResultExchange: its
// routing key and the AMQP message.
func EncodeResult(r Result) (string, amqp.Publishing, error) {
	if r.CommandID == uuid.Nil || r.Time.IsZero() {
		return "", amqp.Publishing{}, errors.New("exchangecmd: a result needs its command's id and a time")
	}
	var data any
	switch r.Outcome {
	case OutcomeAdded, OutcomeRemoved:
		data = doneData{CommandID: r.CommandID.String(), Version: r.Version, Already: r.Already}
	case OutcomeFailed:
		if !r.Operation.Valid() || !knownReason(r.Reason) {
			return "", amqp.Publishing{}, fmt.Errorf("exchangecmd: failed result with operation %q and reason %q", r.Operation, r.Reason)
		}
		data = failedData{CommandID: r.CommandID.String(), Version: r.Version, Operation: r.Operation, Reason: r.Reason}
	default:
		return "", amqp.Publishing{}, fmt.Errorf("exchangecmd: outcome %q", r.Outcome)
	}
	body, err := json.Marshal(data)
	if err != nil {
		return "", amqp.Publishing{}, err
	}
	return r.Key(), publishing(r.ID(), r.Key(), ResultSource, ResultAppID, r.Time, r.TraceParent, body), nil
}

func knownReason(reason string) bool {
	for _, r := range Reasons {
		if r == reason {
			return true
		}
	}
	return false
}

// ErrNotAResult is an event the backend cannot read as a result: not the
// worker's, not a result type, an unknown schema version or data that does
// not read. It goes to the DLQ.
var ErrNotAResult = errors.New("exchangecmd: not a result")

// DecodeResult reads a result from e (events.DecodeCloudEvent's). Fields it
// does not know are left alone (tolerant reader); a reason it does not know
// is kept as it is.
func DecodeResult(e events.Event) (Result, error) {
	if e.Source != ResultSource {
		return Result{}, fmt.Errorf("%w: source %q", ErrNotAResult, e.Source)
	}
	var key, outcome string
	switch e.Type {
	case TypeAdded:
		key, outcome = KeyAdded, OutcomeAdded
	case TypeRemoved:
		key, outcome = KeyRemoved, OutcomeRemoved
	case TypeFailed:
		key, outcome = KeyFailed, OutcomeFailed
	default:
		return Result{}, fmt.Errorf("%w: type %q", ErrNotAResult, e.Type)
	}
	if e.DataSchema != DataSchema(key) {
		return Result{}, fmt.Errorf("%w: dataschema %q", ErrNotAResult, e.DataSchema)
	}
	var d struct {
		CommandID string    `json:"command_id"`
		Version   *int64    `json:"version"`
		Already   *bool     `json:"already"`
		Operation Operation `json:"operation"`
		Reason    string    `json:"reason"`
	}
	decoder := json.NewDecoder(bytes.NewReader(e.Data))
	if err := decoder.Decode(&d); err != nil {
		return Result{}, fmt.Errorf("%w: data does not read", ErrNotAResult)
	}
	id, err := uuid.Parse(d.CommandID)
	if err != nil || d.Version == nil || *d.Version < 1 {
		return Result{}, fmt.Errorf("%w: command_id or version", ErrNotAResult)
	}
	r := Result{CommandID: id, Version: *d.Version, Outcome: outcome, Time: e.Time, TraceParent: e.TraceParent}
	if outcome == OutcomeFailed {
		if !d.Operation.Valid() || d.Reason == "" {
			return Result{}, fmt.Errorf("%w: operation or reason", ErrNotAResult)
		}
		r.Operation, r.Reason = d.Operation, d.Reason
		return r, nil
	}
	if d.Already == nil {
		return Result{}, fmt.Errorf("%w: already", ErrNotAResult)
	}
	r.Already = *d.Already
	return r, nil
}
