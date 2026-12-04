// Bu dosya skylab-kulubu/core-backend@8e1db17b internal/events/broker_test.go dosyasından uyarlanmıştır
// (core'un tüketicisinin testleri; Keycloak'a özgü olanlar çıkarıldı, SkyMail'in göçleri).

package events_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skylab-kulubu/skymail-backend/internal/events"
	"github.com/skylab-kulubu/skymail-backend/internal/testrabbitmq"
)

// The core user of the broker tests, with ADR-0071's permissions: no
// configure, write on the retry exchange alone (the delayed retries' copies),
// read of core's own queues only.
const (
	coreUser     = "core_test"
	corePassword = "core-test-password"
)

// testWaits are the broker tests' delayed retries: the wait queues declare
// sets up have these TTLs.
var testWaits = []time.Duration{200 * time.Millisecond, 400 * time.Millisecond}

// TestBroker runs the consumer against a real RabbitMQ 4 with the topology
// ops sets up: a topic exchange per publisher, a quorum queue per consumer
// with a delivery limit and at-least-once dead-lettering, its DLQ, its wait
// queues and the retry exchange. One broker and one database serve every
// subtest; each has queues of its own.
func TestBroker(t *testing.T) {
	broker := testrabbitmq.Start(t)
	broker.AddUser(t, coreUser, corePassword, "^$", `^skymail\.retry$`, `^core\.[a-z]+$`)
	pool := migrated(t)
	admin := broker.Admin(t)
	if err := admin.ExchangeDeclare("test.events", "topic", true, false, false, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := admin.ExchangeDeclare("dlx", "direct", true, false, false, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := admin.ExchangeDeclare(events.RetryExchange, "direct", true, false, false, false, nil); err != nil {
		t.Fatal(err)
	}

	config := events.Config{Enabled: true, Host: broker.Host, Port: broker.Port, Vhost: testrabbitmq.Vhost, Username: coreUser, Password: corePassword}

	t.Run("processed once, duplicates dropped", func(t *testing.T) {
		queue := declare(t, broker, "core.once")
		var calls atomic.Int64
		c := start(t, config, pool, queue, func(ctx context.Context, tx pgx.Tx, e events.Event) error {
			calls.Add(1)
			_, err := tx.Exec(ctx, `INSERT INTO event_effects (consumer, event_id) VALUES ($1, $2)`, e.Queue, e.ID)
			return err
		})
		waitFor(t, c, fmt.Sprintf(`skymail_events_consuming{queue=%q} 1`, queue))
		// The same event three times (a publisher's retry), then another.
		for range 3 {
			publish(t, broker, queue, "evt-1", cloudEvent("evt-1"))
		}
		publish(t, broker, queue, "evt-2", cloudEvent("evt-2"))
		waitFor(t, c,
			fmt.Sprintf(`skymail_events_consumed_total{queue=%q,outcome="processed"} 2`, queue),
			fmt.Sprintf(`skymail_events_consumed_total{queue=%q,outcome="duplicate"} 2`, queue))
		if n := count(t, pool, `SELECT count(*) FROM event_effects WHERE consumer = $1`, queue); n != 2 || calls.Load() != 2 {
			t.Fatalf("effects %d, calls %d", n, calls.Load())
		}
		if n := count(t, pool, `SELECT count(*) FROM consumed_events WHERE consumer = $1 AND source = '/forms'`, queue); n != 2 {
			t.Fatalf("records = %d", n)
		}
		emptyQueue(t, broker, queue)
	})

	t.Run("dead letters", func(t *testing.T) {
		queue := declare(t, broker, "core.dead")
		c := start(t, config, pool, queue, func(ctx context.Context, tx pgx.Tx, e events.Event) error {
			if _, err := tx.Exec(ctx, `INSERT INTO event_effects (consumer, event_id) VALUES ($1, $2)`, e.Queue, e.ID); err != nil {
				return err
			}
			switch e.ID {
			case "permanent":
				return events.Permanent(errors.New("unknown schema version"))
			case "transient":
				return errors.New("peer answered 503")
			case "panic":
				panic("handler bug")
			}
			return nil
		})
		waitFor(t, c, fmt.Sprintf(`skymail_events_consuming{queue=%q} 1`, queue))
		publish(t, broker, queue, "bad", []byte(`{"id":"bad"}`))
		publish(t, broker, queue, "permanent", cloudEvent("permanent"))
		publish(t, broker, queue, "transient", cloudEvent("transient"))
		publish(t, broker, queue, "panic", cloudEvent("panic"))
		// The transient one went through both wait queues first: three
		// in-process tries on each of its three visits.
		waitFor(t, c,
			fmt.Sprintf(`skymail_events_dlq_total{queue=%q,reason="invalid_envelope"} 1`, queue),
			fmt.Sprintf(`skymail_events_dlq_total{queue=%q,reason="permanent"} 1`, queue),
			fmt.Sprintf(`skymail_events_dlq_total{queue=%q,reason="retries_exhausted"} 1`, queue),
			fmt.Sprintf(`skymail_events_dlq_total{queue=%q,reason="handler_panic"} 1`, queue),
			fmt.Sprintf(`skymail_events_delayed_retries_total{queue=%q,wait="200ms"} 1`, queue),
			fmt.Sprintf(`skymail_events_delayed_retries_total{queue=%q,wait="400ms"} 1`, queue),
			fmt.Sprintf(`skymail_events_retries_total{queue=%q} 9`, queue))
		// All four are in the DLQ, the main queue and the wait queues are
		// empty, and nothing any handler wrote stayed.
		got := map[string]amqp.Delivery{}
		for range 4 {
			d := get(t, broker, queue+".dlq")
			got[d.MessageId] = d
		}
		for _, id := range []string{"bad", "permanent", "transient", "panic"} {
			if _, ok := got[id]; !ok {
				t.Fatalf("DLQ holds %v, not %s", got, id)
			}
		}
		if n := got["transient"].Headers[events.RetryCountHeader]; n != int32(2) {
			t.Fatalf("the transient one's count in the DLQ = %v", n)
		}
		emptyQueue(t, broker, queue)
		for _, w := range testWaits {
			emptyQueue(t, broker, events.WaitQueue(queue, w))
		}
		if n := count(t, pool, `SELECT count(*) FROM event_effects WHERE consumer = $1`, queue); n != 0 {
			t.Fatalf("effects = %d", n)
		}
		if n := count(t, pool, `SELECT count(*) FROM consumed_events WHERE consumer = $1`, queue); n != 0 {
			t.Fatalf("records = %d", n)
		}
	})

	t.Run("a delayed retry comes back through its wait queue and goes", func(t *testing.T) {
		queue := declare(t, broker, "core.later")
		var calls atomic.Int64
		c := start(t, config, pool, queue, func(ctx context.Context, tx pgx.Tx, e events.Event) error {
			// Down for the first visit (a try and three in-process
			// retries), up on the second.
			if calls.Add(1) <= 4 {
				return errors.New("Forms answered 503")
			}
			_, err := tx.Exec(ctx, `INSERT INTO event_effects (consumer, event_id) VALUES ($1, $2)`, e.Queue, e.ID)
			return err
		})
		waitFor(t, c, fmt.Sprintf(`skymail_events_consuming{queue=%q} 1`, queue))
		started := time.Now()
		publish(t, broker, queue, "later-1", cloudEvent("later-1"))
		waitFor(t, c,
			fmt.Sprintf(`skymail_events_consumed_total{queue=%q,outcome="delayed"} 1`, queue),
			fmt.Sprintf(`skymail_events_consumed_total{queue=%q,outcome="processed"} 1`, queue),
			fmt.Sprintf(`skymail_events_delayed_retries_total{queue=%q,wait="200ms"} 1`, queue))
		if waited := time.Since(started); waited < testWaits[0] {
			t.Fatalf("came back after %s, before its wait queue's %s", waited, testWaits[0])
		}
		if n := count(t, pool, `SELECT count(*) FROM event_effects WHERE consumer = $1 AND event_id = 'later-1'`, queue); n != 1 {
			t.Fatalf("effects = %d", n)
		}
		if n := count(t, pool, `SELECT count(*) FROM consumed_events WHERE consumer = $1`, queue); n != 1 {
			t.Fatalf("records = %d", n)
		}
		emptyQueue(t, broker, queue)
		emptyQueue(t, broker, queue+".dlq")
		emptyQueue(t, broker, events.WaitQueue(queue, testWaits[0]))
	})

	t.Run("a put-back from the DLQ starts the delayed retries over", func(t *testing.T) {
		queue := declare(t, broker, "core.putback")
		c := start(t, config, pool, queue, func(context.Context, pgx.Tx, events.Event) error {
			return errors.New("the database is down")
		})
		waitFor(t, c, fmt.Sprintf(`skymail_events_consuming{queue=%q} 1`, queue))
		publish(t, broker, queue, "back-1", cloudEvent("back-1"))
		waitFor(t, c, fmt.Sprintf(`skymail_events_dlq_total{queue=%q,reason="retries_exhausted"} 1`, queue))
		// As ops' put-back does (a shovel to the queue by its name through
		// the default exchange, properties and headers kept).
		d := get(t, broker, queue+".dlq")
		publishTo(t, broker, "", queue, amqp.Publishing{
			Headers: d.Headers, ContentType: d.ContentType, DeliveryMode: amqp.Persistent,
			MessageId: d.MessageId, Type: d.Type, AppId: d.AppId, Body: d.Body,
		})
		waitFor(t, c,
			fmt.Sprintf(`skymail_events_delayed_retries_total{queue=%q,wait="200ms"} 2`, queue),
			fmt.Sprintf(`skymail_events_delayed_retries_total{queue=%q,wait="400ms"} 2`, queue),
			fmt.Sprintf(`skymail_events_dlq_total{queue=%q,reason="retries_exhausted"} 2`, queue))
		if again := get(t, broker, queue+".dlq"); again.MessageId != "back-1" || again.Headers[events.RetryRoutingKeyHeader] != queue {
			t.Fatalf("DLQ again: %q %v", again.MessageId, again.Headers[events.RetryRoutingKeyHeader])
		}
	})

	t.Run("without its wait queue a transient failure goes to the DLQ", func(t *testing.T) {
		queue := declareWithoutWaits(t, broker, "core.nowait")
		c := start(t, config, pool, queue, func(_ context.Context, _ pgx.Tx, e events.Event) error {
			if e.ID == "fails" {
				return errors.New("peer answered 503")
			}
			return nil
		})
		waitFor(t, c, fmt.Sprintf(`skymail_events_consuming{queue=%q} 1`, queue))
		publish(t, broker, queue, "fails", cloudEvent("fails"))
		waitFor(t, c, fmt.Sprintf(`skymail_events_dlq_total{queue=%q,reason="retry_unavailable"} 1`, queue))
		if d := get(t, broker, queue+".dlq"); d.MessageId != "fails" {
			t.Fatalf("DLQ holds %q", d.MessageId)
		}
		// The queue goes on.
		publish(t, broker, queue, "goes", cloudEvent("goes"))
		waitFor(t, c, fmt.Sprintf(`skymail_events_consumed_total{queue=%q,outcome="processed"} 1`, queue))
	})

	t.Run("without the permission to publish a copy a transient failure goes to the DLQ", func(t *testing.T) {
		// A core user as before the delayed retries: read only.
		broker.AddUser(t, "core_readonly", corePassword, "^$", "^$", `^core\.[a-z]+$`)
		readonly := config
		readonly.Username = "core_readonly"
		queue := declare(t, broker, "core.readonly")
		var logs lockedLog
		c := events.NewConsumer(readonly, events.NewPostgres(pool), events.Options{
			RetryDelays: []time.Duration{10 * time.Millisecond},
			RetryWaits:  testWaits,
			Logf:        logs.Logf,
		})
		if err := c.Subscribe(events.Subscription{Queue: queue, Handle: func(context.Context, pgx.Tx, events.Event) error {
			return errors.New("peer answered 503")
		}}); err != nil {
			t.Fatal(err)
		}
		run(t, c)
		waitFor(t, c, fmt.Sprintf(`skymail_events_consuming{queue=%q} 1`, queue))
		publish(t, broker, queue, "refused", cloudEvent("refused"))
		waitFor(t, c, fmt.Sprintf(`skymail_events_dlq_total{queue=%q,reason="retry_unavailable"} 1`, queue))
		if d := get(t, broker, queue+".dlq"); d.MessageId != "refused" {
			t.Fatalf("DLQ holds %q", d.MessageId)
		}
		emptyQueue(t, broker, events.WaitQueue(queue, testWaits[0]))
		if !strings.Contains(logs.String(), "ACCESS_REFUSED") {
			t.Fatalf("the log does not say the broker refused the copy:\n%s", logs.String())
		}
	})

	t.Run("unrelated events are acked and not recorded", func(t *testing.T) {
		queue := declare(t, broker, "core.unrelated")
		c := start(t, config, pool, queue, func(context.Context, pgx.Tx, events.Event) error {
			return fmt.Errorf("form nobody linked: %w", events.ErrUnrelated)
		})
		waitFor(t, c, fmt.Sprintf(`skymail_events_consuming{queue=%q} 1`, queue))
		publish(t, broker, queue, "u1", cloudEvent("u1"))
		waitFor(t, c, fmt.Sprintf(`skymail_events_consumed_total{queue=%q,outcome="unrelated"} 1`, queue))
		emptyQueue(t, broker, queue)
		emptyQueue(t, broker, queue+".dlq")
		if n := count(t, pool, `SELECT count(*) FROM consumed_events WHERE consumer = $1`, queue); n != 0 {
			t.Fatalf("records = %d", n)
		}
	})

	t.Run("reconnects after the broker drops the connection", func(t *testing.T) {
		queue := declare(t, broker, "core.reconnect")
		c := start(t, config, pool, queue, func(context.Context, pgx.Tx, events.Event) error { return nil })
		waitFor(t, c, "skymail_events_connected 1", fmt.Sprintf(`skymail_events_consuming{queue=%q} 1`, queue))
		broker.Ctl(t, "close_all_user_connections", coreUser, "test: dropped")
		waitFor(t, c, "skymail_events_connected 0")
		waitFor(t, c, "skymail_events_connected 1", fmt.Sprintf(`skymail_events_consuming{queue=%q} 1`, queue))
		publish(t, broker, queue, "after", cloudEvent("after"))
		waitFor(t, c, fmt.Sprintf(`skymail_events_consumed_total{queue=%q,outcome="processed"} 1`, queue))
	})

	t.Run("a missing queue does not stop the others", func(t *testing.T) {
		queue := declare(t, broker, "core.present")
		c := events.NewConsumer(config, events.NewPostgres(pool), events.Options{
			MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
		})
		for _, q := range []string{"core.missing", queue} {
			if err := c.Subscribe(events.Subscription{Queue: q, Handle: func(context.Context, pgx.Tx, events.Event) error { return nil }}); err != nil {
				t.Fatal(err)
			}
		}
		run(t, c)
		waitFor(t, c, fmt.Sprintf(`skymail_events_consuming{queue=%q} 1`, queue))
		publish(t, broker, queue, "p1", cloudEvent("p1"))
		waitFor(t, c, fmt.Sprintf(`skymail_events_consumed_total{queue=%q,outcome="processed"} 1`, queue))
		if !strings.Contains(c.Prometheus(), `skymail_events_consuming{queue="core.missing"} 0`) {
			t.Fatal(c.Prometheus())
		}
		// Once ops declares it, the consumer picks it up.
		declare(t, broker, "core.missing")
		waitFor(t, c, `skymail_events_consuming{queue="core.missing"} 1`)
	})

	t.Run("a shutdown returns the deliveries in hand to the queue", func(t *testing.T) {
		queue := declare(t, broker, "core.shutdown")
		inside := make(chan struct{}, 1)
		c := events.NewConsumer(config, events.NewPostgres(pool), events.Options{})
		if err := c.Subscribe(events.Subscription{Queue: queue, Handle: func(ctx context.Context, tx pgx.Tx, e events.Event) error {
			if _, err := tx.Exec(ctx, `INSERT INTO event_effects (consumer, event_id) VALUES ($1, $2)`, e.Queue, e.ID); err != nil {
				return err
			}
			inside <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := c.Run(ctx)
		publish(t, broker, queue, "slow", cloudEvent("slow"))
		select {
		case <-inside:
		case <-time.After(30 * time.Second):
			t.Fatal("the handler never ran")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the consumer did not stop")
		}
		d := get(t, broker, queue)
		if d.MessageId != "slow" || !d.Redelivered {
			t.Fatalf("got %q redelivered %v", d.MessageId, d.Redelivered)
		}
		emptyQueue(t, broker, queue+".dlq")
		if n := count(t, pool, `SELECT count(*) FROM event_effects WHERE consumer = $1`, queue); n != 0 {
			t.Fatalf("effects = %d", n)
		}
	})

	t.Run("a resource alarm sends the copies to the DLQ and holds up nothing", func(t *testing.T) {
		testAlarm(t, broker, config, pool)
	})

	t.Run("a cancelled consumer stops its handlers while every slot is busy", func(t *testing.T) {
		queue := declare(t, broker, "core.busy")
		inside := make(chan struct{}, 3)
		stopped := make(chan struct{}, 3)
		c := events.NewConsumer(config, events.NewPostgres(pool), events.Options{
			RetryDelays: []time.Duration{time.Hour},
			MinBackoff:  50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond,
			Logf: t.Logf,
		})
		if err := c.Subscribe(events.Subscription{Queue: queue, Handle: func(ctx context.Context, _ pgx.Tx, _ events.Event) error {
			inside <- struct{}{}
			<-ctx.Done()
			stopped <- struct{}{}
			return ctx.Err()
		}}); err != nil {
			t.Fatal(err)
		}
		run(t, c)
		waitFor(t, c, fmt.Sprintf(`skymail_events_consuming{queue=%q} 1`, queue))
		for _, id := range []string{"b1", "b2", "b3"} {
			publish(t, broker, queue, id, cloudEvent(id))
		}
		for range events.DefaultConcurrency {
			select {
			case <-inside:
			case <-time.After(30 * time.Second):
				t.Fatal("the handlers never ran")
			}
		}
		// The third delivery is in hand, waiting for a slot. Deleting the
		// queue makes the broker cancel the consumer.
		time.Sleep(300 * time.Millisecond)
		if _, err := broker.Admin(t).QueueDelete(queue, false, false, false); err != nil {
			t.Fatal(err)
		}
		for range events.DefaultConcurrency {
			select {
			case <-stopped:
			case <-time.After(10 * time.Second):
				t.Fatal("the handlers kept running after the broker cancelled the consumer")
			}
		}
	})
}

// A memory alarm blocks the connection that publishes the copies: the
// first copy gives up within the publish's bound, the next fails at once,
// both deliveries go to the DLQ (retry_unavailable) without holding the
// handlers, and a shutdown during the alarm ends. Run last: the alarm is
// the whole node's.
func testAlarm(t *testing.T, broker *testrabbitmq.Broker, config events.Config, pool *pgxpool.Pool) {
	queue := declare(t, broker, "core.alarm")
	inside := make(chan struct{}, 2)
	release := make(chan struct{})
	c := events.NewConsumer(config, events.NewPostgres(pool), events.Options{
		RetryDelays: []time.Duration{10 * time.Millisecond},
		RetryWaits:  testWaits,
		MinBackoff:  50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond,
		Logf: t.Logf,
	})
	if err := c.Subscribe(events.Subscription{Queue: queue, Handle: func(ctx context.Context, _ pgx.Tx, _ events.Event) error {
		select {
		case inside <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return errors.New("Forms answered 503")
	}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := c.Run(ctx)
	waitFor(t, c, fmt.Sprintf(`skymail_events_consuming{queue=%q} 1`, queue))
	publish(t, broker, queue, "alarm-1", cloudEvent("alarm-1"))
	publish(t, broker, queue, "alarm-2", cloudEvent("alarm-2"))
	for range 2 {
		select {
		case <-inside:
		case <-time.After(30 * time.Second):
			t.Fatal("the handlers never ran")
		}
	}

	broker.Ctl(t, "set_vm_memory_high_watermark", "0.0000001")
	t.Cleanup(func() {
		broker.Ctl(t, "set_vm_memory_high_watermark", "0.6")
		waitAlarm(t, broker, false)
	})
	waitAlarm(t, broker, true)

	started := time.Now()
	close(release)
	waitFor(t, c, fmt.Sprintf(`skymail_events_dlq_total{queue=%q,reason="retry_unavailable"} 2`, queue))
	if took := time.Since(started); took > 15*time.Second {
		t.Fatalf("the copies took %s to give up", took)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the consumer did not stop during the alarm")
	}

	broker.Ctl(t, "set_vm_memory_high_watermark", "0.6")
	waitAlarm(t, broker, false)
	got := map[string]bool{}
	for range 2 {
		got[get(t, broker, queue+".dlq").MessageId] = true
	}
	if !got["alarm-1"] || !got["alarm-2"] {
		t.Fatalf("DLQ holds %v", got)
	}
}

// waitAlarm waits until the node's memory alarm is on or off.
func waitAlarm(t *testing.T, broker *testrabbitmq.Broker, on bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		alarms := broker.Ctl(t, "eval", "rabbit_alarm:get_alarms().")
		if strings.Contains(alarms, "memory") == on {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("memory alarm never %v: %s", on, alarms)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// declare sets up a consumer queue as ops' topology does (SPEC §2.4), bound
// to test.events by its own name, its DLQ and its wait queues: one per
// testWaits, with that TTL, bound to the retry exchange by its name, and
// dead-lettering back to the queue through the retry exchange by the queue's
// name.
func declare(t *testing.T, broker *testrabbitmq.Broker, queue string) string {
	t.Helper()
	declareWithoutWaits(t, broker, queue)
	admin := broker.Admin(t)
	if err := admin.QueueBind(queue, queue, events.RetryExchange, false, nil); err != nil {
		t.Fatal(err)
	}
	for _, wait := range testWaits {
		name := events.WaitQueue(queue, wait)
		if _, err := admin.QueueDeclare(name, true, false, false, false, amqp.Table{
			"x-queue-type":              "quorum",
			"x-message-ttl":             wait.Milliseconds(),
			"x-dead-letter-exchange":    events.RetryExchange,
			"x-dead-letter-routing-key": queue,
			"x-dead-letter-strategy":    "at-least-once",
			"x-overflow":                "reject-publish",
		}); err != nil {
			t.Fatal(err)
		}
		if err := admin.QueueBind(name, name, events.RetryExchange, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	return queue
}

// declareWithoutWaits sets up the queue and its DLQ alone.
func declareWithoutWaits(t *testing.T, broker *testrabbitmq.Broker, queue string) string {
	t.Helper()
	admin := broker.Admin(t)
	if _, err := admin.QueueDeclare(queue+".dlq", true, false, false, false, amqp.Table{"x-queue-type": "quorum"}); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueueBind(queue+".dlq", queue, "dlx", false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.QueueDeclare(queue, true, false, false, false, amqp.Table{
		"x-queue-type":              "quorum",
		"x-delivery-limit":          5,
		"x-dead-letter-exchange":    "dlx",
		"x-dead-letter-routing-key": queue,
		"x-dead-letter-strategy":    "at-least-once",
		"x-overflow":                "reject-publish",
	}); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueueBind(queue, queue, "test.events", false, nil); err != nil {
		t.Fatal(err)
	}
	return queue
}

func start(t *testing.T, config events.Config, pool *pgxpool.Pool, queue string, handle events.Handler) *events.Consumer {
	t.Helper()
	c := events.NewConsumer(config, events.NewPostgres(pool), events.Options{
		RetryDelays: []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond},
		RetryWaits:  testWaits,
		MinBackoff:  50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond,
		Logf: t.Logf,
	})
	if err := c.Subscribe(events.Subscription{Queue: queue, Handle: handle}); err != nil {
		t.Fatal(err)
	}
	run(t, c)
	return c
}

// lockedLog keeps a consumer's log lines for a test to read.
type lockedLog struct {
	mu    sync.Mutex
	lines strings.Builder
}

func (l *lockedLog) Logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.lines, format+"\n", args...)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lines.String()
}

func run(t *testing.T, c *events.Consumer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := c.Run(ctx)
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the consumer did not stop")
		}
	})
}

func cloudEvent(id string) []byte {
	return []byte(`{"specversion":"1.0","id":"` + id + `","source":"/forms","type":"forms.response.created",` +
		`"time":"2026-10-21T10:00:00Z","datacontenttype":"application/json",` +
		`"dataschema":"urn:skylab:schema:forms.response.created:1","data":{"formId":"f","responseId":"` + id + `"}}`)
}

// publish sends as a SKY LAB publisher does (SPEC §2.6): persistent, the
// CloudEvents content type, the event id as message-id, with confirms.
func publish(t *testing.T, broker *testrabbitmq.Broker, key, id string, body []byte) {
	t.Helper()
	publishMessage(t, broker, key, amqp.Publishing{
		ContentType: events.CloudEventsContentType, DeliveryMode: amqp.Persistent,
		MessageId: id, Type: "forms.response.created", AppId: "forms", Body: body,
	})
}

// publishMessage sends message to test.events with key, with confirms.
func publishMessage(t *testing.T, broker *testrabbitmq.Broker, key string, message amqp.Publishing) {
	t.Helper()
	publishTo(t, broker, "test.events", key, message)
}

// publishTo sends message to exchange with key, as the administrator, with
// confirms.
func publishTo(t *testing.T, broker *testrabbitmq.Broker, exchange, key string, message amqp.Publishing) {
	t.Helper()
	admin := broker.Admin(t)
	if err := admin.Confirm(false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	confirm, err := admin.PublishWithDeferredConfirmWithContext(ctx, exchange, key, false, false, message)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := confirm.WaitContext(ctx); err != nil || !ok {
		t.Fatalf("publish not confirmed: %v %v", ok, err)
	}
}

// get takes one message off queue, waiting for it.
func get(t *testing.T, broker *testrabbitmq.Broker, queue string) amqp.Delivery {
	t.Helper()
	admin := broker.Admin(t)
	deadline := time.Now().Add(30 * time.Second)
	for {
		d, ok, err := admin.Get(queue, true)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			return d
		}
		if time.Now().After(deadline) {
			t.Fatalf("nothing arrived on %s", queue)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func emptyQueue(t *testing.T, broker *testrabbitmq.Broker, queue string) {
	t.Helper()
	admin := broker.Admin(t)
	q, err := admin.QueueDeclarePassive(queue, true, false, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if q.Messages != 0 {
		t.Fatalf("%s holds %d messages", queue, q.Messages)
	}
}

// waitFor waits until the consumer's metrics hold every line.
func waitFor(t *testing.T, c *events.Consumer, lines ...string) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		text := c.Prometheus()
		missing := ""
		for _, line := range lines {
			if !strings.Contains(text, line+"\n") {
				missing = line
				break
			}
		}
		if missing == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("metrics never showed %s:\n%s", missing, text)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
