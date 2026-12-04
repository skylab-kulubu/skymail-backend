// Bu dosya skylab-kulubu/core-backend@8e1db17b internal/events/publish_conn.go ve
// internal/events/publisher.go dosyalarından uyarlanmıştır (bağlantı, onay kanalı ve
// yayıncı aynı; SkyMail'in internal/events kopyası bunları dışa açmadığı için ayrı paket,
// bağlantı adı ve exchange çağıranın; ADR-0071 eki 2026-12-04: aynı kalıp).

// Package amqppub publishes to RabbitMQ the way core's events package does
// (internal/events keeps its own copy unexported): one publishing
// connection of its own, a long-lived confirm channel per publisher, one
// message at a time, mandatory, each waited for until the broker confirms it.
// SkyMail's Exchange commands (the backend's relay) and the Exchange worker's
// results and delayed-retry copies go through it.
package amqppub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skylab-kulubu/skymail-backend/internal/events"
)

const (
	// ConfirmTimeout bounds one message's publish and its confirm, the
	// channel's opening included.
	ConfirmTimeout = 10 * time.Second
	// dialTimeout bounds the TCP connect and the AMQP handshake.
	dialTimeout = 10 * time.Second
	// heartbeat is AMQP's keep-alive.
	heartbeat = 10 * time.Second
	// closeTimeout bounds a close the broker may never answer (a blocked
	// connection).
	closeTimeout = 2 * time.Second
)

// Connection is a publishing connection, named in the management UI. RabbitMQ
// blocks a connection that publishes when a resource alarm goes off, so
// publishing stays off a consumer's connection (the alarms guide: a
// connection either publishes or consumes). It is dialed when a publisher
// first needs it and again after it is lost; while the broker says it is
// blocked (connection.blocked) every publish on it fails at once.
type Connection struct {
	config events.Config
	name   string
	dial   func(events.Config, string) (*amqp.Connection, error)

	mu      sync.Mutex
	conn    *amqp.Connection
	blocked *atomic.Bool
}

// NewConnection publishes with config's broker and user, as name.
func NewConnection(config events.Config, name string) *Connection {
	return &Connection{config: config, name: name, dial: Dial}
}

// Dial connects as name with the user's credentials passed as SASL PLAIN,
// never in a URL, so no error or log line can carry the password.
func Dial(config events.Config, name string) (*amqp.Connection, error) {
	properties := amqp.NewConnectionProperties()
	properties.SetClientConnectionName(name)
	return amqp.DialConfig("amqp://"+net.JoinHostPort(config.Host, strconv.Itoa(config.Port))+"/", amqp.Config{
		SASL:       []amqp.Authentication{&amqp.PlainAuth{Username: config.Username, Password: config.Password}},
		Vhost:      config.Vhost,
		Heartbeat:  heartbeat,
		Properties: properties,
		Dial:       amqp.DefaultDial(dialTimeout),
	})
}

// open is the connection, dialed within ctx when there is none or it was
// lost, with its blocked flag; errBlocked while the broker blocks it.
func (p *Connection) open(ctx context.Context) (*amqp.Connection, *atomic.Bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn == nil || p.conn.IsClosed() {
		p.conn = nil
		conn, err := within(ctx, func() (*amqp.Connection, error) { return p.dial(p.config, p.name) },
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
func (p *Connection) drop(conn *amqp.Connection) {
	p.mu.Lock()
	if p.conn == conn {
		p.conn = nil
	}
	p.mu.Unlock()
	closeSoon(conn)
}

// Close closes the connection, and every channel on it, with a deadline; a
// later publish dials again.
func (p *Connection) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	conn := p.conn
	p.conn = nil
	p.mu.Unlock()
	closeSoon(conn)
}

// State is the connection's state: open, and blocked by the broker (a
// resource alarm).
func (p *Connection) State() (open, blocked bool) {
	if p == nil {
		return false, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	open = p.conn != nil && !p.conn.IsClosed()
	return open, open && p.blocked != nil && p.blocked.Load()
}

// The ways a publish fails (Failure names them); each leaves what was
// published unsent as far as the caller knows.
var (
	// ErrNotConnected: no connection could be opened.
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

// Failure is the metric label of a failed publish.
func Failure(err error) string {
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

// Failures are Failure's labels, in a stable order.
var Failures = []string{"not_connected", "blocked", "nacked", "returned", "timeout", "closed"}

// Publisher publishes on one exchange through its own confirm channel on a
// Connection. Publish is safe to call from several goroutines; the messages
// go one at a time.
type Publisher struct {
	exchange string
	confirm  confirmChannel
}

// NewPublisher publishes on exchange through conn.
func NewPublisher(conn *Connection, exchange string) *Publisher {
	return &Publisher{exchange: exchange, confirm: confirmChannel{conn: conn}}
}

// Publish sends msg mandatory with routing key key and waits for the
// broker's confirm: nil only when the broker acked it and did not return it
// (a message an alternate exchange took counts as routed). Any error leaves
// the message unsent as far as the caller knows (Failure names why); sending
// it again is safe when its consumers drop repeats by its id. Nothing waits
// for longer than ConfirmTimeout, and a blocked connection fails at once.
func (p *Publisher) Publish(ctx context.Context, key string, msg amqp.Publishing) error {
	ctx, cancel := context.WithTimeout(ctx, ConfirmTimeout)
	defer cancel()
	return p.confirm.publish(ctx, p.exchange, key, msg)
}

// Close lets the channel go; the connection is its owner's.
func (p *Publisher) Close() {
	if p != nil {
		p.confirm.close()
	}
}

// confirmChannel is one publisher's long-lived channel in confirm mode on
// the publishing connection: one message at a time, mandatory, each waited
// for until the broker confirms it. Nothing waits on the broker for longer
// than the caller's ctx, which the AMQP calls without a context (opening the
// channel, confirm mode, closing) are held to as well. While the broker
// blocks the connection a publish fails at once; one the broker blocked
// mid-way lets its channel go and keeps the connection. A broker that does
// not answer in time otherwise costs the connection, closed with a deadline.
type confirmChannel struct {
	conn *Connection

	mu       sync.Mutex
	on       *amqp.Connection
	blocked  *atomic.Bool
	ch       *amqp.Channel
	returned chan amqp.Return
	closed   chan *amqp.Error
}

func (c *confirmChannel) publish(ctx context.Context, exchange, key string, msg amqp.Publishing) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ready(ctx); err != nil {
		return err
	}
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
			c.dropChannel()
			return fmt.Errorf("publish to %s: %w", key, errBlocked)
		}
		c.drop()
		return fmt.Errorf("publish to %s: %w: %w", key, ErrConfirmTimeout, err)
	}
	// The broker sends a mandatory message's return before its ack, and
	// the library hands it over before it settles the confirm.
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

func (c *confirmChannel) dropChannel() {
	if ch := c.ch; ch != nil {
		go func() { _ = ch.Close() }()
	}
	c.ch = nil
}

func (c *confirmChannel) drop() {
	if c.on != nil {
		c.conn.drop(c.on)
	}
	c.on, c.ch = nil, nil
}

func (c *confirmChannel) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropChannel()
}

// closeSoon closes conn, giving the broker closeTimeout to answer.
func closeSoon(conn *amqp.Connection) {
	if conn != nil {
		_ = conn.CloseDeadline(time.Now().Add(closeTimeout))
	}
}

// within runs call and waits for it until ctx ends. A result that comes
// after is handed to late (to close it).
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
