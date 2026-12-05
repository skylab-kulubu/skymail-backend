package exchangesync_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skykit-go/testkit/rabbitmq"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangesync"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangeworker"
)

// The users of the end-to-end test, with hub ticket 10's permissions:
// SkyMail reads its queues and writes its commands and retry copies; the
// worker reads its queue and writes the results and its retry copies.
// Neither configures anything.
const (
	skymailUser     = "skymail_test"
	skymailPassword = "skymail-test-password"
	workerUser      = "skymail_exchange_test"
	workerPassword  = "skymail-exchange-test-password"
)

// topology is ops' (hub ticket 10's patch) with short waits.
// skymailRetryExchange is SkyMail's retry exchange (cmd/skymail-backend).
const skymailRetryExchange = "skymail.retry"

func topology(t *testing.T, broker *rabbitmq.Broker, waits []time.Duration) {
	t.Helper()
	admin := broker.Admin(t)
	for _, x := range []struct{ name, kind string }{
		{exchangecmd.CommandExchange, "direct"}, {exchangecmd.ResultExchange, "topic"},
		{exchangecmd.WorkerRetryExchange, "direct"}, {skymailRetryExchange, "direct"}, {"dlx", "direct"},
	} {
		if err := admin.ExchangeDeclare(x.name, x.kind, true, false, false, false, nil); err != nil {
			t.Fatal(err)
		}
	}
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
	consumer := func(queue, retry string, binds ...[2]string) {
		declare(queue+".dlq", amqp.Table{"x-queue-type": "quorum"}, [2]string{"dlx", queue})
		declare(queue, amqp.Table{
			"x-queue-type": "quorum", "x-delivery-limit": 5, "x-dead-letter-exchange": "dlx",
			"x-dead-letter-routing-key": queue, "x-dead-letter-strategy": "at-least-once", "x-overflow": "reject-publish",
		}, append(binds, [2]string{retry, queue})...)
		for _, wait := range waits {
			name := events.WaitQueue(queue, wait)
			declare(name, amqp.Table{
				"x-queue-type": "quorum", "x-message-ttl": wait.Milliseconds(),
				"x-dead-letter-exchange": retry, "x-dead-letter-routing-key": queue,
				"x-dead-letter-strategy": "at-least-once", "x-overflow": "reject-publish",
			}, [2]string{retry, name})
		}
	}
	consumer(exchangecmd.CommandQueue, exchangecmd.WorkerRetryExchange,
		[2]string{exchangecmd.CommandExchange, exchangecmd.KeyAdd}, [2]string{exchangecmd.CommandExchange, exchangecmd.KeyRemove})
	consumer(exchangecmd.ResultQueue, skymailRetryExchange,
		[2]string{exchangecmd.ResultExchange, exchangecmd.KeyAdded}, [2]string{exchangecmd.ResultExchange, exchangecmd.KeyRemoved},
		[2]string{exchangecmd.ResultExchange, exchangecmd.KeyFailed})
}

// logs keeps log lines for a test to read.
type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logs) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// TestEndToEnd runs SkyMail's side (the relay, the results' consumer) and the
// Exchange worker (fake mode) against a real RabbitMQ 4 and PostgreSQL: an
// address assigned in auto mode becomes active once the worker added it, a
// removal asked for makes it removed, an alias in use leaves it pending with
// the reason, and nothing logs an address. Every connection is AMQP over TLS
// as RABBITMQ_TLS=true sets it up (the CA file holds the root alone, the
// broker presents the intermediate and names itself by its DNS name), and
// the broker sees each of them so.
func TestEndToEnd(t *testing.T) {
	db := migrated(t)
	broker := rabbitmq.Fixture{Name: "skymail"}.Start(t)
	broker.AddUser(t, skymailUser, skymailPassword, "^$", `^skymail\.(retry|commands)$`, `^skymail\.(core|alias)$`)
	broker.AddUser(t, workerUser, workerPassword, "^$", `^(skymail\.events|skymail-exchange\.retry)$`, `^skymail\.exchange$`)
	waits := []time.Duration{200 * time.Millisecond}
	topology(t, broker, waits)
	auto(t)
	ctx, cancel := context.WithCancel(context.Background())
	log := &logs{}
	config := func(user, password string) events.Broker {
		return events.Broker{Host: rabbitmq.ServerName, Port: broker.TLSPort, Vhost: rabbitmq.Vhost, Username: user, Password: password,
			TLS: true, CACertFile: broker.CAFile}
	}
	consumerConfig := config(skymailUser, skymailPassword)
	consumerConfig.ConnectionName = "skymail-backend"

	// SkyMail: the relay and the consumer of skymail.alias.
	store := addresses.NewStore(db)
	relayConn := events.NewNamedPublishConnection(config(skymailUser, skymailPassword), "skymail-backend-exchange-relay")
	relay := exchangesync.NewRelay(db, events.NewMessagePublisher(relayConn, exchangecmd.CommandExchange),
		exchangesync.RelayOptions{Poll: 50 * time.Millisecond, Logf: log.logf})
	handler := exchangesync.NewHandler(eligible, nil, log.logf)
	consumer, err := events.NewConsumer(consumerConfig, events.NewPostgres(db), events.Options{
		RetryExchange: skymailRetryExchange,
		RetryDelays:   []time.Duration{10 * time.Millisecond}, RetryWaits: waits,
		MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, Logf: log.logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := consumer.Subscribe(handler.Subscription()); err != nil {
		t.Fatal(err)
	}

	// The worker.
	fake := exchangeworker.NewFake("info@yildizskylab.com")
	workerConn := events.NewNamedPublishConnection(config(workerUser, workerPassword), "skymail-exchange-worker-publisher")
	// The worker, reading each command's record from SkyMail's database as
	// GET /v1/exchange-commands/{id} does.
	worker := exchangeworker.NewWorker(config(workerUser, workerPassword), dbClaims{exchangesync.NewClaims(db, time.Now)}, "yildizskylab.com", fake,
		events.NewMessagePublisher(workerConn, exchangecmd.ResultExchange), events.NewMessagePublisher(workerConn, exchangecmd.WorkerRetryExchange),
		exchangeworker.NewMetrics(fake.Up, workerConn), exchangeworker.Options{
			RetryDelays: []time.Duration{10 * time.Millisecond}, RetryWaits: waits,
			MinBackoff: 50 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, Logf: log.logf,
		})
	stopped := []<-chan struct{}{relay.Run(ctx), consumer.Run(ctx), worker.Run(ctx)}
	t.Cleanup(func() {
		cancel()
		for _, s := range stopped {
			<-s
		}
		relayConn.Close()
		workerConn.Close()
	})

	wait := func(address, state string, exchange string) addresses.Address {
		t.Helper()
		deadline := time.Now().Add(45 * time.Second)
		for {
			list, err := store.List(context.Background(), addresses.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range list {
				if a.Address == address && a.State == state && a.Exchange != nil && a.Exchange.State == exchange {
					return a
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s never %s with exchange %s: %s", address, state, exchange, states(t, db, address))
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	t.Run("assigned → added → active; released, removal asked → removed", func(t *testing.T) {
		const addr = "uctan.uca@yildizskylab.com"
		if _, err := store.AssignMember(context.Background(), yk, addr, uuid.NewString(), member, time.Now()); err != nil {
			t.Fatal(err)
		}
		wait(addr, addresses.StateActive, "succeeded")
		if !fake.Has(addr) {
			t.Fatal("not in the fake mailbox")
		}
		if _, err := store.Release(context.Background(), yk, addr, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RequestRemoval(context.Background(), yk, addr, time.Now()); err != nil {
			t.Fatal(err)
		}
		wait(addr, addresses.StateRemoved, "succeeded")
		if fake.Has(addr) {
			t.Fatal("still in the fake mailbox")
		}
		if got := states(t, db, addr); got != "add 1 succeeded, remove 2 succeeded" {
			t.Fatalf("%s", got)
		}
	})

	t.Run("in use: pending with the reason; YK retries once it is put right", func(t *testing.T) {
		const addr = "baska.alicida@yildizskylab.com"
		fake.FailWith(addr, &exchangeworker.OpError{Class: exchangecmd.ReasonAddressInUse, Permanent: true})
		if _, err := store.AssignMember(context.Background(), yk, addr, uuid.NewString(), member, time.Now()); err != nil {
			t.Fatal(err)
		}
		a := wait(addr, addresses.StatePending, "failed")
		if a.Exchange.Reason == nil || *a.Exchange.Reason != exchangecmd.ReasonAddressInUse {
			t.Fatalf("%+v", a.Exchange)
		}
		fake.FailWith(addr, nil)
		if _, err := store.RetryExchange(context.Background(), yk, addr, time.Now()); err != nil {
			t.Fatal(err)
		}
		relay.Wake()
		wait(addr, addresses.StateActive, "succeeded")
	})

	connections := broker.Ctl(t, "list_connections", "-p", rabbitmq.Vhost, "client_properties", "ssl")
	for _, name := range []string{"skymail-backend", "skymail-backend-exchange-relay", "skymail-exchange-worker", "skymail-exchange-worker-publisher"} {
		overTLS := false
		for _, line := range strings.Split(connections, "\n") {
			if strings.Contains(line, `"`+name+`"`) && strings.HasSuffix(strings.TrimSpace(line), "true") {
				overTLS = true
			}
		}
		if !overTLS {
			t.Fatalf("the broker does not see %s over TLS:\n%s", name, connections)
		}
	}

	text := log.text()
	for _, part := range []string{"@yildizskylab.com", "uctan", "baska.alicida", skymailPassword, workerPassword} {
		if strings.Contains(text, part) {
			t.Fatalf("a line carries %q:\n%s", part, text)
		}
	}
}
