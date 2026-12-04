// Bu dosya skylab-kulubu/core-backend@0fce921f internal/events/retry.go dosyasından kopyalanmıştır
// (core'un tüketicisi, gecikmeli yeniden deneme dalı; ADR-0071 eki 2026-12-04: aynı kalıp).

package events

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// Delayed retries (docs/integration-events.md "Delayed retries"): a
// transient failure the in-process retries did not get past is handed to a
// wait queue ops sets up, <queue>.retry.<wait> (core.forms.retry.10s), whose
// message TTL is that wait and whose dead-letter exchange takes the message
// back to the queue when the wait is over. Core publishes the copy to
// RetryExchange (the only exchange its user may write to), waits for the
// broker's confirm, and only then acks the delivery: a crash in between
// leaves two copies, and the second is a duplicate (consumed_events).
const (
	// RetryExchange is the direct exchange core publishes a delivery's
	// copy to, by its wait queue's name, and the one the wait queues
	// dead-letter it back through, by the queue's name.
	RetryExchange = "skymail.retry"
	// RetryCountHeader is how many delayed retries the copy has had: 1 in
	// the first wait queue. Read only from a delivery RetryExchange
	// brought back: a publisher's header, or ops' put-back from the DLQ
	// (which comes through the default exchange), starts from 0.
	RetryCountHeader = "skylab-retry-count"
	// RetryRoutingKeyHeader is the routing key the event was first
	// published with (Keycloak's provider puts the realm in it): the copy
	// comes back by the queue's name.
	RetryRoutingKeyHeader = "skylab-retry-routing-key"
)

// DefaultRetryWaits are the delayed retries' waits, after the in-process
// ones: about an hour and eleven minutes from the first failure to the DLQ.
// Each is a wait queue's TTL in ops' topology, and its name.
var DefaultRetryWaits = []time.Duration{10 * time.Second, time.Minute, 10 * time.Minute, time.Hour}

// retryPublishTimeout bounds one copy's publish and its confirm.
const retryPublishTimeout = 10 * time.Second

// WaitName is a wait as its wait queue's name ends: 10s, 1m, 10m, 1h, and
// 250ms for a test's.
func WaitName(wait time.Duration) string {
	switch {
	case wait <= 0:
		return "0s"
	case wait%time.Hour == 0:
		return strconv.FormatInt(int64(wait/time.Hour), 10) + "h"
	case wait%time.Minute == 0:
		return strconv.FormatInt(int64(wait/time.Minute), 10) + "m"
	case wait%time.Second == 0:
		return strconv.FormatInt(int64(wait/time.Second), 10) + "s"
	default:
		return strconv.FormatInt(int64(wait/time.Millisecond), 10) + "ms"
	}
}

// WaitQueue is queue's wait queue for wait: core.forms.retry.10s.
func WaitQueue(queue string, wait time.Duration) string {
	return queue + ".retry." + WaitName(wait)
}

// retriesOf is how many delayed retries d has had. Only a delivery that came
// back through RetryExchange counts them; any other way in (the publisher,
// ops' put-back from the DLQ through the default exchange) is a fresh start.
func retriesOf(d amqp.Delivery) int {
	if d.Exchange != RetryExchange {
		return 0
	}
	n, ok := headerInt(d.Headers[RetryCountHeader])
	if !ok || n < 0 {
		return 0
	}
	return n
}

// routingKeyOf is the key the event was first published with: a copy that
// came back from a wait queue (RetryExchange), or was put back from the DLQ
// by ops (the default exchange, which only ops may write to), carries it in
// RetryRoutingKeyHeader; any other delivery has its own.
func routingKeyOf(d amqp.Delivery) string {
	if d.Exchange == RetryExchange || d.Exchange == "" {
		if key, ok := d.Headers[RetryRoutingKeyHeader].(string); ok && key != "" {
			return key
		}
	}
	return d.RoutingKey
}

// headerInt reads a whole number AMQP may carry in any of its integer types.
func headerInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int8:
		return int(n), true
	case int16:
		return int(n), true
	case int32:
		return int(n), true
	case int64:
		return int(n), true
	case uint8:
		return int(n), true
	case uint16:
		return int(n), true
	case uint32:
		return int(n), true
	}
	return 0, false
}

// brokerHeaders are the headers the broker writes on a dead-lettered or
// redelivered message. A copy leaves them behind: it is a new message, and
// the wait queue's dead-lettering writes its own.
var brokerHeaders = []string{
	"x-death", "x-delivery-count",
	"x-first-death-exchange", "x-first-death-queue", "x-first-death-reason",
	"x-last-death-exchange", "x-last-death-queue", "x-last-death-reason",
}

// retryCopy is d as it goes to a wait queue: the same body, message id,
// type and content type (the event's id stays the same, so the copy is the
// same event), persistent, with its count of delayed retries and the
// routing key it was first published with. The user id is left out (the
// broker checks it against the publishing user) and so is an expiration.
func retryCopy(d amqp.Delivery, retries int) amqp.Publishing {
	headers := amqp.Table{}
	for k, v := range d.Headers {
		headers[k] = v
	}
	for _, k := range brokerHeaders {
		delete(headers, k)
	}
	if _, ok := headers[RetryRoutingKeyHeader].(string); !ok || (d.Exchange != RetryExchange && d.Exchange != "") {
		headers[RetryRoutingKeyHeader] = d.RoutingKey
	}
	headers[RetryCountHeader] = int32(retries)
	return amqp.Publishing{
		Headers:         headers,
		ContentType:     d.ContentType,
		ContentEncoding: d.ContentEncoding,
		DeliveryMode:    amqp.Persistent,
		Priority:        d.Priority,
		CorrelationId:   d.CorrelationId,
		ReplyTo:         d.ReplyTo,
		MessageId:       d.MessageId,
		Timestamp:       d.Timestamp,
		Type:            d.Type,
		AppId:           d.AppId,
		Body:            d.Body,
	}
}

// retryPublisher hands a copy to a wait queue: nil once the broker has
// confirmed it was routed and stored.
type retryPublisher interface {
	publish(ctx context.Context, waitQueue string, msg amqp.Publishing) error
	close()
}

// brokerRetry publishes on a connection of its own ("skymail-backend-retry"),
// opened when the first copy needs it and again after it is lost:
// RabbitMQ blocks a connection that publishes when a resource alarm goes
// off, and the consumer's connection must keep acking then. Each copy gets a
// channel of its own in confirm mode, mandatory: a wait queue that is
// missing comes back as a return, a full one as a nack, a refused
// permission as the channel's close, and every one of them is an error.
type brokerRetry struct {
	config Config
	dial   func(Config) (*amqp.Connection, error)

	mu   sync.Mutex
	conn *amqp.Connection
}

func (r *brokerRetry) publish(ctx context.Context, waitQueue string, msg amqp.Publishing) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, retryPublishTimeout)
	defer cancel()
	if r.conn == nil || r.conn.IsClosed() {
		conn, err := r.dial(r.config)
		if err != nil {
			return fmt.Errorf("retry connection: %w", err)
		}
		r.conn = conn
	}
	ch, err := r.conn.Channel()
	if err != nil {
		_ = r.conn.Close()
		r.conn = nil
		return fmt.Errorf("retry channel: %w", err)
	}
	defer func() { _ = ch.Close() }()
	closed := ch.NotifyClose(make(chan *amqp.Error, 1))
	returned := ch.NotifyReturn(make(chan amqp.Return, 1))
	if err := ch.Confirm(false); err != nil {
		return fmt.Errorf("retry channel confirm mode: %w", err)
	}
	confirm, err := ch.PublishWithDeferredConfirmWithContext(ctx, RetryExchange, waitQueue, true, false, msg)
	if err != nil {
		return fmt.Errorf("publish to %s: %w", waitQueue, err)
	}
	acked, err := confirm.WaitContext(ctx)
	if err != nil {
		return fmt.Errorf("publish to %s: no confirm: %w", waitQueue, err)
	}
	// The broker sends a mandatory message's return before its ack, and
	// the library hands it over before it settles the confirm. A channel
	// the broker closed closes this one too: that is no return.
	select {
	case ret, ok := <-returned:
		if ok {
			return fmt.Errorf("publish to %s: unroutable (%d %s): is the wait queue set up?", waitQueue, ret.ReplyCode, ret.ReplyText)
		}
	default:
	}
	if !acked {
		select {
		case amqpErr := <-closed:
			if amqpErr != nil {
				return fmt.Errorf("publish to %s: %w", waitQueue, amqpErr)
			}
		default:
		}
		return fmt.Errorf("publish to %s: the broker refused it (a full wait queue?)", waitQueue)
	}
	return nil
}

func (r *brokerRetry) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conn != nil {
		_ = r.conn.Close()
		r.conn = nil
	}
}
