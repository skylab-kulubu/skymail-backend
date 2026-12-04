package exchangeworker_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skykit-go/testkit/rabbitmq"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangeworker"
)

// The worker's RabbitMQ user, with hub ticket 10's permissions: no
// configure, write on skymail.events and its own retry exchange, read of
// skymail.exchange alone.
const (
	workerUser     = "skymail_exchange_test"
	workerPassword = "skymail-exchange-test-password"
)

// brokerWaits are the delayed retries of the broker test: the wait queues
// topology sets up have these TTLs.
var brokerWaits = []time.Duration{200 * time.Millisecond, 400 * time.Millisecond}

// topology sets up what ops' patch does (ops/wizards/rabbitmq, hub ticket
// 10), with test waits, and a queue the backend would read the results from.
func topology(t *testing.T, broker *rabbitmq.Broker) {
	t.Helper()
	admin := broker.Admin(t)
	for _, x := range []struct{ name, kind string }{
		{exchangecmd.CommandExchange, "direct"}, {exchangecmd.ResultExchange, "topic"},
		{exchangecmd.WorkerRetryExchange, "direct"}, {"dlx", "direct"},
	} {
		if err := admin.ExchangeDeclare(x.name, x.kind, true, false, false, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	queue := exchangecmd.CommandQueue
	declare := func(name string, args amqp.Table, binds ...[2]string) {
		t.Helper()
		if _, err := admin.QueueDeclare(name, true, false, false, false, args); err != nil {
			t.Fatal(err)
		}
		for _, b := range binds {
			if err := admin.QueueBind(name, b[1], b[0], false, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	declare(queue+".dlq", amqp.Table{"x-queue-type": "quorum"}, [2]string{"dlx", queue})
	declare(queue, amqp.Table{
		"x-queue-type": "quorum", "x-delivery-limit": 5, "x-dead-letter-exchange": "dlx",
		"x-dead-letter-routing-key": queue, "x-dead-letter-strategy": "at-least-once", "x-overflow": "reject-publish",
	}, [2]string{exchangecmd.CommandExchange, exchangecmd.KeyAdd}, [2]string{exchangecmd.CommandExchange, exchangecmd.KeyRemove},
		[2]string{exchangecmd.WorkerRetryExchange, queue})
	for _, wait := range brokerWaits {
		name := events.WaitQueue(queue, wait)
		declare(name, amqp.Table{
			"x-queue-type": "quorum", "x-message-ttl": wait.Milliseconds(),
			"x-dead-letter-exchange": exchangecmd.WorkerRetryExchange, "x-dead-letter-routing-key": queue,
			"x-dead-letter-strategy": "at-least-once", "x-overflow": "reject-publish",
		}, [2]string{exchangecmd.WorkerRetryExchange, name})
	}
	declare(exchangecmd.ResultQueue, amqp.Table{"x-queue-type": "quorum"}, [2]string{exchangecmd.ResultExchange, "skymail.alias.*"})
}

// testBroker is the tests' RabbitMQ.
var testBroker = rabbitmq.Fixture{Name: "skymail"}

// TestBroker runs the worker (fake mode) against a real RabbitMQ 4 with the
// topology ops sets up and the permissions its user has: commands in,
// results out, the delayed retries, the DLQ, and no address in a log line.
func TestBroker(t *testing.T) {
	broker := testBroker.Start(t)
	broker.AddUser(t, workerUser, workerPassword, "^$", `^(skymail\.events|skymail-exchange\.retry)$`, `^skymail\.exchange$`)
	topology(t, broker)
	config := events.Broker{Host: broker.Host, Port: broker.Port, Vhost: rabbitmq.Vhost, Username: workerUser, Password: workerPassword}

	claims := exchangeworker.NewFakeClaims()
	fake := exchangeworker.NewFake("info@yildizskylab.com")
	log := &logs{}
	publishing := events.NewNamedPublishConnection(config, "skymail-exchange-worker-publisher")
	t.Cleanup(publishing.Close)
	metrics := exchangeworker.NewMetrics(fake.Up, publishing)
	worker := exchangeworker.NewWorker(config, claims, "yildizskylab.com", fake,
		events.NewMessagePublisher(publishing, exchangecmd.ResultExchange), events.NewMessagePublisher(publishing, exchangecmd.WorkerRetryExchange),
		metrics, exchangeworker.Options{
			RetryDelays: []time.Duration{10 * time.Millisecond, 10 * time.Millisecond},
			RetryWaits:  brokerWaits,
			MinBackoff:  50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond,
			Logf: log.logf,
		})
	ctx, cancel := context.WithCancel(context.Background())
	stopped := worker.Run(ctx)
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	waitMetrics(t, metrics, "skymail_exchange_consuming 1")

	send := func(op exchangecmd.Operation, address string, expires time.Time) exchangecmd.Command {
		t.Helper()
		c := exchangecmd.Command{ID: uuid.New(), Operation: op, Version: 1,
			CreatedAt: time.Now(), ExpiresAt: expires}
		claims.Put(exchangecmd.Claim{ID: c.ID, Operation: op, Address: address, Version: 1})
		routingKey, msg, err := exchangecmd.EncodeCommand(c)
		if err != nil {
			t.Fatal(err)
		}
		publishTo(t, broker, exchangecmd.CommandExchange, routingKey, msg)
		return c
	}
	result := func(c exchangecmd.Command) exchangecmd.Result {
		t.Helper()
		d := get(t, broker, exchangecmd.ResultQueue)
		e, err := events.DecodeCloudEvent(events.Message{Body: d.Body, ContentType: d.ContentType, Headers: d.Headers})
		if err != nil {
			t.Fatal(err)
		}
		r, err := exchangecmd.DecodeResult(e)
		if err != nil {
			t.Fatal(err)
		}
		if r.CommandID != c.ID || d.MessageId != r.ID().String() || d.AppId != exchangecmd.ResultAppID ||
			d.DeliveryMode != amqp.Persistent || d.RoutingKey != r.Key() {
			t.Fatalf("result %+v of %s, delivery %+v", r, c.ID, d)
		}
		return r
	}
	later := time.Now().Add(time.Hour)

	t.Run("added, already there, removed", func(t *testing.T) {
		c := send(exchangecmd.OperationAdd, alias, later)
		if r := result(c); r.Outcome != exchangecmd.OutcomeAdded || r.Already || !fake.Has(alias) {
			t.Fatalf("%+v", r)
		}
		c = send(exchangecmd.OperationAdd, alias, later)
		if r := result(c); !r.Already {
			t.Fatalf("%+v", r)
		}
		c = send(exchangecmd.OperationRemove, alias, later)
		if r := result(c); r.Outcome != exchangecmd.OutcomeRemoved || r.Already || fake.Has(alias) {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("failed for good: the reason, no retry", func(t *testing.T) {
		c := send(exchangecmd.OperationAdd, "exchange-fail-address-in-use.kagan@yildizskylab.com", later)
		if r := result(c); r.Outcome != exchangecmd.OutcomeFailed || r.Reason != exchangecmd.ReasonAddressInUse {
			t.Fatalf("%+v", r)
		}
		// Out of date: applied nowhere, answered with nothing (the
		// backend's sweeper marks it expired); the next result is the
		// next command's.
		c = send(exchangecmd.OperationRemove, "ayse@yildizskylab.com", time.Now().Add(-time.Second))
		next := send(exchangecmd.OperationAdd, "exchange-fail-invalid-alias.ayse@yildizskylab.com", later)
		if r := result(next); r.CommandID != next.ID || r.Reason != exchangecmd.ReasonInvalidAlias {
			t.Fatalf("%+v (the expired %s answered?)", r, c.ID)
		}
	})

	t.Run("transient: both wait queues, then the DLQ with no result", func(t *testing.T) {
		stuck := "zeynep.yilmaz@yildizskylab.com"
		fake.FailWith(stuck, &exchangeworker.OpError{Class: exchangeworker.ClassThrottled})
		c := send(exchangecmd.OperationAdd, stuck, later)
		d := get(t, broker, exchangecmd.CommandQueue+".dlq")
		if d.MessageId != c.ID.String() || d.Headers[events.RetryCountHeader] != int32(2) ||
			d.Headers[events.RetryRoutingKeyHeader] != exchangecmd.KeyAdd {
			t.Fatalf("%+v", d)
		}
		waitMetrics(t, metrics, `skymail_exchange_dead_lettered_total{reason="retries_exhausted"} 1`,
			`skymail_exchange_commands_total{type="add",outcome="delayed"} 2`, `skymail_exchange_retries_total 6`)
		empty(t, broker, exchangecmd.ResultQueue)
		for _, w := range brokerWaits {
			empty(t, broker, events.WaitQueue(exchangecmd.CommandQueue, w))
		}
		// Taken back from the DLQ by ops once Exchange is well: it is a
		// fresh start.
		fake.FailWith(stuck, nil)
		d.Headers[events.RetryCountHeader] = int32(2)
		publishTo(t, broker, "", exchangecmd.CommandQueue, amqp.Publishing{
			Headers: d.Headers, ContentType: d.ContentType, MessageId: d.MessageId, Type: d.Type,
			AppId: d.AppId, DeliveryMode: amqp.Persistent, Body: d.Body,
		})
		if r := result(c); r.Outcome != exchangecmd.OutcomeAdded {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("not a command: the DLQ", func(t *testing.T) {
		publishTo(t, broker, exchangecmd.CommandExchange, exchangecmd.KeyAdd, amqp.Publishing{
			ContentType: "application/json", MessageId: "garbage", Body: []byte(`{"alias":"kagan@yildizskylab.com"}`),
		})
		if d := get(t, broker, exchangecmd.CommandQueue+".dlq"); d.MessageId != "garbage" {
			t.Fatalf("%+v", d)
		}
	})

	t.Run("the publisher: unroutable and refused are errors", func(t *testing.T) {
		ctx := context.Background()
		results := events.NewMessagePublisher(publishing, exchangecmd.ResultExchange)
		defer results.Close()
		err := results.Publish(ctx, "skymail.unbound", amqp.Publishing{Body: []byte("{}")})
		if events.PublishFailure(err) != "returned" {
			t.Fatalf("%v", err)
		}
		// A routed one right after, on the same channel.
		_, msg, _ := exchangecmd.EncodeResult(exchangecmd.Done(exchangecmd.Command{ID: uuid.New(), Operation: exchangecmd.OperationAdd, Version: 1}, true, time.Now()))
		if err := results.Publish(ctx, exchangecmd.KeyAdded, msg); err != nil {
			t.Fatal(err)
		}
		get(t, broker, exchangecmd.ResultQueue)
		commands := events.NewMessagePublisher(publishing, exchangecmd.CommandExchange)
		defer commands.Close()
		if err := commands.Publish(ctx, exchangecmd.KeyAdd, amqp.Publishing{Body: []byte("{}")}); events.PublishFailure(err) != "closed" {
			t.Fatalf("the worker's user wrote to skymail.commands: %v", err)
		}
	})

	// With RABBITMQ_TLS=true a broker that cannot show a certificate the
	// CA file trusts, for the host it was dialed by, is refused like one
	// that is down: the worker never consumes, and the log says why without
	// the password.
	t.Run("over TLS a broker it cannot verify is refused", func(t *testing.T) {
		for name, change := range map[string]func(*events.Broker){
			"another CA":   func(c *events.Broker) { c.CACertFile = rabbitmq.UntrustedCAFile(t) },
			"another name": func(c *events.Broker) { c.Host = broker.Host },
		} {
			t.Run(name, func(t *testing.T) {
				secure := config
				secure.Host, secure.Port, secure.TLS, secure.CACertFile = rabbitmq.ServerName, broker.TLSPort, true, broker.CAFile
				change(&secure)
				refusedLog := &logs{}
				refusedMetrics := exchangeworker.NewMetrics(fake.Up, nil)
				refused := exchangeworker.NewWorker(secure, claims, "yildizskylab.com", fake, nil, nil, refusedMetrics, exchangeworker.Options{
					MinBackoff: 50 * time.Millisecond, MaxBackoff: 100 * time.Millisecond, Logf: refusedLog.logf,
				})
				ctx, cancel := context.WithCancel(context.Background())
				stopped := refused.Run(ctx)
				defer func() {
					cancel()
					<-stopped
				}()
				deadline := time.Now().Add(30 * time.Second)
				for strings.Count(refusedLog.text(), "exchange_worker_connect_failed") < 2 {
					if time.Now().After(deadline) {
						t.Fatalf("no refusals:\n%s", refusedLog.text())
					}
					time.Sleep(50 * time.Millisecond)
				}
				if text := refusedMetrics.Prometheus(); !strings.Contains(text, "skymail_exchange_rabbitmq_connected 0\n") {
					t.Fatalf("connected to a broker it could not verify:\n%s", text)
				}
				if text := refusedLog.text(); !strings.Contains(text, "certificate") || strings.Contains(text, workerPassword) {
					t.Fatalf("the log does not say why, or says too much:\n%s", text)
				}
			})
		}
	})

	noAddress(t, log.text(), "kagan", "ayse", "zeynep")
	if strings.Contains(log.text(), workerPassword) {
		t.Fatal("the password is in a line")
	}
}

func waitMetrics(t *testing.T, m *exchangeworker.Metrics, lines ...string) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		text := m.Prometheus()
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
			t.Fatalf("no %s in\n%s", missing, text)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// publishTo sends message to exchange with key, as the administrator, with
// confirms.
func publishTo(t *testing.T, broker *rabbitmq.Broker, exchange, key string, message amqp.Publishing) {
	t.Helper()
	admin := broker.Admin(t)
	if err := admin.Confirm(false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	confirm, err := admin.PublishWithDeferredConfirmWithContext(ctx, exchange, key, true, false, message)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := confirm.WaitContext(ctx); err != nil || !ok {
		t.Fatalf("publish not confirmed: %v %v", ok, err)
	}
}

// get takes one message off queue, waiting for it.
func get(t *testing.T, broker *rabbitmq.Broker, queue string) amqp.Delivery {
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

func empty(t *testing.T, broker *rabbitmq.Broker, queue string) {
	t.Helper()
	q, err := broker.Admin(t).QueueDeclarePassive(queue, true, false, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if q.Messages != 0 {
		t.Fatalf("%s holds %d messages", queue, q.Messages)
	}
}
