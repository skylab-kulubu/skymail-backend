// Bu dosya skylab-kulubu/core-backend@20a67ed7 internal/events/publish_conn.go dosyasından kopyalanmıştır
// (core'un tüketicisi, gecikmeli yeniden deneme ve tek yayın bağlantısı; ADR-0071 eki 2026-12-04: aynı kalıp).

package events

import (
	"fmt"
	"sync"

	amqp "github.com/rabbitmq/amqp091-go"
)

// PublishConnection is the one publishing connection,
// "skymail-backend-publisher" in the management UI. RabbitMQ blocks a
// connection that publishes when a resource alarm goes off, so publishing
// stays off the consumer's connection, which must keep acking then (the
// alarms guide: a connection either publishes or consumes). Every job that
// publishes shares it, each on a channel of its own (Channel); in SkyMail the
// delayed retries' copies (retry.go) are the only one. It is dialed when a
// job first needs it, and again after it is lost.
type PublishConnection struct {
	config Config
	dial   func(Config) (*amqp.Connection, error)

	mu   sync.Mutex
	conn *amqp.Connection
}

// NewPublishConnection publishes with config's broker and user.
func NewPublishConnection(config Config) *PublishConnection {
	return &PublishConnection{config: config, dial: dialPublishing}
}

// dialPublishing is the publishing connection.
func dialPublishing(config Config) (*amqp.Connection, error) {
	return dialAs(config, "skymail-backend-publisher")
}

// Channel opens a new channel on the connection, dialing it first when there
// is none or it was lost. The caller closes the channel. A channel that
// cannot be opened closes the connection, so the next call dials again.
func (p *PublishConnection) Channel() (*amqp.Channel, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn == nil || p.conn.IsClosed() {
		conn, err := p.dial(p.config)
		if err != nil {
			return nil, fmt.Errorf("publishing connection: %w", err)
		}
		p.conn = conn
	}
	ch, err := p.conn.Channel()
	if err != nil {
		_ = p.conn.Close()
		p.conn = nil
		return nil, fmt.Errorf("publishing channel: %w", err)
	}
	return ch, nil
}

// Close closes the connection and every channel on it; a later Channel
// dials again.
func (p *PublishConnection) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn != nil {
		_ = p.conn.Close()
		p.conn = nil
	}
}
