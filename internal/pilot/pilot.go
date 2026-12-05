// Package pilot is SkyMail's pilot gate (hub ticket 26, the opening): while
// SKYMAIL_PILOT_SUBS lists Keycloak subjects, /v1 answers only them, so the
// reader can be turned on for a few people (Yusuf and one YK member) before
// the whole of YK. It comes after the token's check and the account access
// gate, and on top of the roles: a listed person still needs the role or
// the address a route asks for. Unset (the default), nobody is refused.
//
// The service accounts' routes (core's Erasure command, the Exchange
// worker's claim check) are outside /v1's people group and never pass it.
// Nothing it logs or counts names a person.
package pilot

import (
	"fmt"
	"strings"
	"sync"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/middlewares"
)

// EnvSubjects lists the pilot's people: Keycloak subjects, comma-separated.
const EnvSubjects = "SKYMAIL_PILOT_SUBS"

// MaxSubjects bounds the list: a pilot is a few people, not YK.
const MaxSubjects = 20

// ErrClosed is the answer to a person outside the pilot: 403, as for a
// person with neither a role nor an address (the front end's "no access"
// page), with its own code.
var ErrClosed = apperrors.New("pilot.closed", "SkyMail is open to its pilot users only for now.", fiber.StatusForbidden)

// Gate lets only the listed subjects through. A nil Gate lets everyone
// through.
type Gate struct {
	subjects map[string]struct{}

	mu      sync.Mutex
	refused int64
}

// FromEnv reads SKYMAIL_PILOT_SUBS: nil (no gate) when it is unset or
// blank; otherwise each comma-separated entry must be a subject (a UUID, as
// Keycloak's), at most MaxSubjects of them. Any other value stops startup;
// the error never quotes an entry.
func FromEnv(value func(string) string) (*Gate, error) {
	raw := strings.TrimSpace(value(EnvSubjects))
	if raw == "" {
		return nil, nil
	}
	subjects := map[string]struct{}{}
	for i, field := range strings.Split(raw, ",") {
		field = strings.TrimSpace(field)
		id, err := uuid.Parse(field)
		if err != nil || len(field) != 36 {
			return nil, fmt.Errorf("%s: entry %d is not a Keycloak subject (a UUID)", EnvSubjects, i+1)
		}
		subjects[id.String()] = struct{}{}
	}
	if len(subjects) > MaxSubjects {
		return nil, fmt.Errorf("%s lists %d subjects; a pilot has at most %d", EnvSubjects, len(subjects), MaxSubjects)
	}
	return &Gate{subjects: subjects}, nil
}

// Size is how many people the pilot lets in; 0 is no gate.
func (g *Gate) Size() int {
	if g == nil {
		return 0
	}
	return len(g.subjects)
}

// Check is the gate (a fiber handler after Auth.Authenticate).
func (g *Gate) Check(c fiber.Ctx) error {
	if g == nil {
		return c.Next()
	}
	caller, ok := middlewares.CallerOf(c)
	if !ok {
		return apperrors.ErrUnauthorized
	}
	if _, in := g.subjects[strings.ToLower(caller.Subject)]; in {
		return c.Next()
	}
	g.mu.Lock()
	g.refused++
	g.mu.Unlock()
	c.Set(fiber.HeaderCacheControl, "no-store")
	return ErrClosed
}

// Prometheus is the gate on /v1/metrics: how many people it lets in (0: no
// gate, everyone) and how many requests it refused. Written with no gate
// too, so a reader of the metrics can tell this version from an older one.
func (g *Gate) Prometheus() string {
	var refused int64
	if g != nil {
		g.mu.Lock()
		refused = g.refused
		g.mu.Unlock()
	}
	return fmt.Sprintf("# HELP skymail_pilot_subjects People the pilot gate lets into /v1 (SKYMAIL_PILOT_SUBS); 0: no gate, everyone.\n"+
		"# TYPE skymail_pilot_subjects gauge\nskymail_pilot_subjects %d\n"+
		"# HELP skymail_pilot_refused_total Requests on /v1 the pilot gate refused (403 pilot.closed).\n"+
		"# TYPE skymail_pilot_refused_total counter\nskymail_pilot_refused_total %d\n", g.Size(), refused)
}
