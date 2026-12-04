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

// The classes of a failure, as exchange.ps1 names them. The permanent ones
// that are a result's reason are exchangecmd's (address_in_use,
// primary_address, invalid_alias, forbidden, mailbox_not_found); the rest
// are the bridge's own.
const (
	// Permanent, not a reason: prova's probes.
	ClassParameterNotFound = "parameter_not_found"
	ClassCommandNotFound   = "command_not_found"
	// Transient.
	ClassThrottled          = "throttled"
	ClassAuth               = "auth"
	ClassNetwork            = "network"
	ClassTimeout            = "timeout"
	ClassSessionLost        = "session_lost"
	ClassSessionUnavailable = "session_unavailable"
	ClassPostcondition      = "postcondition"
	ClassProtocol           = "protocol"
	ClassUnknown            = "unknown"
)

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

// FakePrefix starts the local part of an alias the fake refuses for good:
// exchange-fail-<reason>.<anything>@ fails with <reason> (its hyphens
// underscores), so the sandbox can show the Adresler screen a failure.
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
		return false, permanent(strings.ReplaceAll(reason, "-", "_"))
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
