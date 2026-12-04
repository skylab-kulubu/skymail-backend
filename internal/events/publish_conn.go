// Bu dosya skylab-kulubu/core-backend@fc8f0f8b internal/events/publish_conn.go dosyasından kopyalanmıştır
// (core'un tüketicisi; scripts/events-copy.sh, ADR-0071 eki 2026-12-04: aynı kalıp).

package events

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// PublishConnection is core's one publishing connection,
// "skymail-backend-publisher" in the management UI. RabbitMQ blocks a
// connection that publishes when a resource alarm goes off, so publishing
// stays off the consumer's connection, which must keep acking then (the
// alarms guide: a connection either publishes or consumes). Every job that
// publishes shares it, each on a long-lived confirm channel of its own
// (confirmChannel): the delayed retries' copies (retry.go) and core's own
// events (Publisher). It is dialed when a job first needs it and again
// after it is lost; while the broker says it is blocked
// (connection.blocked) every publish on it fails at once.
type PublishConnection struct {
	config Config
	dial   func(Config) (*amqp.Connection, error)

	mu      sync.Mutex
	conn    *amqp.Connection
	blocked *atomic.Bool
}

// NewPublishConnection publishes with config's broker and user.
func NewPublishConnection(config Config) *PublishConnection {
	return &PublishConnection{config: config, dial: dialPublishing}
}

// dialPublishing is the publishing connection.
func dialPublishing(config Config) (*amqp.Connection, error) {
	return dialAs(config, "skymail-backend-publisher")
}

// open is the connection, dialed within ctx when there is none or it was
// lost, with its blocked flag; errBlocked while the broker blocks it.
func (p *PublishConnection) open(ctx context.Context) (*amqp.Connection, *atomic.Bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn == nil || p.conn.IsClosed() {
		p.conn = nil
		conn, err := within(ctx, func() (*amqp.Connection, error) { return p.dial(p.config) },
			func(late *amqp.Connection) { closeSoon(late) })
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrNotConnected, err)
		}
		blocked := new(atomic.Bool)
		notes := conn.NotifyBlocked(make(chan amqp.Blocking, 1))
		go func() {
			for b := range notes {
				blocked.Store(b.Active)
			}
		}()
		p.conn, p.blocked = conn, blocked
	}
	if p.blocked.Load() {
		return nil, nil, errBlocked
	}
	return p.conn, p.blocked, nil
}

// drop lets conn go, closed with a deadline, when it is still the
// connection: a broker that left a call unanswered.
func (p *PublishConnection) drop(conn *amqp.Connection) {
	p.mu.Lock()
	if p.conn == conn {
		p.conn = nil
	}
	p.mu.Unlock()
	closeSoon(conn)
}

// Close closes the connection, and every channel on it, with a deadline; a
// later publish dials again.
func (p *PublishConnection) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	conn := p.conn
	p.conn = nil
	p.mu.Unlock()
	closeSoon(conn)
}

// Prometheus is the connection's state: open, and blocked by the broker (a
// resource alarm).
func (p *PublishConnection) Prometheus() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	open, blocked := p.conn != nil && !p.conn.IsClosed(), p.blocked != nil && p.blocked.Load()
	p.mu.Unlock()
	return fmt.Sprintf("# TYPE skymail_events_publishing_connected gauge\nskymail_events_publishing_connected %d\n"+
		"# TYPE skymail_events_publishing_blocked gauge\nskymail_events_publishing_blocked %d\n", b2i(open), b2i(blocked && open))
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// The ways a publish fails (PublishFailure names them); each leaves what was
// published unsent as far as the caller knows.
var (
	// ErrNotConnected: no connection could be opened (the broker down or
	// refusing).
	ErrNotConnected = errors.New("the publishing connection could not be opened")
	// errBlocked: refused at once while the broker blocks the connection.
	errBlocked = errors.New("the broker blocks the publishing connection (a resource alarm)")
	// ErrNacked: the broker refused the message (basic.nack: a full queue).
	ErrNacked = errors.New("the broker refused it (a full queue?)")
	// ErrReturned: the message had nowhere to go (basic.return of a
	// mandatory message: no binding and no alternate exchange).
	ErrReturned = errors.New("unroutable")
	// ErrConfirmTimeout: no confirm came within the publish's bound.
	ErrConfirmTimeout = errors.New("no confirm")
	// ErrChannelClosed: the channel closed under the publish (a refused
	// permission, the connection lost).
	ErrChannelClosed = errors.New("the channel closed")
)

// PublishFailure is the metric label of a failed publish.
func PublishFailure(err error) string {
	switch {
	case errors.Is(err, errBlocked):
		return "blocked"
	case errors.Is(err, ErrNotConnected):
		return "not_connected"
	case errors.Is(err, ErrNacked):
		return "nacked"
	case errors.Is(err, ErrReturned):
		return "returned"
	case errors.Is(err, ErrConfirmTimeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return "closed"
}

// PublishFailures are PublishFailure's labels, in a stable order.
var PublishFailures = []string{"not_connected", "blocked", "nacked", "returned", "timeout", "closed"}

// confirmChannel is one job's long-lived channel in confirm mode on the
// publishing connection: one message at a time, mandatory, each waited for
// until the broker confirms it. Nothing waits on the broker for longer than
// the caller's ctx, which the AMQP calls without a context (opening the
// channel, confirm mode, closing) are held to as well. While the broker
// blocks the connection (a memory or disk alarm) a publish fails at once;
// one the broker blocked mid-way lets its channel go and keeps the
// connection, so the next goes as soon as the broker unblocks it. A broker
// that does not answer in time otherwise costs the connection, closed with
// a deadline.
type confirmChannel struct {
	conn *PublishConnection

	mu       sync.Mutex
	on       *amqp.Connection
	blocked  *atomic.Bool
	ch       *amqp.Channel
	returned chan amqp.Return
	closed   chan *amqp.Error
}

// publish sends msg to exchange with key, mandatory, and waits within ctx
// for its confirm: nil once the broker confirmed it was routed (a message the
// exchange's alternate exchange took counts as routed) and stored.
func (c *confirmChannel) publish(ctx context.Context, exchange, key string, msg amqp.Publishing) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ready(ctx); err != nil {
		return err
	}
	// Nothing is left over from an earlier message (each was answered, or
	// its channel let go), but a return must never be read as this one's.
	select {
	case <-c.returned:
	default:
	}
	confirm, err := c.ch.PublishWithDeferredConfirmWithContext(ctx, exchange, key, true, false, msg)
	if err != nil {
		c.dropChannel()
		return fmt.Errorf("publish to %s: %w: %w", key, ErrChannelClosed, err)
	}
	acked, err := confirm.WaitContext(ctx)
	if err != nil {
		if c.blocked.Load() {
			// The broker blocked the connection on this publish: the
			// channel is let go (closing it would wait for the alarm),
			// the connection kept, and the next publish fails at once.
			c.dropChannel()
			return fmt.Errorf("publish to %s: %w", key, errBlocked)
		}
		c.drop()
		return fmt.Errorf("publish to %s: %w: %w", key, ErrConfirmTimeout, err)
	}
	// The broker sends a mandatory message's return before its ack, and
	// the library hands it over before it settles the confirm. A channel
	// the broker closed closes this one too: that is no return.
	select {
	case ret, ok := <-c.returned:
		if ok {
			return fmt.Errorf("publish to %s: %w (%d %s)", key, ErrReturned, ret.ReplyCode, ret.ReplyText)
		}
	default:
	}
	if !acked {
		if c.ch.IsClosed() {
			var amqpErr *amqp.Error
			select {
			case amqpErr = <-c.closed:
			default:
			}
			c.ch = nil
			if amqpErr != nil {
				return fmt.Errorf("publish to %s: %w: %w", key, ErrChannelClosed, amqpErr)
			}
			return fmt.Errorf("publish to %s: %w", key, ErrChannelClosed)
		}
		return fmt.Errorf("publish to %s: %w", key, ErrNacked)
	}
	return nil
}

// ready opens the connection (shared) and the channel when they are not
// there, each within ctx, and fails at once while the broker blocks the
// connection.
func (c *confirmChannel) ready(ctx context.Context) error {
	conn, blocked, err := c.conn.open(ctx)
	if err != nil {
		return err
	}
	if c.on != conn {
		// A new connection: the old channel went with the old one.
		c.on, c.blocked, c.ch = conn, blocked, nil
	}
	if c.ch != nil && !c.ch.IsClosed() {
		return nil
	}
	ch, err := within(ctx, func() (*amqp.Channel, error) {
		ch, err := conn.Channel()
		if err != nil {
			return nil, err
		}
		if err := ch.Confirm(false); err != nil {
			go func() { _ = ch.Close() }()
			return nil, err
		}
		return ch, nil
	}, func(late *amqp.Channel) { go func() { _ = late.Close() }() })
	if err != nil {
		if ctx.Err() != nil {
			c.drop()
			return fmt.Errorf("confirm channel: %w: %w", ErrConfirmTimeout, err)
		}
		return fmt.Errorf("confirm channel: %w: %w", ErrChannelClosed, err)
	}
	c.ch = ch
	c.returned = ch.NotifyReturn(make(chan amqp.Return, 1))
	c.closed = ch.NotifyClose(make(chan *amqp.Error, 1))
	return nil
}

// dropChannel lets the channel go: its close waits in the background (on a
// blocked connection, until the broker unblocks it or the connection
// closes).
func (c *confirmChannel) dropChannel() {
	if ch := c.ch; ch != nil {
		go func() { _ = ch.Close() }()
	}
	c.ch = nil
}

// drop lets the connection go, closed with a deadline: the broker left a
// call unanswered. The other jobs' channels go with it.
func (c *confirmChannel) drop() {
	if c.on != nil {
		c.conn.drop(c.on)
	}
	c.on, c.ch = nil, nil
}

// close lets the channel go; the connection is its owner's.
func (c *confirmChannel) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropChannel()
}

// closeTimeout bounds a close the broker may never answer (a blocked
// connection).
const closeTimeout = 2 * time.Second

// closeSoon closes conn, giving the broker closeTimeout to answer.
func closeSoon(conn *amqp.Connection) {
	if conn != nil {
		_ = conn.CloseDeadline(time.Now().Add(closeTimeout))
	}
}

// within runs call and waits for it until ctx ends. A result that comes
// after is handed to late (to close it); the call itself ends when what it
// waits on is closed.
func within[T any](ctx context.Context, call func() (T, error), late func(T)) (T, error) {
	type result struct {
		v   T
		err error
	}
	got := make(chan result, 1)
	go func() {
		v, err := call()
		got <- result{v, err}
	}()
	select {
	case res := <-got:
		return res.v, res.err
	case <-ctx.Done():
		go func() {
			if res := <-got; res.err == nil && late != nil {
				late(res.v)
			}
		}()
		var zero T
		return zero, ctx.Err()
	}
}
