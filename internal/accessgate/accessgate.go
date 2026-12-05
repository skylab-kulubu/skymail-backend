// Package accessgate is SkyMail's account access gate (README "Hesap erişim kapısı"):
// a person whose account core is erasing gets no further on /v1, even with
// an access token Keycloak issued before (up to its 300 s lifetime: /v1
// checks the token locally, against the realm's keys, and no longer asks
// Keycloak on every request).
//
// The record is SkyMail's own (account_blocks), fed by core:
//
//   - core.account.erasure_started on skymail.core (core.events; ADR-0071):
//     the consumer records the block in the transaction that records the
//     event as consumed (coreevents.Handler), whoever the person is;
//   - core's Erasure command (PUT /v1/account-erasures/{request_id}): the
//     block is recorded once core has said it is erasing the person and
//     before anything is erased (erasure.Service), so no write of the
//     person's lands after their erasure whatever the order the event and
//     the command come in.
//
// core.account.disabled and core.account.enabled (Keycloak's account turned
// off and on again; the consumer asks core before it acts) add and take away
// a block of their own (reason disabled); an erasure overrides it. An
// erasure is not undone and a Keycloak subject is never given again, so an
// erasure's block has no end. A row holds the subject's SHA-256 digest (as core's
// account access markers), when and from where it was blocked: the erasure
// leaves the subject itself nowhere in SkyMail, and no name or address.
//
// ACCOUNT_ACCESS_GATE_MODE: enforce (the default) refuses a blocked person
// with a generic 401 and answers 503 when the record cannot be read; log
// reads and counts but lets everyone through; off reads nothing. The
// record is written in every mode.
package accessgate

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/requestid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
)

// Mode is what the gate does on /v1.
type Mode string

const (
	// ModeEnforce refuses a blocked person (401) and answers 503 when the
	// record cannot be read.
	ModeEnforce Mode = "enforce"
	// ModeLog reads and counts, refuses nobody.
	ModeLog Mode = "log"
	// ModeOff reads nothing.
	ModeOff Mode = "off"
)

// EnvMode names the mode's variable.
const EnvMode = "ACCOUNT_ACCESS_GATE_MODE"

// ModeFromEnv reads ACCOUNT_ACCESS_GATE_MODE: enforce when unset.
func ModeFromEnv(value func(string) string) (Mode, error) {
	switch raw := Mode(strings.TrimSpace(value(EnvMode))); raw {
	case "":
		return ModeEnforce, nil
	case ModeEnforce, ModeLog, ModeOff:
		return raw, nil
	default:
		return ModeEnforce, fmt.Errorf("%s is enforce, log or off, not %q", EnvMode, string(raw))
	}
}

// Where a block came from (account_blocks.source).
const (
	// SourceCoreEvent is core.account.erasure_started on skymail.core.
	SourceCoreEvent = "core_event"
	// SourceErasureCommand is core's Erasure command.
	SourceErasureCommand = "erasure_command"
)

// Execer writes a block: a transaction or the pool.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Block records that sub's account is being erased, from source, at now.
// A repeat (the event and the command, or a redelivery) keeps the first
// row.
//
// An erasure overrides a block for a disabled account (the row becomes the
// erasure's, for good).
func Block(ctx context.Context, db Execer, sub, source string, now time.Time) error {
	if _, err := db.Exec(ctx, `
		INSERT INTO account_blocks (sub_digest, reason, source, blocked_at) VALUES ($1, 'erasure', $2, $3)
		ON CONFLICT (sub_digest) DO UPDATE SET reason = 'erasure', source = EXCLUDED.source, blocked_at = EXCLUDED.blocked_at
		WHERE account_blocks.reason = 'disabled'`, Digest(sub), source, now); err != nil {
		// pgx's error may quote the arguments: the subject is left out.
		return errors.New("accessgate: the block could not be recorded")
	}
	return nil
}

// BlockDisabled records that sub's account is turned off in Keycloak
// (core.account.disabled, core's answer confirming it). A row already there
// (an erasure, or the same block again) stays as it is.
func BlockDisabled(ctx context.Context, db Execer, sub string, now time.Time) error {
	if _, err := db.Exec(ctx, `
		INSERT INTO account_blocks (sub_digest, reason, source, blocked_at) VALUES ($1, 'disabled', $2, $3)
		ON CONFLICT (sub_digest) DO NOTHING`, Digest(sub), SourceCoreEvent, now); err != nil {
		return errors.New("accessgate: the block could not be recorded")
	}
	return nil
}

// Unblock takes away sub's block for a disabled account (core.account.enabled,
// core's answer confirming it). An erasure's block stays: it has no end.
func Unblock(ctx context.Context, db Execer, sub string) error {
	if _, err := db.Exec(ctx, `DELETE FROM account_blocks WHERE sub_digest = $1 AND reason = 'disabled'`, Digest(sub)); err != nil {
		return errors.New("accessgate: the block could not be taken away")
	}
	return nil
}

// Digest is what the record keeps of sub: its SHA-256.
func Digest(sub string) []byte {
	sum := sha256.Sum256([]byte(sub))
	return sum[:]
}

// Querier reads the record: the pool.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Store reads account_blocks.
type Store struct{ db Querier }

// NewStore reads the record in db.
func NewStore(db Querier) *Store { return &Store{db: db} }

// Blocked says whether sub's account is blocked; an error is no answer.
func (s *Store) Blocked(ctx context.Context, sub string) (bool, error) {
	var blocked bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM account_blocks WHERE sub_digest = $1)`, Digest(sub)).Scan(&blocked); err != nil {
		return false, errors.New("accessgate: the record could not be read")
	}
	return blocked, nil
}

// Reader is what the gate asks (Store; tests pass their own).
type Reader interface {
	Blocked(ctx context.Context, sub string) (bool, error)
}

// Timeout bounds one read of the record: a database that hangs answers 503
// instead of holding the request.
const Timeout = time.Second

// ErrUnavailable is the record not answering in enforce mode (503,
// Retry-After 1).
var ErrUnavailable = apperrors.New("server.access_gate_unavailable",
	"Whether the account may use SkyMail could not be checked.", fiber.StatusServiceUnavailable).WithRetryAfter(1)

// Decisions are what a check comes to (the log line and the counter).
const (
	DecisionAllowed     = "allowed"
	DecisionBlocked     = "blocked"
	DecisionUnavailable = "unavailable"
)

var decisions = []string{DecisionAllowed, DecisionBlocked, DecisionUnavailable}

// Gate is the check on /v1, after the token's (middlewares.Auth).
type Gate struct {
	mode   Mode
	reader Reader
	logger zerolog.Logger

	mu     sync.Mutex
	counts map[string]int64
}

// NewGate checks callers against reader in mode.
func NewGate(mode Mode, reader Reader, logger zerolog.Logger) *Gate {
	g := &Gate{mode: mode, reader: reader, logger: logger.With().Str("service", "account_access_gate").Logger(), counts: map[string]int64{}}
	// Every series starts at 0: an alert on it is not silent until the
	// first refusal.
	for _, d := range decisions {
		g.counts[d] = 0
	}
	return g
}

// Mode is the gate's mode; off for no gate.
func (g *Gate) Mode() Mode {
	if g == nil {
		return ModeOff
	}
	return g.mode
}

// Check is the gate (a fiber handler after Auth.Authenticate). The line it
// writes for a refusal or a failed read names the request and the decision,
// never the person.
func (g *Gate) Check(c fiber.Ctx) error {
	if g == nil || g.mode == ModeOff {
		return c.Next()
	}
	caller, ok := middlewares.CallerOf(c)
	if !ok {
		return apperrors.ErrUnauthorized
	}
	ctx, cancel := context.WithTimeout(c.Context(), Timeout)
	blocked, err := g.reader.Blocked(ctx, caller.Subject)
	cancel()
	decision := DecisionAllowed
	switch {
	case err != nil:
		decision = DecisionUnavailable
	case blocked:
		decision = DecisionBlocked
	}
	g.count(decision)
	if decision != DecisionAllowed {
		event := g.logger.Warn()
		if decision == DecisionUnavailable {
			event = g.logger.Error()
		}
		event.Str("event", "account_access_gate").Str("request_id", requestid.FromContext(c)).Str("decision", decision).
			Str("mode", string(g.mode)).Send()
	}
	if g.mode == ModeLog || decision == DecisionAllowed {
		return c.Next()
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	if decision == DecisionBlocked {
		// The same answer as a refused token: nothing tells the account
		// apart from any other that may not get in.
		c.Set(fiber.HeaderWWWAuthenticate, `Bearer error="invalid_token"`)
		return apperrors.ErrUnauthorized
	}
	return ErrUnavailable
}

func (g *Gate) count(decision string) {
	g.mu.Lock()
	g.counts[decision]++
	g.mu.Unlock()
}

// Prometheus is the gate's decisions by mode (/v1/metrics); nothing when
// off.
func (g *Gate) Prometheus() string {
	if g == nil || g.mode == ModeOff {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var b strings.Builder
	b.WriteString("# HELP skymail_account_access_gate_total Decisions of the account access gate on /v1, by decision.\n# TYPE skymail_account_access_gate_total counter\n")
	for _, d := range decisions {
		fmt.Fprintf(&b, "skymail_account_access_gate_total{mode=%q,decision=%q} %d\n", string(g.mode), d, g.counts[d])
	}
	return b.String()
}
