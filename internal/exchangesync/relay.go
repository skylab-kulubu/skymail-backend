// Relay ve RetryWait skylab-kulubu/core-backend@12baab9f internal/coreevents/relay.go
// dosyasından uyarlanmıştır (giden kutusu aktarıcısı: confirms, mandatory, 1 sn → 5 dk
// üstel bekleme, vazgeçmez; burada satır silinmez, durumu published olur ve adres başına
// yalnız en eski bitmemiş komut yayımlanır).

// Package exchangesync is SkyMail's side of the Exchange worker (hub ticket
// 10, e-skylab ADR 0104) in EXCHANGE_ALIAS_MODE=auto: the relay that
// publishes exchange_commands on skymail.commands, the handler of the
// worker's results (skymail.alias), and the sweeper that expires commands
// with no result and writes the ones an address still needs.
package exchangesync

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
)

// Publisher sends one message and says whether the broker confirmed it
// (events.MessagePublisher on skymail.commands).
type Publisher interface {
	Publish(ctx context.Context, key string, msg amqp.Publishing) error
}

const (
	// DefaultPoll is how often the relay looks at the outbox without being
	// woken.
	DefaultPoll = 2 * time.Second
	// DefaultBatch is how many rows one pass takes.
	DefaultBatch = 20
	// MaxRetryWait is the longest wait before a row is tried again.
	MaxRetryWait = 5 * time.Minute
)

// RetryWait is the wait before a row's next try after its attempts-th
// failure: 1 s doubling, at most MaxRetryWait. A row is never given up
// (its command expires instead; the sweeper writes a new one).
func RetryWait(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	if attempts > 10 {
		return MaxRetryWait
	}
	return min(time.Second<<(attempts-1), MaxRetryWait)
}

// Relay publishes exchange_commands. Every replica runs one: a pass takes
// the due rows with FOR UPDATE SKIP LOCKED, only each address's oldest
// unfinished command (the worker applies an address's commands in order),
// publishes them one at a time (no address in them: the worker reads it
// from the command's record, GET /v1/exchange-commands/{id}), and in the same
// transaction marks each the broker confirmed published and puts the others
// off. A row confirmed whose update is lost is published again: the worker's
// result is the same (its id is the command's), and the backend drops the
// repeat.
type Relay struct {
	db        *pgxpool.Pool
	publisher Publisher
	now       func() time.Time
	logf      func(string, ...any)
	poll      time.Duration
	batch     int
	wake      chan struct{}

	mu        sync.Mutex
	published map[string]int64
	failures  map[string]int64
}

// RelayOptions are a Relay's settings; zero values take the defaults.
type RelayOptions struct {
	Poll  time.Duration
	Batch int
	Now   func() time.Time
	Logf  func(format string, args ...any)
}

// NewRelay publishes db's commands through publisher.
func NewRelay(db *pgxpool.Pool, publisher Publisher, options RelayOptions) *Relay {
	r := &Relay{
		db: db, publisher: publisher, now: options.Now, logf: options.Logf, poll: options.Poll, batch: options.Batch,
		wake: make(chan struct{}, 1), published: map[string]int64{}, failures: map[string]int64{},
	}
	if r.poll <= 0 {
		r.poll = DefaultPoll
	}
	if r.batch <= 0 {
		r.batch = DefaultBatch
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.logf == nil {
		r.logf = func(string, ...any) {}
	}
	for _, op := range []string{string(exchangecmd.OperationAdd), string(exchangecmd.OperationRemove)} {
		r.published[op] = 0
	}
	for _, reason := range events.PublishFailures {
		r.failures[reason] = 0
	}
	return r
}

// Wake asks for a pass now.
func (r *Relay) Wake() {
	if r == nil {
		return
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Run makes passes until ctx ends: when woken, every poll, and at once again
// after a pass that took a full batch. The channel closes when it stops.
func (r *Relay) Run(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(r.poll)
		defer ticker.Stop()
		for ctx.Err() == nil {
			taken, err := r.Pass(ctx)
			if err != nil && ctx.Err() == nil {
				r.logf(`{"event":"exchange_relay_failed","level":"warn","error":%q}`, err.Error())
			}
			if err == nil && taken == r.batch {
				continue
			}
			select {
			case <-ctx.Done():
			case <-ticker.C:
			case <-r.wake:
			}
		}
	}()
	return done
}

// Pass publishes the due rows of one batch and returns how many it took. A
// failure that is the broker's or the connection's puts the row off and
// leaves the rest of the batch for the next pass. A row past its expiry is
// not published (the worker would refuse it): it expires.
func (r *Relay) Pass(ctx context.Context) (int, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	rows, err := tx.Query(ctx, `SELECT id, operation, version, created_at, expires_at, attempts, coalesce(traceparent, '') FROM exchange_commands c
		WHERE state = 'pending' AND next_attempt_at <= $2
			AND NOT EXISTS (SELECT 1 FROM exchange_commands o WHERE o.address = c.address
				AND o.state IN ('pending', 'published') AND o.version < c.version)
		ORDER BY created_at, id
		LIMIT $1
		FOR UPDATE SKIP LOCKED`, r.batch, r.now())
	if err != nil {
		return 0, err
	}
	type row struct {
		id       uuid.UUID
		op       string
		version  int64
		created  time.Time
		expires  time.Time
		attempts int
		trace    string
	}
	var batch []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.id, &x.op, &x.version, &x.created, &x.expires, &x.attempts, &x.trace); err != nil {
			rows.Close()
			return 0, err
		}
		batch = append(batch, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for i, x := range batch {
		now := r.now()
		if !now.Before(x.expires) {
			if _, err := tx.Exec(ctx, `UPDATE exchange_commands SET state = 'expired', finished_at = $2 WHERE id = $1`, x.id, now); err != nil {
				return i, err
			}
			r.logf(`{"event":"exchange_command_expired","level":"warn","id":%q,"type":%q,"version":%d}`, x.id, x.op, x.version)
			continue
		}
		key, msg, err := exchangecmd.EncodeCommand(exchangecmd.Command{
			ID: x.id, Operation: exchangecmd.Operation(x.op), Version: x.version,
			CreatedAt: x.created, ExpiresAt: x.expires,
			// The request's that wrote the row (§2.3 of the observability
			// contract): the chain goes on through the worker.
			TraceParent: x.trace,
		})
		if err != nil {
			return i, fmt.Errorf("exchangesync: command %s: %w", x.id, err)
		}
		err = r.publisher.Publish(ctx, key, msg)
		if err == nil {
			if _, err := tx.Exec(ctx, `UPDATE exchange_commands SET state = 'published', published_at = $2, attempts = attempts + 1, last_error = NULL
				WHERE id = $1`, x.id, r.now()); err != nil {
				return i, err
			}
			r.count(r.published, x.op)
			r.logf(`{"event":"exchange_command_published","id":%q,"type":%q,"version":%d}`, x.id, x.op, x.version)
			continue
		}
		reason := events.PublishFailure(err)
		r.count(r.failures, reason)
		wait := RetryWait(x.attempts + 1)
		if _, dbErr := tx.Exec(ctx, `UPDATE exchange_commands
			SET attempts = attempts + 1, next_attempt_at = $2::timestamptz + make_interval(secs => $3), last_error = $4
			WHERE id = $1`, x.id, r.now(), wait.Seconds(), reason); dbErr != nil {
			return i, dbErr
		}
		r.logf(`{"event":"exchange_command_publish_failed","level":"warn","id":%q,"type":%q,"reason":%q,"attempts":%d,"retry_in":%q}`,
			x.id, x.op, reason, x.attempts+1, wait.String())
		if ctx.Err() != nil || reason == "not_connected" || reason == "blocked" || reason == "closed" || reason == "timeout" {
			break
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("exchangesync: outbox commit: %w", err)
	}
	return len(batch), nil
}

func (r *Relay) count(m map[string]int64, key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m[key]++
}

// Prometheus is the relay's metrics: published commands and failed
// publishes. The backlog and its oldest row's age are the outbox families'
// (Outbox).
func (r *Relay) Prometheus() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	b.WriteString("# TYPE skymail_exchange_commands_published_total counter\n")
	for _, op := range []string{string(exchangecmd.OperationAdd), string(exchangecmd.OperationRemove)} {
		fmt.Fprintf(&b, "skymail_exchange_commands_published_total{type=%q} %d\n", op, r.published[op])
	}
	b.WriteString("# TYPE skymail_exchange_command_publish_failures_total counter\n")
	for _, reason := range events.PublishFailures {
		fmt.Fprintf(&b, "skymail_exchange_command_publish_failures_total{reason=%q} %d\n", reason, r.failures[reason])
	}
	return b.String()
}
