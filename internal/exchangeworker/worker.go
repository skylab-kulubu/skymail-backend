package exchangeworker

import (
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skykit-go/obs"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
)

// Publisher sends one message and waits for the broker's confirm
// (events.MessagePublisher).
type Publisher interface {
	Publish(ctx context.Context, key string, msg amqp.Publishing) error
}

// Options are a Worker's settings; zero values take the defaults.
type Options struct {
	// Queue is the queue read; RetryExchange the delayed retries' exchange.
	Queue         string
	RetryExchange string
	// RetryDelays are the in-process retries' waits (events': 1 and 5 s);
	// RetryWaits the wait queues after them (events': 10 s, 1, 10 and 60
	// min). An empty, non-nil RetryWaits sends a delivery to the DLQ once
	// the in-process retries are spent.
	RetryDelays []time.Duration
	RetryWaits  []time.Duration
	// MinBackoff and MaxBackoff bound the wait between two connection
	// attempts.
	MinBackoff, MaxBackoff time.Duration
	Now                    func() time.Time
	Logf                   func(format string, args ...any)
	// LogContext writes the lines of a command's handling with its context
	// (the consumer span: trace_id and span_id on the line); nil is Logf.
	LogContext func(ctx context.Context, format string, args ...any)
	// Dial opens the consumer's connection; tests point it elsewhere.
	Dial func(events.Broker) (*amqp.Connection, error)
}

// Worker reads the commands and applies them.
type Worker struct {
	broker   events.Broker
	claims   Claims
	domain   string
	exchange Exchange
	results  Publisher
	retries  Publisher
	metrics  *Metrics
	opts     Options
}

// NewWorker applies the commands of broker's queue to exchange (the
// mailbox's, on domain), each with the address its record in claims names,
// publishing results and retry copies through results and retries.
func NewWorker(broker events.Broker, claims Claims, domain string, exchange Exchange,
	results, retries Publisher, metrics *Metrics, opts Options) *Worker {
	if opts.Queue == "" {
		opts.Queue = exchangecmd.CommandQueue
	}
	if opts.RetryExchange == "" {
		opts.RetryExchange = exchangecmd.WorkerRetryExchange
	}
	if opts.RetryDelays == nil {
		opts.RetryDelays = events.DefaultRetryDelays
	}
	if opts.RetryWaits == nil {
		opts.RetryWaits = events.DefaultRetryWaits
	}
	if opts.MinBackoff <= 0 {
		opts.MinBackoff = time.Second
	}
	if opts.MaxBackoff < opts.MinBackoff {
		opts.MaxBackoff = max(time.Minute, opts.MinBackoff)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.LogContext == nil {
		logf := opts.Logf
		opts.LogContext = func(_ context.Context, format string, args ...any) { logf(format, args...) }
	}
	if opts.Dial == nil {
		opts.Dial = func(c events.Broker) (*amqp.Connection, error) { return events.Dial(c, "skymail-exchange-worker") }
	}
	return &Worker{broker: broker, claims: claims, domain: domain, exchange: exchange,
		results: results, retries: retries, metrics: metrics, opts: opts}
}

// Run connects, consumes the queue one command at a time (prefetch 1,
// manual acks) and reconnects with a growing wait whenever the connection
// is lost, until ctx ends. The channel closes once it has stopped; a command
// not acked by then goes back to the queue.
func (w *Worker) Run(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		wait := w.opts.MinBackoff
		for ctx.Err() == nil {
			conn, err := w.opts.Dial(w.broker)
			if err != nil {
				w.opts.Logf(`{"event":"exchange_worker_connect_failed","level":"warn","error":%q}`, w.redact(err))
				sleep(ctx, jitter(wait))
				wait = min(wait*2, w.opts.MaxBackoff)
				continue
			}
			w.metrics.setConnected(true)
			w.opts.Logf(`{"event":"exchange_worker_connected","queue":%q}`, w.opts.Queue)
			started, lost := w.consume(ctx, conn)
			w.metrics.setConnected(false)
			w.metrics.setConsuming(false)
			_ = conn.Close()
			if ctx.Err() != nil {
				return
			}
			if started {
				wait = w.opts.MinBackoff
			}
			w.opts.Logf(`{"event":"exchange_worker_connection_lost","level":"warn","error":%q}`, w.redact(lost))
			sleep(ctx, jitter(wait))
			wait = min(wait*2, w.opts.MaxBackoff)
		}
	}()
	return done
}

// consume reads the queue on one channel until it or the connection closes,
// or ctx ends. Each command is handled before the next is taken.
func (w *Worker) consume(ctx context.Context, conn *amqp.Connection) (started bool, err error) {
	ch, err := conn.Channel()
	if err != nil {
		return false, err
	}
	defer func() { _ = ch.Close() }()
	closed := ch.NotifyClose(make(chan *amqp.Error, 1))
	if err := ch.Qos(1, 0, false); err != nil {
		return false, err
	}
	// No declare: the queue is ops' (ADR-0071), and the worker's user may
	// not configure.
	deliveries, err := ch.Consume(w.opts.Queue, "", false, false, false, false, nil)
	if err != nil {
		return false, err
	}
	w.metrics.setConsuming(true)
	w.opts.Logf(`{"event":"exchange_worker_consuming","queue":%q,"prefetch":1}`, w.opts.Queue)
	for {
		select {
		case <-ctx.Done():
			return true, nil
		case amqpErr, ok := <-closed:
			if ok && amqpErr != nil {
				return true, amqpErr
			}
			return true, errors.New("channel closed")
		case d, ok := <-deliveries:
			if !ok {
				return true, errors.New("deliveries ended")
			}
			w.Handle(ctx, d)
		}
	}
}

// Handle decodes, applies and settles one delivery:
//
//   - a delivery that is no command the worker can answer: rejected, to
//     the DLQ;
//   - a command SkyMail does not know (its record answers 404): to the DLQ,
//     no result;
//   - a command no longer live (its expires_at passed, or its record
//     answers 410: taken back, expired, answered): acked, nothing applied,
//     no result (the backend's sweeper marks an expired one);
//   - a command it can name but not apply (malformed, a record that is not
//     the command's, an address it may not set, or Exchange refusing the
//     address for good): a failed result, then ack;
//   - the session or the configuration failing (a certificate, the mailbox
//     not found or outside the write scope, a cmdlet or parameter the role
//     lacks): transient like the rest, so it ends in the DLQ and its alarm,
//     never in a result that would blame the address;
//   - done: an added or removed result, then ack;
//   - a transient failure (SkyMail's API or Exchange): tried again in the
//     process (1 and 5 s), then its copy goes to the next wait queue and the
//     delivery is acked; after the last wait, or when no wait queue takes
//     the copy, to the DLQ.
//
// Nothing is acked before the broker confirms the result (or the copy).
// When ctx ends first the delivery is left unsettled: the closing channel
// returns it to the queue.
//
// The handling is a consumer span ("process skymail.exchange"), a child of
// the command's traceparent (the request that wrote it, carried by the
// backend's relay): the claim check's request and the result continue that
// trace (the observability contract, §2.3).
func (w *Worker) Handle(ctx context.Context, d amqp.Delivery) {
	event, err := events.DecodeCloudEvent(events.Message{
		Body: d.Body, ContentType: d.ContentType, MessageID: d.MessageId, Type: d.Type,
		AppID: d.AppId, Headers: d.Headers, RoutingKey: routingKeyOf(d, w.opts.RetryExchange),
	})
	traced := event
	if err != nil {
		traced = events.Event{ID: d.MessageId, TraceParent: events.TraceParentFromHeaders(d.Headers)}
	}
	traced.Queue, traced.Redelivered = w.opts.Queue, d.Redelivered
	ctx, span := events.StartProcess(ctx, traced, d.RoutingKey)
	defer span.End()
	if err != nil {
		w.deadLetter(ctx, d, "", "", DLQInvalidEnvelope)
		return
	}
	cmd, err := exchangecmd.DecodeCommand(event)
	var refused *exchangecmd.CommandError
	switch {
	case errors.As(err, &refused):
		w.finish(ctx, d, exchangecmd.Failed(refused.Command, refused.Reason, w.opts.Now()), time.Time{})
		return
	case err != nil:
		w.deadLetter(ctx, d, event.ID, event.Type, DLQNotACommand)
		return
	}
	started := w.opts.Now()
	var claim *exchangecmd.Claim
	for attempt := 0; ; attempt++ {
		now := w.opts.Now()
		if cmd.Expired(now) {
			w.stale(ctx, d, cmd, "expired")
			return
		}
		var err error
		if claim == nil {
			var c exchangecmd.Claim
			c, err = w.claims.Claim(ctx, cmd.ID)
			switch {
			case errors.Is(err, ErrClaimGone):
				w.stale(ctx, d, cmd, "gone")
				return
			case errors.Is(err, ErrClaimUnknown):
				w.deadLetter(ctx, d, cmd.ID.String(), cmd.Type(), DLQUnknownCommand)
				return
			case err == nil:
				if err := c.Check(cmd, w.domain); err != nil {
					errors.As(err, &refused)
					w.finish(ctx, d, exchangecmd.Failed(cmd, refused.Reason, w.opts.Now()), started)
					return
				}
				claim = &c
			}
		}
		if claim != nil {
			begin := time.Now()
			var already bool
			already, err = w.exchange.Apply(ctx, cmd.Operation, claim.Address)
			w.metrics.observe(cmd.Operation, time.Since(begin))
			if err == nil {
				w.finish(ctx, d, exchangecmd.Done(cmd, already, w.opts.Now()), started)
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
		class, isPermanent := classOf(err)
		if isPermanent {
			var op *OpError
			errors.As(err, &op)
			w.finish(ctx, d, exchangecmd.Failed(cmd, op.Reason(), w.opts.Now()), started)
			return
		}
		w.metrics.attemptFailed(class)
		if attempt >= len(w.opts.RetryDelays) {
			w.retryLater(ctx, d, cmd, class)
			return
		}
		w.metrics.retried()
		w.opts.LogContext(ctx, `{"event":"exchange_command_retry","level":"warn","id":%q,"type":%q,"version":%d,"attempt":%d,"class":%q}`,
			cmd.ID, cmd.Operation, cmd.Version, attempt+1, class)
		if !sleep(ctx, w.opts.RetryDelays[attempt]) {
			return
		}
	}
}

// stale acks d whose command is no longer live: its expiry passed (why
// "expired"), or SkyMail took it back, let it expire or had it answered
// ("gone", 410). Nothing was applied, no result goes: SkyMail has moved on.
func (w *Worker) stale(ctx context.Context, d amqp.Delivery, cmd exchangecmd.Command, why string) {
	if err := d.Ack(false); err != nil {
		w.opts.LogContext(ctx, `{"event":"exchange_settle_failed","level":"warn","id":%q}`, cmd.ID)
		return
	}
	w.metrics.command(cmd.Operation, OutcomeStale)
	w.opts.LogContext(ctx, `{"event":"exchange_command_stale","id":%q,"type":%q,"version":%d,"why":%q}`, cmd.ID, cmd.Operation, cmd.Version, why)
}

// finish publishes r and acks d once the broker confirmed it. A result the
// broker does not take is a transient failure of the command: its copy goes
// to a wait queue (the change is idempotent; the result comes later).
func (w *Worker) finish(ctx context.Context, d amqp.Delivery, r exchangecmd.Result, started time.Time) {
	// The result is a child of this handling's span, not a sibling of it
	// under the backend's request.
	if traceparent := obs.TraceParent(ctx); traceparent != "" {
		r.TraceParent = traceparent
	}
	key, msg, err := exchangecmd.EncodeResult(r)
	if err != nil {
		// A result this code cannot write is a bug; the DLQ keeps the
		// command for ops.
		w.opts.LogContext(ctx, `{"event":"exchange_result_invalid","level":"error","id":%q,"outcome":%q}`, r.CommandID, r.Outcome)
		w.deadLetter(ctx, d, r.CommandID.String(), "", DLQNotACommand)
		return
	}
	if err := w.results.Publish(ctx, key, msg); err != nil {
		if ctx.Err() != nil {
			return
		}
		w.metrics.publishFailed("result", err)
		w.opts.LogContext(ctx, `{"event":"exchange_result_unpublished","level":"warn","id":%q,"reason":%q}`, r.CommandID, events.PublishFailure(err))
		w.retryLater(ctx, d, exchangecmd.Command{ID: r.CommandID, Operation: operationOfResult(r), Version: r.Version}, "result_unpublished")
		return
	}
	if err := d.Ack(false); err != nil {
		// The result went; the broker delivers the command again and the
		// backend drops the repeat result by its id.
		w.opts.LogContext(ctx, `{"event":"exchange_settle_failed","level":"warn","id":%q}`, r.CommandID)
		return
	}
	op := operationOfResult(r)
	switch {
	case r.Outcome == exchangecmd.OutcomeFailed:
		w.metrics.failed(op, r.Reason)
	case r.Already:
		w.metrics.command(op, OutcomeAlready)
	default:
		w.metrics.command(op, OutcomeDone)
	}
	took := ""
	if !started.IsZero() {
		took = w.opts.Now().Sub(started).Round(time.Millisecond).String()
	}
	if r.Outcome == exchangecmd.OutcomeFailed {
		w.opts.LogContext(ctx, `{"event":"exchange_command_failed","level":"warn","id":%q,"type":%q,"version":%d,"reason":%q,"took":%q}`,
			r.CommandID, op, r.Version, r.Reason, took)
		return
	}
	w.opts.LogContext(ctx, `{"event":"exchange_command_done","id":%q,"type":%q,"version":%d,"outcome":%q,"already":%t,"took":%q}`,
		r.CommandID, op, r.Version, r.Outcome, r.Already, took)
}

// operationOfResult is the operation a result answers.
func operationOfResult(r exchangecmd.Result) exchangecmd.Operation {
	switch r.Outcome {
	case exchangecmd.OutcomeAdded:
		return exchangecmd.OperationAdd
	case exchangecmd.OutcomeRemoved:
		return exchangecmd.OperationRemove
	}
	return r.Operation
}

// retryLater hands d's copy to the next wait queue and acks d once the
// broker confirmed the copy; to the DLQ when the delayed retries are spent
// or no wait queue takes it.
func (w *Worker) retryLater(ctx context.Context, d amqp.Delivery, cmd exchangecmd.Command, class string) {
	retries := retriesOf(d, w.opts.RetryExchange)
	if retries >= len(w.opts.RetryWaits) {
		w.deadLetter(ctx, d, cmd.ID.String(), string(cmd.Operation), DLQRetriesExhausted)
		return
	}
	wait := w.opts.RetryWaits[retries]
	waitQueue := events.WaitQueue(w.opts.Queue, wait)
	if err := w.retries.Publish(ctx, waitQueue, retryCopy(d, retries+1, w.opts.RetryExchange)); err != nil {
		if ctx.Err() != nil {
			return
		}
		w.metrics.publishFailed("retry", err)
		w.deadLetter(ctx, d, cmd.ID.String(), string(cmd.Operation), DLQRetryUnavailable)
		return
	}
	if err := d.Ack(false); err != nil {
		w.opts.LogContext(ctx, `{"event":"exchange_settle_failed","level":"warn","id":%q}`, cmd.ID)
		return
	}
	w.metrics.command(cmd.Operation, OutcomeDelayed)
	w.opts.LogContext(ctx, `{"event":"exchange_command_delayed","level":"warn","id":%q,"type":%q,"version":%d,"class":%q,"delayed_retry":%d,"of":%d,"wait":%q}`,
		cmd.ID, cmd.Operation, cmd.Version, class, retries+1, len(w.opts.RetryWaits), events.WaitName(wait))
}

// deadLetter rejects d without requeue, to the queue's DLQ.
func (w *Worker) deadLetter(ctx context.Context, d amqp.Delivery, id, cloudType, reason string) {
	op := exchangecmd.Operation(strings.TrimPrefix(cloudType, exchangecmd.TypePrefix+"skymail.alias."))
	if err := d.Reject(false); err != nil {
		w.opts.LogContext(ctx, `{"event":"exchange_settle_failed","level":"warn","id":%q}`, id)
		return
	}
	w.metrics.deadLettered(op, reason)
	w.opts.LogContext(ctx, `{"event":"exchange_dead_lettered","level":"warn","id":%q,"type":%q,"reason":%q,"delayed_retries":%d}`,
		id, typeLabel(op), reason, retriesOf(d, w.opts.RetryExchange))
}

// redact keeps the broker's password out of an error's text.
func (w *Worker) redact(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	if w.broker.Password != "" {
		text = strings.ReplaceAll(text, w.broker.Password, "[redacted]")
	}
	return text
}

// jitter is d with up to a fifth more at random.
func jitter(d time.Duration) time.Duration {
	return d + time.Duration(rand.Int64N(int64(d)/5+1))
}
