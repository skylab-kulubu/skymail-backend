package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/amqppub"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangesync"
	"github.com/skylab-kulubu/skymail-backend/internal/membership"
)

// exchangeRun is the aliases' way to Exchange on this task (hub ticket 10):
// in auto mode the relay of exchange_commands on its own publishing
// connection, the handler of the worker's results (subscribed to the events
// consumer) and the sweeper; nothing in manual mode.
type exchangeRun struct {
	publishing *amqppub.Connection
	publisher  *amqppub.Publisher
	relay      *exchangesync.Relay
	handler    *exchangesync.Handler
	sweeper    *exchangesync.Sweeper
	stopped    []<-chan struct{}
}

// startExchange sets the mode of the address transitions and, in auto mode,
// starts the relay and the sweeper; the handler's subscription is the
// caller's to add to the events consumer (subscriptions).
func startExchange(ctx context.Context, config exchangesync.Config, eventsConfig eventsSettings, db *pgxpool.Pool,
	store *addresses.Store, members membership.Resolver) *exchangeRun {
	addresses.SetExchangeMode(config.Mode)
	if config.Mode != addresses.ExchangeAuto {
		log.Info().Str("exchange_alias_mode", config.String()).Msg("Exchange aliases by hand (exchange plan, confirm-exchange, confirm-removed)")
		return nil
	}
	// The relay dials plain AMQP itself (amqppub.Dial): TLS is refused
	// until it dials through skykit-go's events, rather than sent as plain
	// AMQP to the TLS port.
	if eventsConfig.Broker.TLS {
		log.Fatal().Msgf("%s=true is not supported with EXCHANGE_ALIAS_MODE=auto yet", events.TLSEnv)
	}
	run := &exchangeRun{publishing: amqppub.NewConnection(eventsConfig.Broker, "skymail-backend-exchange-relay")}
	run.publisher = amqppub.NewPublisher(run.publishing, exchangecmd.CommandExchange)
	run.relay = exchangesync.NewRelay(db, run.publisher, exchangesync.RelayOptions{Logf: eventsLogf})
	run.handler = exchangesync.NewHandler(func(ctx context.Context, owner string) (addresses.Membership, error) {
		return membership.Check(ctx, members, owner)
	}, time.Now, eventsLogf)
	run.sweeper = exchangesync.NewSweeper(db, store, run.relay, time.Now, eventsLogf)
	run.stopped = append(run.stopped, run.relay.Run(ctx), run.sweeper.Run(ctx, exchangesync.SweepInterval))
	log.Info().Str("exchange_alias_mode", config.String()).Str("queue", exchangecmd.ResultQueue).
		Msg("Exchange aliases by the Exchange worker (commands on skymail.commands, results on skymail.alias)")
	return run
}

// subscriptions are the events consumer's queues of the run: skymail.alias.
func (r *exchangeRun) subscriptions() []events.Subscription {
	if r == nil {
		return nil
	}
	return []events.Subscription{r.handler.Subscription()}
}

// wait returns once the relay and the sweeper have stopped, and closes the
// publishing connection.
func (r *exchangeRun) wait() {
	if r == nil {
		return
	}
	for _, stopped := range r.stopped {
		<-stopped
	}
	r.publisher.Close()
	r.publishing.Close()
}

// Prometheus is the relay's, the handler's and the sweeper's metrics, and
// the publishing connection's state.
func (r *exchangeRun) Prometheus() string {
	if r == nil {
		return ""
	}
	open, blocked := r.publishing.State()
	return r.relay.Prometheus() + r.handler.Prometheus() + r.sweeper.Prometheus() + fmt.Sprintf(
		"# TYPE skymail_exchange_publishing_connected gauge\nskymail_exchange_publishing_connected %d\n"+
			"# TYPE skymail_exchange_publishing_blocked gauge\nskymail_exchange_publishing_blocked %d\n", b2i(open), b2i(blocked))
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// prometheusAll is several metrics writers as one.
type prometheusAll []interface{ Prometheus() string }

func (p prometheusAll) Prometheus() string {
	var out strings.Builder
	for _, m := range p {
		out.WriteString(m.Prometheus())
	}
	return out.String()
}
