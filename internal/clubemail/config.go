package clubemail

import (
	"fmt"
	"strconv"
	"strings"
)

// Mode is SKYMAIL_CLUB_EMAIL_SYNC: off (nothing is called; the outbox fills
// and waits), dry-run (the nightly run lists Keycloak, counts the
// difference and checks each address it would write with PUT ?check=true;
// nothing is written) or on (the worker writes, the nightly run reconciles).
type Mode string

const (
	ModeOff    Mode = "off"
	ModeDryRun Mode = "dry-run"
	ModeOn     Mode = "on"
)

// Config is the sync's settings.
type Config struct {
	Mode Mode
	// MaxChanges, when set (SKYMAIL_CLUB_EMAIL_MAX_CHANGES), is the most
	// people one reconciliation changes, in place of the default brake
	// (ChangeLimit): for a correction YK means.
	MaxChanges *int
}

// ConfigFromEnv reads SKYMAIL_CLUB_EMAIL_SYNC (default off: SkyMail may be
// released before Keycloak has the API) and SKYMAIL_CLUB_EMAIL_MAX_CHANGES
// (a whole number, 0 or more); anything else stops startup.
func ConfigFromEnv(value func(string) string) (Config, error) {
	cfg := Config{Mode: ModeOff}
	switch raw := Mode(strings.TrimSpace(value("SKYMAIL_CLUB_EMAIL_SYNC"))); raw {
	case "":
	case ModeOff, ModeDryRun, ModeOn:
		cfg.Mode = raw
	default:
		return cfg, fmt.Errorf("SKYMAIL_CLUB_EMAIL_SYNC is off, dry-run or on, not %q", string(raw))
	}
	if raw := strings.TrimSpace(value("SKYMAIL_CLUB_EMAIL_MAX_CHANGES")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return cfg, fmt.Errorf("SKYMAIL_CLUB_EMAIL_MAX_CHANGES is a whole number, 0 or more, not %q", raw)
		}
		cfg.MaxChanges = &n
	}
	return cfg, nil
}

// The brake on mass changes (as the nightly membership check's, ticket 35;
// Microsoft Entra Connect's "prevent accidental deletes"): a reconciliation
// whose changes would pass ChangeLimit applies none of them.
const (
	changeFloor   = 5
	changePercent = 10
)

// ChangeLimit is the most people a reconciliation that compared compared
// people changes: max(5, 10% of compared), or the configured MaxChanges.
func (c Config) ChangeLimit(compared int) int {
	if c.MaxChanges != nil {
		return *c.MaxChanges
	}
	return max(changeFloor, compared*changePercent/100)
}
