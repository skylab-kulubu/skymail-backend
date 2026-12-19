package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/coreevents"
	"github.com/skylab-kulubu/skymail-backend/internal/logging"
	"github.com/skylab-kulubu/skymail-backend/internal/membership"
)

// coreEventsRun is core's member events on this task: the consumer of
// skymail.core (nil when off), its handler, the hourly cleanup of
// consumed_events, and what /v1/metrics shows of them.
type coreEventsRun struct {
	consumer *events.Consumer
	handler  *coreevents.Handler
	cleanup  *events.Retention
	stopped  []<-chan struct{}
}

// startCoreEvents starts the cleanup of consumed_events always and, with
// EVENTS_ENABLED=true, the consumer of skymail.core, whose events check
// their person by the membership check's rule (membership.Job.Person). On,
// it needs CORE_URL (members): without it no person can be asked, and SkyMail
// does not start.
func startCoreEvents(ctx context.Context, config eventsSettings, db *pgxpool.Pool, store *addresses.Store,
	members membership.Resolver, membershipConfig membership.Config, membershipMetrics *membership.Metrics,
	logger *slog.Logger, eraser coreevents.Eraser, replies *erasureReplies, more ...events.Subscription) *coreEventsRun {
	logf := logging.Logf
	records := events.NewPostgres(db)
	run := &coreEventsRun{cleanup: events.NewRetention(records, logf)}
	// The events package's own lines as slog records (time, level, msg,
	// service, and a delivery's trace_id and span_id), not as text in msg.
	run.cleanup.SetLogger(logger)
	run.stopped = append(run.stopped, run.cleanup.Run(ctx))
	if !config.Enabled {
		log.Info().Str("events", config.String()).Msg("core's member events off; the hourly membership check alone")
		return run
	}
	job := membership.NewJob(db, store, members, time.Now, log.Logger, membershipConfig, membershipMetrics)
	run.handler = coreevents.NewHandler(job, time.Now, logf).WithAccounts(members).WithLogContext(logging.LogfContext)
	options := events.Options{RetryExchange: retryExchange, Logger: logger}
	if config.Erasure {
		run.handler.WithErasure(eraser, replyOutbox(), config.ErasureTimeout, replies.wake)
		options.Prefetch = 4
	}
	consumer, err := events.NewConsumer(config.Broker, records, options)
	if err != nil {
		log.Fatal().Err(err).Msg("core's member events")
	}
	run.consumer = consumer
	if err := run.consumer.Subscribe(run.handler.Subscription()); err != nil {
		log.Fatal().Err(err).Msg("core's member events")
	}
	// The other queues on the same consumer: the Exchange worker's results
	// (skymail.alias) in EXCHANGE_ALIAS_MODE=auto.
	for _, s := range more {
		if err := run.consumer.Subscribe(s); err != nil {
			log.Fatal().Err(err).Str("queue", s.Queue).Msg("events")
		}
	}
	run.stopped = append(run.stopped, run.consumer.Run(ctx))
	log.Info().Str("events", config.String()).Str("queue", coreevents.Queue).Str("membership_check", string(membershipConfig.Mode)).
		Bool("erasure_events", config.Erasure).Bool("erasure_publishing", config.Publish).Msg("core's member events on")
	return run
}

// wait returns once the consumer and the cleanup have stopped (the stop
// signal ends them).
func (r *coreEventsRun) wait() {
	if r == nil {
		return
	}
	for _, stopped := range r.stopped {
		<-stopped
	}
}

// Prometheus is the consumer's metrics (enabled 0 when off), the cleanup's
// and the handler's.
func (r *coreEventsRun) Prometheus() string {
	if r == nil {
		return ""
	}
	return r.consumer.Prometheus() + r.cleanup.Prometheus() + r.handler.Prometheus()
}
