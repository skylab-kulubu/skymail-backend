// Package audit writes SkyMail's audit log: what changed, who changed it and
// when (SPEC §10: kept 3 years). A change and its line are written in one
// transaction, so neither is kept without the other.
package audit

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
)

// System is the actor of what SkyMail does by itself (the nightly jobs): the
// line's actor_sub is null.
const System = ""

// Entry is one line of the log.
type Entry struct {
	// The Keycloak subject of who made the change; System for SkyMail itself.
	Actor string
	// What happened, such as address.assigned.
	Action string
	// What it happened to, such as the address.
	Target string
	// The rest, as JSON; nil is {}.
	Details map[string]any
	// At is when it happened; the zero time is the database's now().
	At time.Time
}

// Write adds e to the log within tx.
func Write(ctx context.Context, tx pgx.Tx, e Entry) error {
	details := e.Details
	if details == nil {
		details = map[string]any{}
	}
	raw, err := json.Marshal(details)
	if err != nil {
		return err
	}
	var actor *string
	if e.Actor != System {
		actor = &e.Actor
	}
	var at *time.Time
	if !e.At.IsZero() {
		at = &e.At
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO audit_log (actor_sub, action, target, details, at) VALUES ($1, $2, $3, $4, coalesce($5, now()))`,
		actor, e.Action, e.Target, raw, at)
	return err
}
