package exchangeworker

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
)

// Exchange is the mailbox's aliases: Apply adds address (or takes it off) and
// says whether it was so already. An error that is not an *OpError is a
// transient one.
type Exchange interface {
	Apply(ctx context.Context, op exchangecmd.Operation, address string) (already bool, err error)
	// Up says whether Exchange can be reached now (the session's metric).
	Up() bool
}

// The classes of a failure, as exchange.ps1 names them. Only the ones about
// the address are permanent and a failed result's reason (exchangecmd's
// address_in_use, primary_address, invalid_alias: PermanentClass); every
// other class is the session's, the configuration's or Exchange's state and
// transient: tried again, then the DLQ, whose alarm calls ops (a result
// would make YK think the address is at fault).
const (
	// The configuration: a cmdlet or parameter the role lacks, the
	// mailbox not found or outside the write scope. Transient (the DLQ).
	ClassParameterNotFound = "parameter_not_found"
	ClassCommandNotFound   = "command_not_found"
	ClassForbidden         = "forbidden"
	ClassMailboxNotFound   = "mailbox_not_found"
	ClassCertificate       = "certificate"
	ClassModule            = "module"
	// Transient.
	ClassThrottled          = "throttled"
	ClassAuth               = "auth"
	ClassNetwork            = "network"
	ClassTimeout            = "timeout"
	ClassSessionLost        = "session_lost"
	ClassSessionUnavailable = "session_unavailable"
	ClassProtocol           = "protocol"
	ClassUnknown            = "unknown"
)

// PermanentClass says whether class is about the address itself, the only
// failures that are a result (the rest are tried again, then the DLQ).
func PermanentClass(class string) bool {
	switch class {
	case exchangecmd.ReasonAddressInUse, exchangecmd.ReasonPrimaryAddress, exchangecmd.ReasonInvalidAlias:
		return true
	}
	return false
}

// TransientClasses are the classes the attempt-failure metric counts by
// name; any other is counted as unknown.
var TransientClasses = []string{
	ClassParameterNotFound, ClassCommandNotFound, ClassForbidden, ClassMailboxNotFound, ClassCertificate, ClassModule,
	ClassThrottled, ClassAuth, ClassNetwork, ClassTimeout, ClassSessionLost, ClassSessionUnavailable, ClassProtocol,
	ClassUnknown, ClassAPIUnavailable, ClassAPIUnauthorized, ClassAPIForbidden,
}

// OpError is a change Exchange did not make: its class and whether trying
// again can help. It names no address and quotes no text of Exchange's.
type OpError struct {
	Class     string
	Permanent bool
}

func (e *OpError) Error() string {
	if e.Permanent {
		return "exchange: " + e.Class + " (permanent)"
	}
	return "exchange: " + e.Class
}

// Reason is a permanent failure's reason in the failed result: its class
// when it is one of exchangecmd's reasons, rejected otherwise.
func (e *OpError) Reason() string {
	for _, r := range exchangecmd.Reasons {
		if r == e.Class {
			return r
		}
	}
	return exchangecmd.ReasonRejected
}

func transient(class string) *OpError { return &OpError{Class: class} }
func permanent(class string) *OpError { return &OpError{Class: class, Permanent: true} }

// classOf is err's class and whether it is permanent: an OpError's, or a
// transient unknown.
func classOf(err error) (string, bool) {
	var op *OpError
	if errors.As(err, &op) {
		return op.Class, op.Permanent
	}
	return ClassUnknown, false
}

// FakePrefix starts the local part of an alias the fake refuses:
// exchange-fail-<class>.<anything>@ fails with <class> (its hyphens
// underscores), for good when it is about the address (address_in_use …:
// the sandbox's Adresler screen shows a failure), transiently otherwise
// (forbidden …: the retries, then the DLQ).
const FakePrefix = "exchange-fail-"

// Fake is EXCHANGE_WORKER_MODE=fake: the mailbox's aliases in memory, lost
// when the process stops. The mailbox's own address is its primary.
type Fake struct {
	mu      sync.Mutex
	primary string
	aliases map[string]bool
	// Fail makes Apply of an address fail with the error (tests; FailWith
	// while the worker runs).
	Fail map[string]error
	// Calls counts Apply's calls.
	Calls int
}

// NewFake is a mailbox whose primary address is mailbox and that has no
// alias.
func NewFake(mailbox string) *Fake {
	return &Fake{primary: mailbox, aliases: map[string]bool{}, Fail: map[string]error{}}
}

// Apply adds or takes off address.
func (f *Fake) Apply(_ context.Context, op exchangecmd.Operation, address string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls++
	if err := f.Fail[address]; err != nil {
		return false, err
	}
	if local, _, _ := strings.Cut(address, "@"); strings.HasPrefix(local, FakePrefix) {
		reason, _, _ := strings.Cut(strings.TrimPrefix(local, FakePrefix), ".")
		class := strings.ReplaceAll(reason, "-", "_")
		if PermanentClass(class) {
			return false, permanent(class)
		}
		return false, transient(class)
	}
	if address == f.primary {
		if op == exchangecmd.OperationRemove {
			return false, permanent(exchangecmd.ReasonPrimaryAddress)
		}
		return true, nil
	}
	had := f.aliases[address]
	if op == exchangecmd.OperationAdd {
		f.aliases[address] = true
		return had, nil
	}
	delete(f.aliases, address)
	return !had, nil
}

// FailWith makes Apply of address fail with err from now on; nil ends it.
func (f *Fake) FailWith(address string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.Fail, address)
		return
	}
	f.Fail[address] = err
}

// Has says whether address is an alias of the mailbox.
func (f *Fake) Has(address string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.aliases[address]
}

// Up is always true.
func (f *Fake) Up() bool { return true }
