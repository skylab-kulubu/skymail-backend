package main

import (
	"fmt"
	"strings"

	"github.com/skylab-kulubu/skykit-go/events"
)

// SkyMail's side of the broker (ADR-0071 and its 2026-12-04 addendum,
// docs/core-events.md): the consumer of skymail.core is skykit-go's events
// package; what is SkyMail's is the switch, the connections' name and its
// retry exchange.
const (
	// eventsEnabledEnv turns the consumer on with true. Off (the default),
	// SkyMail never connects to RabbitMQ.
	eventsEnabledEnv = "EVENTS_ENABLED"
	// eventsConnectionName is SkyMail's connections' name in the management
	// UI: skymail-backend, and skymail-backend-publisher for the one the
	// delayed retries' copies go on.
	eventsConnectionName = "skymail-backend"
	// retryExchange is the direct exchange SkyMail publishes a delivery's
	// copy to, by its wait queue's name, and the one the wait queues
	// dead-letter it back through: the only exchange SkyMail's user may
	// write to.
	retryExchange = "skymail.retry"
)

// eventsSettings is how SkyMail reaches the broker: its switch and, on, the
// broker (events.BrokerFromEnv: RABBITMQ_*). The password is never printed.
type eventsSettings struct {
	Enabled bool
	Broker  events.Broker
}

// eventsSettingsFromEnv reads the variables. Off, nothing else is read. On,
// the broker's host, the user name and the password are required. A value
// SkyMail cannot read is an error, which names the variable and never the
// value.
func eventsSettingsFromEnv(getenv func(string) string) (eventsSettings, error) {
	var config eventsSettings
	switch raw := strings.TrimSpace(getenv(eventsEnabledEnv)); raw {
	case "", "false":
		return config, nil
	case "true":
		config.Enabled = true
	default:
		return eventsSettings{}, fmt.Errorf("%s must be true or false", eventsEnabledEnv)
	}
	broker, err := events.BrokerFromEnv(getenv)
	if err != nil {
		return eventsSettings{}, fmt.Errorf("%w (%s=true)", err, eventsEnabledEnv)
	}
	broker.ConnectionName = eventsConnectionName
	config.Broker = broker
	return config, nil
}

// String is the startup line's summary: the broker, the vhost and the user,
// never the password.
func (c eventsSettings) String() string {
	if !c.Enabled {
		return fmt.Sprintf("off (%s=false); SkyMail does not connect to RabbitMQ", eventsEnabledEnv)
	}
	return "on, " + c.Broker.String()
}

// GoString keeps %#v from printing the password.
func (c eventsSettings) GoString() string { return "eventsSettings{" + c.String() + "}" }
