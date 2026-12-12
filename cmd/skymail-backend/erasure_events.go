package main

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skykit-go/events/outbox"
	"github.com/skylab-kulubu/skykit-go/outboxmetrics"
	"github.com/skylab-kulubu/skymail-backend/internal/coreevents"
	"github.com/skylab-kulubu/skymail-backend/internal/notices"
)

// The relay shares neither a connection nor a table with Exchange. The
// table can receive replies before the publisher is switched on.
type erasureReplies struct {
	connection *events.PublishConnection
	publisher  *events.Publisher
	relay      *outbox.Relay
	stopped    <-chan struct{}
}

func replyOutbox() outbox.Outbox {
	box, err := outbox.New(coreevents.ReplyTable)
	if err != nil {
		panic(err)
	} // a compile-time table name
	return box
}

func startErasureReplies(ctx context.Context, config eventsSettings, db *pgxpool.Pool, logger *slog.Logger) *erasureReplies {
	if !config.Enabled || !config.Erasure || !config.Publish {
		return nil
	}
	connection := events.NewNamedPublishConnection(config.Broker, "skymail-backend-erasure-relay")
	publisher := events.NewPublisher(connection, coreevents.ReplyExchange, serviceName)
	relay := outbox.NewRelay(db, replyOutbox(), publisher, outbox.RelayOptions{Logger: logger})
	return &erasureReplies{connection, publisher, relay, relay.Run(ctx)}
}

func (r *erasureReplies) wake() {
	if r != nil {
		r.relay.Wake()
	}
}

func (r *erasureReplies) wait() {
	if r == nil {
		return
	}
	<-r.stopped
	r.publisher.Close()
	r.connection.Close()
}

func (r *erasureReplies) Prometheus() string {
	if r == nil {
		return ""
	}
	open, blocked := r.connection.State()
	return r.relay.Prometheus() + fmt.Sprintf(
		"# TYPE skymail_erasure_publishing_connected gauge\nskymail_erasure_publishing_connected %d\n"+
			"# TYPE skymail_erasure_publishing_blocked gauge\nskymail_erasure_publishing_blocked %d\n", b2i(open), b2i(blocked))
}

// The notices metrics writer owns the shared backlog families. Supply the
// outboxmetrics reading there so they are declared just once.
func replyBacklog(db *pgxpool.Pool, publishing bool) notices.OutboxSource {
	box := replyOutbox()
	query, err := outboxmetrics.Query([]outboxmetrics.Source{box.Source()})
	if err != nil {
		panic(err)
	}
	read := outboxmetrics.PostgresReader(db, query)
	const kind = "erasure_completed"
	return notices.OutboxSource{
		Name: box.Name(), Kinds: []string{kind}, Active: publishing,
		Pending: func(ctx context.Context, now time.Time) (notices.Pending, error) {
			rows, err := read(ctx, now)
			if err != nil {
				return notices.Pending{}, err
			}
			p := notices.Pending{Count: map[string]int{}, Oldest: map[string]time.Duration{}}
			for _, row := range rows {
				p.Count[kind] = int(row.Pending)
				if row.OldestDue != nil {
					p.Oldest[kind] = max(now.Sub(*row.OldestDue), 0)
				}
			}
			return p, nil
		},
	}
}

// During event handling one connection is occupied by consumed_events.
// A draft needs a session lock plus its own transaction. Reserve only
// those two connections, lazily, for this replica's single preparation.
func erasurePool(ctx context.Context, settings *pgxpool.Config) (*pgxpool.Pool, error) {
	cfg := settings.Copy()
	cfg.MinConns, cfg.MinIdleConns, cfg.MaxConns = 0, 0, 2
	return pgxpool.NewWithConfig(ctx, cfg)
}
