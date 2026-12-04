package exchangesync

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/events"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/notices"
)

// ModeEnv is EXCHANGE_ALIAS_MODE: manual (the default; YK adds the alias by
// hand from the exchange plan and confirms) or auto (the Exchange worker).
const ModeEnv = "EXCHANGE_ALIAS_MODE"

// Outbox is the commands' name on the outbox metrics' label.
const Outbox = "exchange_commands"

// Config is how the aliases reach Exchange.
type Config struct {
	Mode string
}

// ConfigFromEnv reads EXCHANGE_ALIAS_MODE. auto needs the broker
// (EVENTS_ENABLED=true: the commands go out and the results come in on it).
// The worker reads a command's address from GET /v1/exchange-commands/{id}
// (the claim check), so there is no key to configure. An error names the
// variable, never the value.
func ConfigFromEnv(getenv func(string) string, eventsEnabled bool) (Config, error) {
	c := Config{Mode: strings.TrimSpace(getenv(ModeEnv))}
	switch c.Mode {
	case "", addresses.ExchangeManual:
		c.Mode = addresses.ExchangeManual
		return c, nil
	case addresses.ExchangeAuto:
	default:
		return Config{}, fmt.Errorf("%s must be %s or %s", ModeEnv, addresses.ExchangeManual, addresses.ExchangeAuto)
	}
	if !eventsEnabled {
		return Config{}, fmt.Errorf("%s=%s needs %s=true", ModeEnv, addresses.ExchangeAuto, events.EnabledEnv)
	}
	return c, nil
}

// String is the startup line's summary.
func (c Config) String() string { return c.Mode }

// OutboxSource is the commands on the skylab_outbox_* families
// (notices.Metrics writes them): the commands not yet published, by
// operation, and the oldest one's age.
func OutboxSource(db *pgxpool.Pool) notices.OutboxSource {
	return notices.OutboxSource{
		Name:   Outbox,
		Kinds:  []string{string(exchangecmd.OperationAdd), string(exchangecmd.OperationRemove)},
		Active: true,
		Pending: func(ctx context.Context, now time.Time) (notices.Pending, error) {
			p := notices.Pending{Count: map[string]int{}, Oldest: map[string]time.Duration{}}
			rows, err := db.Query(ctx, `SELECT operation, count(*), min(created_at) FROM exchange_commands
				WHERE state = 'pending' GROUP BY operation`)
			if err != nil {
				return p, err
			}
			defer rows.Close()
			for rows.Next() {
				var op string
				var count int
				var oldest time.Time
				if err := rows.Scan(&op, &count, &oldest); err != nil {
					return p, err
				}
				p.Count[op] = count
				p.Oldest[op] = max(now.Sub(oldest), 0)
			}
			return p, rows.Err()
		},
	}
}
