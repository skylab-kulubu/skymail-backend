package exchangeworker_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skylab-kulubu/skymail-backend/internal/amqppub"
	"github.com/skylab-kulubu/skymail-backend/internal/events"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangeworker"
)

const alias = "kagan.kivanc@yildizskylab.com"

// recorder is a Publisher that keeps what it was given, or fails.
type recorder struct {
	mu   sync.Mutex
	keys []string
	msgs []amqp.Publishing
	fail error
	// order is the shared log of publishes and acks.
	order *[]string
}

func (r *recorder) Publish(_ context.Context, key string, msg amqp.Publishing) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return r.fail
	}
	r.keys = append(r.keys, key)
	r.msgs = append(r.msgs, msg)
	if r.order != nil {
		*r.order = append(*r.order, "publish "+key)
	}
	return nil
}

// acker settles deliveries in memory.
type acker struct {
	order *[]string
}

func (a *acker) Ack(uint64, bool) error { *a.order = append(*a.order, "ack"); return nil }
func (a *acker) Nack(uint64, bool, bool) error {
	*a.order = append(*a.order, "nack")
	return nil
}
func (a *acker) Reject(uint64, bool) error { *a.order = append(*a.order, "reject"); return nil }

type harness struct {
	worker   *exchangeworker.Worker
	fake     *exchangeworker.Fake
	results  *recorder
	retries  *recorder
	metrics  *exchangeworker.Metrics
	log      *logs
	order    []string
	claims   *exchangeworker.FakeClaims
	now      time.Time
	attempts int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{fake: exchangeworker.NewFake("info@yildizskylab.com"), log: &logs{}, claims: exchangeworker.NewFakeClaims(),
		now: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	h.results = &recorder{order: &h.order}
	h.retries = &recorder{order: &h.order}
	h.metrics = exchangeworker.NewMetrics(h.fake.Up, amqppub.NewConnection(events.Config{}, "test"))
	h.worker = exchangeworker.NewWorker(events.Config{}, h.claims, "yildizskylab.com", h.fake,
		h.results, h.retries, h.metrics, exchangeworker.Options{
			RetryDelays: []time.Duration{time.Millisecond, time.Millisecond},
			Now:         func() time.Time { return h.now },
			Logf:        h.log.logf,
		})
	return h
}

// delivery is the command as the broker hands it to the worker.
func (h *harness) delivery(t *testing.T, c exchangecmd.Command) amqp.Delivery {
	t.Helper()
	routingKey, msg, err := exchangecmd.EncodeCommand(c)
	if err != nil {
		t.Fatal(err)
	}
	return amqp.Delivery{
		Acknowledger: &acker{order: &h.order}, Exchange: exchangecmd.CommandExchange, RoutingKey: routingKey,
		Headers: msg.Headers, ContentType: msg.ContentType, MessageId: msg.MessageId, Type: msg.Type,
		AppId: msg.AppId, DeliveryMode: msg.DeliveryMode, Timestamp: msg.Timestamp, Body: msg.Body,
	}
}

// command is a live command about alias: its record is in the claims.
func (h *harness) command(op exchangecmd.Operation) exchangecmd.Command {
	return h.commandAbout(op, alias)
}

// commandAbout is a live command whose record names address.
func (h *harness) commandAbout(op exchangecmd.Operation, address string) exchangecmd.Command {
	c := exchangecmd.Command{ID: uuid.New(), Operation: op, Version: 2,
		CreatedAt: h.now.Add(-time.Minute), ExpiresAt: h.now.Add(time.Hour)}
	h.claims.Put(exchangecmd.Claim{ID: c.ID, Operation: op, Address: address, Version: 2})
	return c
}

// result is the one result published, decoded.
func (h *harness) result(t *testing.T) exchangecmd.Result {
	t.Helper()
	if len(h.results.msgs) != 1 {
		t.Fatalf("%d results", len(h.results.msgs))
	}
	msg := h.results.msgs[0]
	e, err := events.DecodeCloudEvent(events.Message{Body: msg.Body, ContentType: msg.ContentType, Headers: msg.Headers})
	if err != nil {
		t.Fatal(err)
	}
	r, err := exchangecmd.DecodeResult(e)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (h *harness) settled(t *testing.T, want ...string) {
	t.Helper()
	if strings.Join(h.order, ",") != strings.Join(want, ",") {
		t.Fatalf("settled %v, want %v", h.order, want)
	}
}

func TestHandle(t *testing.T) {
	ctx := context.Background()

	t.Run("added, then acked once the result is confirmed", func(t *testing.T) {
		h := newHarness(t)
		c := h.command(exchangecmd.OperationAdd)
		h.worker.Handle(ctx, h.delivery(t, c))
		h.settled(t, "publish skymail.alias.added", "ack")
		r := h.result(t)
		if r.CommandID != c.ID || r.Version != 2 || r.Outcome != exchangecmd.OutcomeAdded || r.Already || !h.fake.Has(alias) {
			t.Fatalf("%+v", r)
		}
		if r.ID() != exchangecmd.ResultID(c.ID) {
			t.Fatal("result id")
		}
		// The same command again: Exchange has it, the same result id.
		h.results.msgs, h.order = nil, nil
		h.worker.Handle(ctx, h.delivery(t, c))
		if r := h.result(t); !r.Already || r.ID() != exchangecmd.ResultID(c.ID) {
			t.Fatalf("%+v", r)
		}
		noAddress(t, h.log.text(), "kagan")
		if !strings.Contains(h.metrics.Prometheus(), `skymail_exchange_commands_total{type="add",outcome="already"} 1`) {
			t.Fatal(h.metrics.Prometheus())
		}
	})

	t.Run("removed; the primary address is never taken off", func(t *testing.T) {
		h := newHarness(t)
		h.worker.Handle(ctx, h.delivery(t, h.command(exchangecmd.OperationRemove)))
		if r := h.result(t); r.Outcome != exchangecmd.OutcomeRemoved || !r.Already {
			t.Fatalf("%+v", r)
		}
		h = newHarness(t)
		c := h.commandAbout(exchangecmd.OperationRemove, "info@yildizskylab.com")
		// info@ is reserved: refused before Exchange.
		h.worker.Handle(ctx, h.delivery(t, c))
		if r := h.result(t); r.Outcome != exchangecmd.OutcomeFailed || r.Reason != exchangecmd.ReasonInvalidAlias || h.fake.Calls != 0 {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("Exchange refuses the address for good: failed with its reason", func(t *testing.T) {
		for class, reason := range map[string]string{
			exchangecmd.ReasonAddressInUse:   exchangecmd.ReasonAddressInUse,
			exchangecmd.ReasonPrimaryAddress: exchangecmd.ReasonPrimaryAddress,
			exchangecmd.ReasonInvalidAlias:   exchangecmd.ReasonInvalidAlias,
			"something_else":                 exchangecmd.ReasonRejected,
		} {
			h := newHarness(t)
			h.fake.Fail[alias] = &exchangeworker.OpError{Class: class, Permanent: true}
			h.worker.Handle(ctx, h.delivery(t, h.command(exchangecmd.OperationAdd)))
			h.settled(t, "publish skymail.alias.failed", "ack")
			if r := h.result(t); r.Reason != reason || r.Operation != exchangecmd.OperationAdd || h.fake.Calls != 1 {
				t.Fatalf("%s: %+v", class, r)
			}
		}
	})

	t.Run("out of date: acked with no result, without asking SkyMail or Exchange", func(t *testing.T) {
		h := newHarness(t)
		c := h.command(exchangecmd.OperationRemove)
		c.ExpiresAt = h.now
		h.worker.Handle(ctx, h.delivery(t, c))
		h.settled(t, "ack")
		if len(h.results.msgs) != 0 || h.fake.Calls != 0 || h.claims.Calls != 0 {
			t.Fatal("an expired command was applied or answered")
		}
		if !strings.Contains(h.metrics.Prometheus(), `skymail_exchange_commands_total{type="remove",outcome="stale"} 1`) ||
			!strings.Contains(h.log.text(), `"why":"expired"`) {
			t.Fatalf("%s\n%s", h.metrics.Prometheus(), h.log.text())
		}
	})

	t.Run("the session or the configuration failing: never a result, the retries, then the DLQ", func(t *testing.T) {
		for _, class := range []string{exchangeworker.ClassForbidden, exchangeworker.ClassMailboxNotFound,
			exchangeworker.ClassParameterNotFound, exchangeworker.ClassCommandNotFound, exchangeworker.ClassCertificate} {
			h := newHarness(t)
			// Even when pwsh calls it permanent, the bridge does not; a
			// test double that does is the worker's to tame too.
			h.fake.Fail[alias] = &exchangeworker.OpError{Class: class}
			h.worker.Handle(ctx, h.delivery(t, h.command(exchangecmd.OperationAdd)))
			h.settled(t, "publish skymail.exchange.retry.10s", "ack")
			if len(h.results.msgs) != 0 || h.fake.Calls != 3 {
				t.Fatalf("%s: %d results, %d calls", class, len(h.results.msgs), h.fake.Calls)
			}
			if !strings.Contains(h.metrics.Prometheus(), `skymail_exchange_attempt_failures_total{class="`+class+`"} 3`) {
				t.Fatalf("%s:\n%s", class, h.metrics.Prometheus())
			}
		}
		// The fake's own refusal of a non-address class is transient too.
		h := newHarness(t)
		h.worker.Handle(ctx, h.delivery(t, h.commandAbout(exchangecmd.OperationAdd, "exchange-fail-forbidden.kagan@yildizskylab.com")))
		h.settled(t, "publish skymail.exchange.retry.10s", "ack")
	})

	t.Run("a record that is not the command's: failed without Exchange", func(t *testing.T) {
		h := newHarness(t)
		c := h.command(exchangecmd.OperationAdd)
		h.claims.Put(exchangecmd.Claim{ID: c.ID, Operation: exchangecmd.OperationRemove, Address: alias, Version: 2})
		h.worker.Handle(ctx, h.delivery(t, c))
		h.settled(t, "publish skymail.alias.failed", "ack")
		if r := h.result(t); r.Reason != exchangecmd.ReasonRejected || h.fake.Calls != 0 {
			t.Fatalf("%+v", r)
		}
		h = newHarness(t)
		c = h.commandAbout(exchangecmd.OperationAdd, "kagan@example.com")
		h.worker.Handle(ctx, h.delivery(t, c))
		if r := h.result(t); r.Reason != exchangecmd.ReasonInvalidAlias || h.fake.Calls != 0 {
			t.Fatalf("%+v", r)
		}
		noAddress(t, h.log.text(), "kagan")
	})

	t.Run("no longer live (410): acked, nothing applied, no result", func(t *testing.T) {
		h := newHarness(t)
		c := h.command(exchangecmd.OperationAdd)
		h.claims.Gone(c.ID)
		h.worker.Handle(ctx, h.delivery(t, c))
		h.settled(t, "ack")
		if len(h.results.msgs) != 0 || h.fake.Calls != 0 {
			t.Fatal("a stale command was applied or answered")
		}
		if !strings.Contains(h.metrics.Prometheus(), `skymail_exchange_commands_total{type="add",outcome="stale"} 1`) {
			t.Fatal(h.metrics.Prometheus())
		}
	})

	t.Run("unknown to SkyMail (404): to the DLQ, no result", func(t *testing.T) {
		h := newHarness(t)
		c := exchangecmd.Command{ID: uuid.New(), Operation: exchangecmd.OperationAdd, Version: 1,
			CreatedAt: h.now, ExpiresAt: h.now.Add(time.Hour)}
		h.worker.Handle(ctx, h.delivery(t, c))
		h.settled(t, "reject")
		if len(h.results.msgs) != 0 || h.fake.Calls != 0 {
			t.Fatal("an unknown command was applied or answered")
		}
		if !strings.Contains(h.metrics.Prometheus(), `skymail_exchange_dead_lettered_total{reason="unknown_command"} 1`) {
			t.Fatal(h.metrics.Prometheus())
		}
	})

	t.Run("SkyMail's API down: tried again like Exchange, the record read once", func(t *testing.T) {
		h := newHarness(t)
		h.claims.Fail = &exchangeworker.OpError{Class: exchangeworker.ClassAPIUnavailable}
		h.worker.Handle(ctx, h.delivery(t, h.command(exchangecmd.OperationAdd)))
		h.settled(t, "publish skymail.exchange.retry.10s", "ack")
		if h.claims.Calls != 3 || h.fake.Calls != 0 {
			t.Fatalf("claims %d, exchange %d", h.claims.Calls, h.fake.Calls)
		}
		if !strings.Contains(h.log.text(), `"class":"api_unavailable"`) {
			t.Fatal(h.log.text())
		}
		h = newHarness(t)
		h.fake.Fail[alias] = &exchangeworker.OpError{Class: exchangeworker.ClassThrottled}
		h.worker.Handle(ctx, h.delivery(t, h.command(exchangecmd.OperationAdd)))
		if h.claims.Calls != 1 || h.fake.Calls != 3 {
			t.Fatalf("claims %d, exchange %d", h.claims.Calls, h.fake.Calls)
		}
	})

	t.Run("transient: in-process retries, then the next wait queue", func(t *testing.T) {
		h := newHarness(t)
		h.fake.Fail[alias] = &exchangeworker.OpError{Class: exchangeworker.ClassThrottled}
		d := h.delivery(t, h.command(exchangecmd.OperationAdd))
		h.worker.Handle(ctx, d)
		h.settled(t, "publish skymail.exchange.retry.10s", "ack")
		sent := h.retries.msgs[0]
		if h.fake.Calls != 3 || sent.Headers[events.RetryCountHeader] != int32(1) ||
			sent.Headers[events.RetryRoutingKeyHeader] != "skymail.alias.add" || !bytes.Equal(sent.Body, d.Body) ||
			sent.MessageId != d.MessageId || sent.Headers["cloudEvents_id"] != d.Headers["cloudEvents_id"] {
			t.Fatalf("calls %d, copy %+v", h.fake.Calls, sent)
		}
		// Back from the 1 h wait queue (the fourth): to the DLQ.
		h.order = nil
		back := d
		back.Exchange, back.RoutingKey = exchangecmd.WorkerRetryExchange, exchangecmd.CommandQueue
		back.Headers = sent.Headers
		back.Headers[events.RetryCountHeader] = int32(4)
		h.worker.Handle(ctx, back)
		h.settled(t, "reject")
		metrics := h.metrics.Prometheus()
		for _, line := range []string{
			`skymail_exchange_commands_total{type="add",outcome="delayed"} 1`,
			`skymail_exchange_dead_lettered_total{reason="retries_exhausted"} 1`,
			`skymail_exchange_retries_total 4`,
		} {
			if !strings.Contains(metrics, line) {
				t.Fatalf("no %s in\n%s", line, metrics)
			}
		}
		noAddress(t, h.log.text(), "kagan")
	})

	t.Run("no wait queue takes the copy: to the DLQ", func(t *testing.T) {
		h := newHarness(t)
		h.fake.Fail[alias] = errors.New("anything")
		h.retries.fail = amqppub.ErrReturned
		h.worker.Handle(ctx, h.delivery(t, h.command(exchangecmd.OperationAdd)))
		h.settled(t, "reject")
		if !strings.Contains(h.metrics.Prometheus(), `skymail_exchange_publish_failures_total{target="retry",reason="returned"} 1`) {
			t.Fatal(h.metrics.Prometheus())
		}
	})

	t.Run("a result the broker does not take: the command waits and comes again", func(t *testing.T) {
		h := newHarness(t)
		h.results.fail = amqppub.ErrNacked
		h.worker.Handle(ctx, h.delivery(t, h.command(exchangecmd.OperationAdd)))
		h.settled(t, "publish skymail.exchange.retry.10s", "ack")
	})

	t.Run("not a command: to the DLQ, no result", func(t *testing.T) {
		h := newHarness(t)
		d := h.delivery(t, h.command(exchangecmd.OperationAdd))
		d.Headers = amqp.Table{}
		d.Body = []byte("not json")
		h.worker.Handle(ctx, d)
		h.settled(t, "reject")

		h.order = nil
		d = h.delivery(t, h.command(exchangecmd.OperationAdd))
		d.Headers["cloudEvents_source"] = "https://api.yildizskylab.com"
		h.worker.Handle(ctx, d)
		h.settled(t, "reject")
		if len(h.results.msgs) != 0 || h.fake.Calls != 0 {
			t.Fatal("a result for a delivery that is no command")
		}
		if !strings.Contains(h.metrics.Prometheus(), `skymail_exchange_dead_lettered_total{reason="not_a_command"} 1`) {
			t.Fatal(h.metrics.Prometheus())
		}
	})

	t.Run("stopping mid-way leaves the delivery unsettled", func(t *testing.T) {
		h := newHarness(t)
		h.fake.Fail[alias] = errors.New("anything")
		stopped, cancel := context.WithCancel(ctx)
		cancel()
		h.worker.Handle(stopped, h.delivery(t, h.command(exchangecmd.OperationAdd)))
		h.settled(t)
	})
}
