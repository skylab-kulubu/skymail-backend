// Package exchangecmd is the contract between SkyMail's backend and its
// Exchange worker (skymail-exchange-worker; hub ticket 10, Yusuf's decision
// of 2026-12-04, e-skylab ADR 0104): the commands the backend sends on
// RabbitMQ to add a club address to info@ as an alias, or to take one off,
// the record the worker reads back for a command, and the results the worker
// sends. Both sides use this package, so a command one encodes is the
// command the other decodes.
//
// Every message is a CloudEvents 1.0 event in the AMQP binding's binary mode:
// the attributes are cloudEvents_<name> headers, the body is the data, the
// AMQP content-type is application/json. No message carries an address
// (ADR-0071 decision 5: no e-mail address in a message; a club address names
// its person). A command is a claim check: it carries its own id, the
// address's command sequence and its expiry; the worker reads the address
// from SkyMail's API with its own service account (GET
// /v1/exchange-commands/{id}, application permission skymail:exchange, ADR
// 0101), and only while the command is live. A result carries the command's
// id and version.
package exchangecmd

import (
	"fmt"
	"time"

	"github.com/google/uuid"
)

// The broker's names (hub ticket 10; ops declares them, nothing here does).
const (
	// CommandExchange is the backend's direct exchange of commands.
	CommandExchange = "skymail.commands"
	// CommandQueue is the worker's quorum queue, bound to CommandExchange
	// with both command keys; its DLQ is skymail.exchange.dlq.
	CommandQueue = "skymail.exchange"
	// WorkerRetryExchange is the worker's own delayed-retry exchange (the
	// only exchange besides ResultExchange its user may write to): a
	// command's copy goes to skymail.exchange.retry.<wait> by that name and
	// comes back to CommandQueue by its name.
	WorkerRetryExchange = "skymail-exchange.retry"
	// ResultExchange is SkyMail's topic exchange of events; the results go
	// there.
	ResultExchange = "skymail.events"
	// ResultQueue is the backend's quorum queue of results, bound to
	// ResultExchange with the three result keys.
	ResultQueue = "skymail.alias"
)

// The claim check (ADR 0104): the route the worker reads a command's record
// from, the application permission it needs there and the one client that
// holds it (Keycloak: a client role of skymail, given to the service account
// of skymail-exchange-worker alone).
const (
	ClaimRoute     = "/v1/exchange-commands/"
	ClaimRole      = "skymail:exchange"
	WorkerClientID = "skymail-exchange-worker"
)

// ClaimPath is the API path of command id's record.
func ClaimPath(id uuid.UUID) string { return ClaimRoute + id.String() }

// The CloudEvents source and the AMQP app-id of each side: fixed, absolute
// and the same in every environment (ADR-0071's catalogue addendum).
const (
	CommandSource = "https://mail.yildizskylab.com"
	ResultSource  = "https://mail.yildizskylab.com/exchange-worker"
	CommandAppID  = "skymail"
	ResultAppID   = "skymail-exchange-worker"
)

// TypePrefix makes a routing key the CloudEvents type (reverse DNS).
const TypePrefix = "com.yildizskylab."

// SchemaVersion is the data's schema version, the last part of dataschema.
const SchemaVersion = 1

// The routing keys; the CloudEvents type is TypePrefix and the key.
const (
	KeyAdd     = "skymail.alias.add"
	KeyRemove  = "skymail.alias.remove"
	KeyAdded   = "skymail.alias.added"
	KeyRemoved = "skymail.alias.removed"
	KeyFailed  = "skymail.alias.failed"
)

// CloudType is the CloudEvents type of a message whose routing key is key.
func CloudType(key string) string { return TypePrefix + key }

// DataSchema is the dataschema of a message whose routing key is key: an RFC
// 4151 tag URI whose last part is the schema version.
func DataSchema(key string) string {
	return fmt.Sprintf("tag:yildizskylab.com,2026:schema:%s:%d", key, SchemaVersion)
}

// The CloudEvents types.
var (
	TypeAdd     = CloudType(KeyAdd)
	TypeRemove  = CloudType(KeyRemove)
	TypeAdded   = CloudType(KeyAdded)
	TypeRemoved = CloudType(KeyRemoved)
	TypeFailed  = CloudType(KeyFailed)
)

// Operation is what a command asks of Exchange.
type Operation string

// The operations.
const (
	OperationAdd    Operation = "add"
	OperationRemove Operation = "remove"
)

// Key is the routing key of the operation's command.
func (o Operation) Key() string {
	if o == OperationRemove {
		return KeyRemove
	}
	return KeyAdd
}

// Valid says whether o is one of the operations.
func (o Operation) Valid() bool { return o == OperationAdd || o == OperationRemove }

// operationOf is the operation of a command's CloudEvents type.
func operationOf(cloudType string) (Operation, bool) {
	switch cloudType {
	case TypeAdd:
		return OperationAdd, true
	case TypeRemove:
		return OperationRemove, true
	}
	return "", false
}

// CommandLifetime is how long a command may be applied: the worker refuses
// one older (ReasonExpired), so a remove taken back late from the DLQ
// cannot take off an address that was given again meanwhile.
const CommandLifetime = 3 * time.Hour

// Why a command failed for good (the failed result's reason). Anything
// else the worker meets is transient and tried again.
const (
	// ReasonAddressInUse: another recipient in the tenant has the address.
	ReasonAddressInUse = "address_in_use"
	// ReasonPrimaryAddress: the address is the mailbox's primary address
	// (never taken off).
	ReasonPrimaryAddress = "primary_address"
	// ReasonInvalidAlias: the command's record names no club address on
	// the mailbox's domain, or a reserved name, or Exchange refused its form
	// or domain.
	ReasonInvalidAlias = "invalid_alias"
	// ReasonExpired: the command's expires_at passed before it was applied.
	ReasonExpired = "expired"
	// ReasonForbidden: the change is outside the worker's write scope.
	ReasonForbidden = "forbidden"
	// ReasonMailboxNotFound: Exchange has no such mailbox.
	ReasonMailboxNotFound = "mailbox_not_found"
	// ReasonRejected: the command could not be read (a field missing or
	// malformed), its record is not the command (another operation or
	// version), or Exchange refused the change for another lasting reason.
	ReasonRejected = "rejected"
)

// Reasons are every failed result's reason, in a stable order.
var Reasons = []string{
	ReasonAddressInUse, ReasonPrimaryAddress, ReasonInvalidAlias, ReasonExpired,
	ReasonForbidden, ReasonMailboxNotFound, ReasonRejected,
}

// ResultNamespace is the UUIDv5 namespace of the results' ids:
// UUIDv5(NameSpaceURL, ResultSource), ae25264f-78ee-5112-8e2a-792d7b245dfb.
var ResultNamespace = uuid.NewSHA1(uuid.NameSpaceURL, []byte(ResultSource))

// ResultID is the id of commandID's result: the same command handled again
// gives the same id, and the backend drops the repeat by (source, id).
func ResultID(commandID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(ResultNamespace, []byte(commandID.String()))
}
