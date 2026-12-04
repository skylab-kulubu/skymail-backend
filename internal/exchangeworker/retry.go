// retriesOf, routingKeyOf ve retryCopy skylab-kulubu/core-backend@8e1db17b
// internal/events/retry.go'daki aynı adlı işlevlerden uyarlanmıştır (SkyMail'in kopyası
// internal/events'te; işçinin yeniden deneme exchange'i ayrı olduğu için burada,
// başlıklar ve sayım kuralı aynı: events.RetryCountHeader, events.RetryRoutingKeyHeader).

package exchangeworker

import (
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skylab-kulubu/skymail-backend/internal/events"
)

// Delayed retries, the events consumer's rule with the worker's own
// exchange (exchangecmd.WorkerRetryExchange): a transient failure the
// in-process retries did not get past is published as a copy to the wait
// queue skymail.exchange.retry.<wait> (its TTL is the wait, its dead-letter
// exchange the retry exchange, by skymail.exchange), confirmed by the broker,
// and only then is the delivery acked.

// retriesOf is how many delayed retries d has had. Only a delivery that came
// back through the retry exchange counts them; any other way in (the
// backend, ops' put-back from the DLQ) is a fresh start.
func retriesOf(d amqp.Delivery, retryExchange string) int {
	if d.Exchange != retryExchange {
		return 0
	}
	n, ok := headerInt(d.Headers[events.RetryCountHeader])
	if !ok || n < 0 {
		return 0
	}
	return n
}

// routingKeyOf is the key the command was first published with: a copy that
// came back from a wait queue, or was put back from the DLQ by ops (the
// default exchange), carries it in its header; any other delivery has its
// own.
func routingKeyOf(d amqp.Delivery, retryExchange string) string {
	if d.Exchange == retryExchange || d.Exchange == "" {
		if key, ok := d.Headers[events.RetryRoutingKeyHeader].(string); ok && key != "" {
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
// redelivered message; a copy leaves them behind.
var brokerHeaders = []string{
	"x-death", "x-delivery-count",
	"x-first-death-exchange", "x-first-death-queue", "x-first-death-reason",
	"x-last-death-exchange", "x-last-death-queue", "x-last-death-reason",
}

// retryCopy is d as it goes to a wait queue: the same body, message id,
// type, content type and CloudEvents headers (the same command), persistent,
// with its count of delayed retries and the routing key it was first
// published with.
func retryCopy(d amqp.Delivery, retries int, retryExchange string) amqp.Publishing {
	headers := amqp.Table{}
	for k, v := range d.Headers {
		headers[k] = v
	}
	for _, k := range brokerHeaders {
		delete(headers, k)
	}
	if _, ok := headers[events.RetryRoutingKeyHeader].(string); !ok || (d.Exchange != retryExchange && d.Exchange != "") {
		headers[events.RetryRoutingKeyHeader] = d.RoutingKey
	}
	headers[events.RetryCountHeader] = int32(retries)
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
