// Bu dosya skylab-kulubu/core-backend@fc8f0f8b internal/events/retry_test.go dosyasından uyarlanmıştır
// (core'un tüketicisinin testleri; Keycloak'a özgü olanlar çıkarıldı, SkyMail'in göçleri).

package events

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	amqp "github.com/rabbitmq/amqp091-go"
)

func TestWaitNames(t *testing.T) {
	for wait, want := range map[time.Duration]string{
		10 * time.Second:       "10s",
		time.Minute:            "1m",
		10 * time.Minute:       "10m",
		time.Hour:              "1h",
		90 * time.Second:       "90s",
		250 * time.Millisecond: "250ms",
	} {
		if got := WaitName(wait); got != want {
			t.Errorf("WaitName(%s) = %q, want %q", wait, got, want)
		}
	}
	var names []string
	for _, w := range DefaultRetryWaits {
		names = append(names, WaitQueue("core.forms", w))
	}
	if got := strings.Join(names, " "); got != "core.forms.retry.10s core.forms.retry.1m core.forms.retry.10m core.forms.retry.1h" {
		t.Fatalf("wait queues = %s (ops' topology names these)", got)
	}
}

// The count of delayed retries is read only from a delivery the retry
// exchange brought back: a publisher cannot shorten an event's retries, and
// ops' put-back from the DLQ (the default exchange) starts over.
func TestRetriesOf(t *testing.T) {
	for name, tc := range map[string]struct {
		exchange string
		header   any
		want     int
	}{
		"back from a wait queue":             {RetryExchange, int32(2), 2},
		"back from a wait queue, int64":      {RetryExchange, int64(3), 3},
		"back from a wait queue, no header":  {RetryExchange, nil, 0},
		"back from a wait queue, a string":   {RetryExchange, "3", 0},
		"back from a wait queue, negative":   {RetryExchange, int32(-1), 0},
		"from the publisher, with a header":  {"forms.events", int32(4), 0},
		"put back from the DLQ by ops":       {"", int32(4), 0},
		"from the publisher, without header": {"keycloak.events", nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			d := amqp.Delivery{Exchange: tc.exchange, Headers: amqp.Table{}}
			if tc.header != nil {
				d.Headers[RetryCountHeader] = tc.header
			}
			if got := retriesOf(d); got != tc.want {
				t.Fatalf("retriesOf = %d, want %d", got, tc.want)
			}
		})
	}
}

// A copy is the same event (body, message id, type) with the broker's own
// headers left behind, its count, and the key it was first published with,
// which a later copy keeps and a publisher cannot set.
func TestRetryCopy(t *testing.T) {
	first := amqp.Delivery{
		Exchange: "keycloak.events", RoutingKey: "KK.EVENT.CLIENT.e-skylab.SUCCESS.account.REGISTER",
		Headers: amqp.Table{
			"__TypeId__": "x", RetryRoutingKeyHeader: "spoofed",
			"x-death": []any{amqp.Table{"queue": "core.keycloak"}}, "x-delivery-count": int64(2),
			"x-first-death-queue": "core.keycloak", "x-last-death-reason": "rejected",
		},
		ContentType: "application/json", MessageId: "m-1", Type: "t", AppId: "Keycloak",
		UserId: "keycloak_a", Expiration: "60000", DeliveryMode: amqp.Transient,
		Timestamp: time.Unix(1700000000, 0), Body: []byte(`{"a":1}`),
	}
	c := retryCopy(first, 1)
	if string(c.Body) != `{"a":1}` || c.MessageId != "m-1" || c.Type != "t" || c.AppId != "Keycloak" || c.ContentType != "application/json" {
		t.Fatalf("copy = %+v", c)
	}
	if c.DeliveryMode != amqp.Persistent || c.UserId != "" || c.Expiration != "" || !c.Timestamp.Equal(first.Timestamp) {
		t.Fatalf("copy properties = %+v", c)
	}
	if c.Headers[RetryCountHeader] != int32(1) || c.Headers["__TypeId__"] != "x" {
		t.Fatalf("headers = %v", c.Headers)
	}
	if c.Headers[RetryRoutingKeyHeader] != first.RoutingKey {
		t.Fatalf("routing key header = %v", c.Headers[RetryRoutingKeyHeader])
	}
	for _, k := range brokerHeaders {
		if _, ok := c.Headers[k]; ok {
			t.Fatalf("copy keeps %s", k)
		}
	}
	if _, ok := first.Headers["x-death"]; !ok {
		t.Fatal("the delivery's headers were changed")
	}

	// Back from the wait queue by the queue's name: the next copy keeps
	// the first key, and decoding reads it.
	back := amqp.Delivery{Exchange: RetryExchange, RoutingKey: "core.keycloak", Headers: c.Headers}
	if got := routingKeyOf(back); got != first.RoutingKey {
		t.Fatalf("routingKeyOf = %q", got)
	}
	again := retryCopy(back, 2)
	if again.Headers[RetryRoutingKeyHeader] != first.RoutingKey || again.Headers[RetryCountHeader] != int32(2) {
		t.Fatalf("second copy headers = %v", again.Headers)
	}
	// Put back from the DLQ by ops (the default exchange): the same.
	if got := routingKeyOf(amqp.Delivery{Exchange: "", RoutingKey: "core.keycloak", Headers: c.Headers}); got != first.RoutingKey {
		t.Fatalf("routingKeyOf after a put-back = %q", got)
	}
	// From the publisher: its own key, whatever header it sent.
	if got := routingKeyOf(first); got != first.RoutingKey {
		t.Fatalf("routingKeyOf from the publisher = %q", got)
	}
}

// Each delayed retry goes to the next wait queue; the last one spent, the
// delivery goes to the DLQ; a copy no wait queue takes goes to the DLQ
// rather than being lost.
func TestDeliverDelayedRetries(t *testing.T) {
	transient := errors.New("Forms answered 503")
	for name, tc := range map[string]struct {
		exchange  string
		retries   any
		fail      error
		answer    string
		waitQueue string
		count     int32
		metric    string
	}{
		"first failure":                   {exchange: "forms.events", answer: "ack", waitQueue: "core.test.retry.10s", count: 1, metric: `skymail_events_delayed_retries_total{queue="core.test",wait="10s"} 1`},
		"back from the first wait queue":  {exchange: RetryExchange, retries: int32(1), answer: "ack", waitQueue: "core.test.retry.1m", count: 2, metric: `skymail_events_delayed_retries_total{queue="core.test",wait="1m"} 1`},
		"back from the third wait queue":  {exchange: RetryExchange, retries: int32(3), answer: "ack", waitQueue: "core.test.retry.1h", count: 4, metric: `skymail_events_delayed_retries_total{queue="core.test",wait="1h"} 1`},
		"back from the last wait queue":   {exchange: RetryExchange, retries: int32(4), answer: "nack requeue=false", metric: `skymail_events_dlq_total{queue="core.test",reason="retries_exhausted"} 1`},
		"put back from the DLQ by ops":    {exchange: "", retries: int32(4), answer: "ack", waitQueue: "core.test.retry.10s", count: 1, metric: `skymail_events_delayed_retries_total{queue="core.test",wait="10s"} 1`},
		"no wait queue takes the copy":    {exchange: "forms.events", fail: errors.New("unroutable"), answer: "nack requeue=false", metric: `skymail_events_dlq_total{queue="core.test",reason="retry_unavailable"} 1`},
		"a publisher's count is not read": {exchange: "forms.events", retries: int32(4), answer: "ack", waitQueue: "core.test.retry.10s", count: 1, metric: `skymail_events_delayed_retries_total{queue="core.test",wait="10s"} 1`},
	} {
		t.Run(name, func(t *testing.T) {
			c, s, logs := testConsumer(t, &memoryStore{}, func(context.Context, pgx.Tx, Event) error { return transient })
			retry := c.retry.(*fakeRetry)
			retry.err = tc.fail
			d, answers := delivery(event("1"), false)
			d.Exchange, d.MessageId, d.Headers = tc.exchange, "1", amqp.Table{}
			if tc.retries != nil {
				d.Headers[RetryCountHeader] = tc.retries
			}
			c.deliver(context.Background(), s, d)
			if answers.got() != tc.answer {
				t.Fatalf("answer %q, want %q", answers.got(), tc.answer)
			}
			copies := retry.got()
			if tc.waitQueue == "" {
				if len(copies) != 0 {
					t.Fatalf("copies = %+v", copies)
				}
			} else {
				if len(copies) != 1 || copies[0].waitQueue != tc.waitQueue || copies[0].msg.Headers[RetryCountHeader] != tc.count || copies[0].msg.MessageId != "1" {
					t.Fatalf("copies = %+v, want one to %s with count %d", copies, tc.waitQueue, tc.count)
				}
			}
			if text := c.Prometheus(); !strings.Contains(text, tc.metric+"\n") {
				t.Fatalf("metrics lack %s:\n%s", tc.metric, text)
			}
			last := (*logs)[len(*logs)-1]
			switch {
			case tc.answer == "ack" && !strings.Contains(last, `"event":"events_retry_delayed"`):
				t.Fatalf("last line = %s", last)
			case tc.answer != "ack" && !strings.Contains(last, `"event":"events_dead_lettered"`):
				t.Fatalf("last line = %s", last)
			}
		})
	}
}

// Without wait queues (RetryWaits empty) the in-process retries are all
// there is, as before them.
func TestDeliverWithoutWaitQueues(t *testing.T) {
	c := NewConsumer(Config{}, &memoryStore{}, Options{RetryDelays: []time.Duration{time.Millisecond}, RetryWaits: []time.Duration{}})
	retry := &fakeRetry{}
	c.retry = retry
	calls := 0
	if err := c.Subscribe(Subscription{Queue: "core.test", Handle: func(context.Context, pgx.Tx, Event) error { calls++; return errors.New("down") }}); err != nil {
		t.Fatal(err)
	}
	d, answers := delivery(event("1"), false)
	c.deliver(context.Background(), c.subs[0], d)
	if answers.got() != "nack requeue=false" || calls != 2 || len(retry.got()) != 0 {
		t.Fatalf("answer %q after %d calls, %d copies", answers.got(), calls, len(retry.got()))
	}
	if strings.Contains(c.Prometheus(), "skymail_events_delayed_retries_total{") {
		t.Fatal("a wait series without wait queues")
	}
}

// A shutdown while the copy is being published leaves the delivery
// unsettled: it goes back to the queue, and a copy that went is a
// duplicate later.
func TestDeliverStopsDuringTheRetryPublish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c, s, _ := testConsumer(t, &memoryStore{}, func(context.Context, pgx.Tx, Event) error { return errors.New("down") })
	c.retryDelays = nil
	c.retry.(*fakeRetry).block = true
	d, answers := delivery(event("1"), false)
	done := make(chan struct{})
	go func() { c.deliver(ctx, s, d); close(done) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deliver did not stop with its context")
	}
	if answers.got() != "" {
		t.Fatalf("settled with %q", answers.got())
	}
}
