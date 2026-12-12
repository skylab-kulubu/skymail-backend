package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/skylab-kulubu/skykit-go/events"
)

// SkyMail's side of the broker (ADR 0071,
// docs/core-events.md): the consumer of skymail.core is skykit-go's events
// package; what is SkyMail's is the switch, the connections' name and its
// retry exchange.
const (
	// eventsEnabledEnv turns the consumer on with true. Off (the default),
	// SkyMail never connects to RabbitMQ.
	eventsEnabledEnv  = "EVENTS_ENABLED"
	erasureEnabledEnv = "EVENTS_ERASURE_ENABLED"
	publishEnabledEnv = "EVENTS_PUBLISH_ENABLED"
	erasureTimeoutEnv = "ACCOUNT_ERASURE_EVENT_TIMEOUT"
	// eventsConnectionName is SkyMail's connections' name in the management
	// UI: skymail-backend, and skymail-backend-publisher for the one the
	// delayed retries' copies go on.
	eventsConnectionName = "skymail-backend"
	// retryExchange is the direct exchange SkyMail publishes a delivery's
	// copy to, by its wait queue's name, and the one the wait queues
	// dead-letter it back through.
	retryExchange = "skymail.retry"
)

// eventsSettings is how SkyMail reaches the broker: its switch and, on, the
// broker (events.BrokerFromEnv: RABBITMQ_*). The password is never printed.
type eventsSettings struct {
	Enabled        bool
	Erasure        bool
	Publish        bool
	ErasureTimeout time.Duration
	Broker         events.Broker
}

// eventsSettingsFromEnv reads the variables. Off, no broker settings are read. On,
// the broker's host, the user name and the password are required. A value
// SkyMail cannot read is an error, which names the variable and never the
// value.
func eventsSettingsFromEnv(getenv func(string) string) (eventsSettings, error) {
	var config eventsSettings
	for _, setting := range []struct {
		name  string
		value *bool
	}{
		{eventsEnabledEnv, &config.Enabled},
		{erasureEnabledEnv, &config.Erasure},
		{publishEnabledEnv, &config.Publish},
	} {
		switch strings.TrimSpace(getenv(setting.name)) {
		case "", "false":
		case "true":
			*setting.value = true
		default:
			return eventsSettings{}, fmt.Errorf("%s must be true or false", setting.name)
		}
	}
	if config.Publish && !config.Erasure {
		return eventsSettings{}, fmt.Errorf("%s needs %s", publishEnabledEnv, erasureEnabledEnv)
	}
	if config.Erasure && !config.Enabled {
		return eventsSettings{}, fmt.Errorf("%s needs %s", erasureEnabledEnv, eventsEnabledEnv)
	}
	if !config.Enabled {
		return config, nil
	}
	if config.Erasure {
		timeout, err := erasureBudget(getenv)
		if err != nil {
			return eventsSettings{}, err
		}
		config.ErasureTimeout = timeout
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

// erasureBudget is independent of HTTP's short deadline. Leave enough
// room for a draft and the receipt, and bound each attempt on the shared queue.
func erasureBudget(getenv func(string) string) (time.Duration, error) {
	raw := strings.TrimSpace(getenv(erasureTimeoutEnv))
	if raw == "" {
		return 30 * time.Second, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= time.Second || d > 5*time.Minute {
		return 0, fmt.Errorf("%s must be over 1s and at most 5m", erasureTimeoutEnv)
	}
	return d, nil
}
