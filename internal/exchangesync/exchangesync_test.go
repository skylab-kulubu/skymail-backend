package exchangesync_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skykit-go/obs"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangesync"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangeworker"
	"github.com/skylab-kulubu/skymail-backend/internal/migrations"
	"github.com/skylab-kulubu/skymail-backend/internal/testpostgres"
)

var t0 = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

const yk = "11111111-1111-4111-8111-111111111111"

// dbClaims are the worker's claims read from the backend's database
// through exchangesync.Claims: GET /v1/exchange-commands/{id} without the
// HTTP (cmd/skymail-backend's tests cover the route).
type dbClaims struct{ claims *exchangesync.Claims }

func (d dbClaims) Claim(ctx context.Context, id uuid.UUID) (exchangecmd.Claim, error) {
	c, _, err := d.claims.Claim(ctx, id)
	switch {
	case errors.Is(err, exchangesync.ErrCommandUnknown):
		return exchangecmd.Claim{}, exchangeworker.ErrClaimUnknown
	case errors.Is(err, exchangesync.ErrCommandGone):
		return exchangecmd.Claim{}, exchangeworker.ErrClaimGone
	case err != nil:
		return exchangecmd.Claim{}, &exchangeworker.OpError{Class: exchangeworker.ClassAPIUnavailable}
	}
	return c, nil
}

func migrated(t *testing.T) *pgxpool.Pool {
	t.Helper()
	db := testpostgres.StartDatabase(t)
	if _, err := migrations.Run(context.Background(), db.URL); err != nil {
		t.Fatal(err)
	}
	return db.Pool
}

func auto(t *testing.T) {
	addresses.SetExchangeMode(addresses.ExchangeAuto)
	t.Cleanup(func() { addresses.SetExchangeMode(addresses.ExchangeManual) })
}

// recorder is a Publisher that keeps what it was given, or fails.
type recorder struct {
	mu   sync.Mutex
	keys []string
	msgs []amqp.Publishing
	fail error
}

func (r *recorder) Publish(_ context.Context, key string, msg amqp.Publishing) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail != nil {
		return r.fail
	}
	r.keys = append(r.keys, key)
	r.msgs = append(r.msgs, msg)
	return nil
}

func states(t *testing.T, db *pgxpool.Pool, address string) string {
	t.Helper()
	rows, err := db.Query(context.Background(), `SELECT operation || ' ' || version || ' ' || state FROM exchange_commands
		WHERE address = $1 ORDER BY version`, address)
	if err != nil {
		t.Fatal(err)
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(list, ", ")
}

func TestRelay(t *testing.T) {
	db := migrated(t)
	store := addresses.NewStore(db)
	ctx := context.Background()
	auto(t)
	// The relay's clock is the wall clock's: a cancel writes its remove at
	// time.Now.
	base := time.Now().UTC().Truncate(time.Microsecond)
	now := base
	clock := func() time.Time { return now }

	t.Run("published without the address; its record readable while live; an address's commands in order", func(t *testing.T) {
		const addr = "relay.order@yildizskylab.com"
		if _, err := store.AssignMember(ctx, yk, addr, uuid.NewString(), member, now); err != nil {
			t.Fatal(err)
		}
		// Tried with no confirm, then taken back: the remove waits behind
		// the add.
		if _, err := db.Exec(ctx, `UPDATE exchange_commands SET attempts = 1 WHERE address = $1`, addr); err != nil {
			t.Fatal(err)
		}
		if err := store.Cancel(ctx, yk, addr); err != nil {
			t.Fatal(err)
		}
		// The remove is due from the cancel's wall-clock time.
		now = time.Now().UTC().Add(time.Second)
		pub := &recorder{}
		relay := exchangesync.NewRelay(db, pub, exchangesync.RelayOptions{Now: clock})
		if _, err := relay.Pass(ctx); err != nil {
			t.Fatal(err)
		}
		if got := states(t, db, addr); got != "add 1 published, remove 2 pending" || len(pub.msgs) != 1 || pub.keys[0] != exchangecmd.KeyAdd {
			t.Fatalf("%s, %v", got, pub.keys)
		}
		msg := pub.msgs[0]
		if bytes.Contains(msg.Body, []byte("@")) || msg.ContentType != "application/json" || msg.AppId != "skymail" {
			t.Fatalf("%+v", msg)
		}
		for name, v := range msg.Headers {
			if s, _ := v.(string); strings.Contains(s, "@") {
				t.Fatalf("header %s names an address", name)
			}
		}
		e, err := events.DecodeCloudEvent(events.Message{Body: msg.Body, ContentType: msg.ContentType, Headers: msg.Headers})
		if err != nil {
			t.Fatal(err)
		}
		c, err := exchangecmd.DecodeCommand(e)
		if err != nil || c.Version != 1 || !c.ExpiresAt.Equal(base.Add(3*time.Hour)) {
			t.Fatalf("%+v %v", c, err)
		}
		// The claim check: the record names the address while the command
		// is live, and its expiry.
		claims := exchangesync.NewClaims(db, func() time.Time { return base.Add(time.Minute) })
		claim, expires, err := claims.Claim(ctx, c.ID)
		if err != nil || claim != (exchangecmd.Claim{ID: c.ID, Operation: exchangecmd.OperationAdd, Address: addr, Version: 1}) ||
			!expires.Equal(c.ExpiresAt) || claim.Check(c, "yildizskylab.com") != nil {
			t.Fatalf("%v %v %v", claim, expires, err)
		}
		// The waiting remove is live too; past the expiry, not.
		var removeID uuid.UUID
		if err := db.QueryRow(ctx, `SELECT id FROM exchange_commands WHERE address = $1 AND version = 2`, addr).Scan(&removeID); err != nil {
			t.Fatal(err)
		}
		if _, _, err := claims.Claim(ctx, removeID); err != nil {
			t.Fatal(err)
		}
		late := exchangesync.NewClaims(db, func() time.Time { return base.Add(3 * time.Hour) })
		if _, _, err := late.Claim(ctx, c.ID); !errors.Is(err, exchangesync.ErrCommandGone) {
			t.Fatal(err)
		}
		if _, _, err := claims.Claim(ctx, uuid.New()); !errors.Is(err, exchangesync.ErrCommandUnknown) {
			t.Fatal(err)
		}
		// Nothing while the add is on its way; the remove once it ended.
		if _, err := relay.Pass(ctx); err != nil || len(pub.msgs) != 1 {
			t.Fatalf("%v %d", err, len(pub.msgs))
		}
		if _, err := db.Exec(ctx, `UPDATE exchange_commands SET state = 'succeeded', finished_at = now() WHERE address = $1 AND version = 1`, addr); err != nil {
			t.Fatal(err)
		}
		// Answered: not live any more.
		if _, _, err := claims.Claim(ctx, c.ID); !errors.Is(err, exchangesync.ErrCommandGone) {
			t.Fatal(err)
		}
		if _, err := relay.Pass(ctx); err != nil || len(pub.msgs) != 2 || pub.keys[1] != exchangecmd.KeyRemove {
			t.Fatalf("%v %v", err, pub.keys)
		}
	})

	t.Run("the broker refuses: tried again later, never given up; past its expiry, expired", func(t *testing.T) {
		now = base
		const addr = "relay.retry@yildizskylab.com"
		if _, err := store.AssignMember(ctx, yk, addr, uuid.NewString(), member, now); err != nil {
			t.Fatal(err)
		}
		pub := &recorder{fail: fmt.Errorf("publish: %w", events.ErrReturned)}
		relay := exchangesync.NewRelay(db, pub, exchangesync.RelayOptions{Now: clock})
		if _, err := relay.Pass(ctx); err != nil {
			t.Fatal(err)
		}
		var attempts int
		var next time.Time
		var lastError string
		if err := db.QueryRow(ctx, `SELECT attempts, next_attempt_at, last_error FROM exchange_commands WHERE address = $1`, addr).
			Scan(&attempts, &next, &lastError); err != nil || attempts != 1 || !next.Equal(now.Add(time.Second)) || lastError != "returned" {
			t.Fatalf("%d %v %q %v", attempts, next, lastError, err)
		}
		if !strings.Contains(relay.Prometheus(), `skymail_exchange_command_publish_failures_total{reason="returned"} 1`) {
			t.Fatal(relay.Prometheus())
		}
		now = base.Add(3 * time.Hour)
		defer func() { now = base }()
		pub.fail = nil
		if _, err := relay.Pass(ctx); err != nil || len(pub.msgs) != 0 || states(t, db, addr) != "add 1 expired" {
			t.Fatalf("%v %d %s", err, len(pub.msgs), states(t, db, addr))
		}
	})

	t.Run("the command carries the trace of the request that wrote it", func(t *testing.T) {
		now = base
		const addr = "relay.trace@yildizskylab.com"
		parent := "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
		if _, err := store.AssignMember(obs.ContextWithTraceParent(ctx, parent), yk, addr, uuid.NewString(), member, now); err != nil {
			t.Fatal(err)
		}
		// Written outside a request (the sweeper's): no trace.
		const other = "relay.notrace@yildizskylab.com"
		if _, err := store.AssignMember(ctx, yk, other, uuid.NewString(), member, now); err != nil {
			t.Fatal(err)
		}
		pub := &recorder{}
		relay := exchangesync.NewRelay(db, pub, exchangesync.RelayOptions{Now: clock})
		if _, err := relay.Pass(ctx); err != nil {
			t.Fatal(err)
		}
		traces := map[string]string{}
		for _, msg := range pub.msgs {
			e, err := events.DecodeCloudEvent(events.Message{Body: msg.Body, ContentType: msg.ContentType, Headers: msg.Headers})
			if err != nil {
				t.Fatal(err)
			}
			var address string
			if err := db.QueryRow(ctx, `SELECT address FROM exchange_commands WHERE id = $1`, e.ID).Scan(&address); err != nil {
				t.Fatal(err)
			}
			traces[address] = e.TraceParent
		}
		if traces[addr] != parent || traces[other] != "" {
			t.Fatalf("traces %v", traces)
		}
	})

	t.Run("the backlog on the outbox families", func(t *testing.T) {
		const addr = "relay.backlog@yildizskylab.com"
		if _, err := store.AssignMember(ctx, yk, addr, uuid.NewString(), member, t0); err != nil {
			t.Fatal(err)
		}
		p, err := exchangesync.OutboxSource(db).Pending(ctx, t0.Add(time.Hour))
		if err != nil || p.Count["add"] < 1 || p.Oldest["add"] < time.Hour {
			t.Fatalf("%+v %v", p, err)
		}
	})
}

func TestConfigFromEnv(t *testing.T) {
	env := map[string]string{}
	getenv := func(name string) string { return env[name] }
	if c, err := exchangesync.ConfigFromEnv(getenv, false); err != nil || c.Mode != addresses.ExchangeManual {
		t.Fatalf("%+v %v", c, err)
	}
	env[exchangesync.ModeEnv] = "auto"
	if _, err := exchangesync.ConfigFromEnv(getenv, false); err == nil || !strings.Contains(err.Error(), "EVENTS_ENABLED") {
		t.Fatalf("%v", err)
	}
	// No key: the worker reads the address from the command's record.
	c, err := exchangesync.ConfigFromEnv(getenv, true)
	if err != nil || c.Mode != addresses.ExchangeAuto || c.String() != "auto" {
		t.Fatalf("%+v %v", c, err)
	}
	env[exchangesync.ModeEnv] = "sometimes"
	if _, err := exchangesync.ConfigFromEnv(getenv, true); err == nil {
		t.Fatal("an unknown mode")
	}
}

// consume runs the handler on e as the events consumer does: in the
// transaction that records it.
func consume(t *testing.T, db *pgxpool.Pool, h *exchangesync.Handler, e events.Event) (bool, error) {
	t.Helper()
	return events.NewPostgres(db).Consume(context.Background(), exchangecmd.ResultQueue, e.Source, e.ID, func(tx pgx.Tx) error {
		return h.Handle(context.Background(), tx, e)
	})
}

var member = addresses.Membership{Found: true, Member: true, Enabled: true}

func eligible(context.Context, string) (addresses.Membership, error) { return member, nil }

// asyncAPIExample is one example of a message of an operation.
type asyncAPIExample struct {
	Message string
	Name    string
	Headers map[string]any
	Payload json.RawMessage
}

// examplesOf reads the examples of every message of file's operation.
func examplesOf(t *testing.T, file, operation string) []asyncAPIExample {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Operations map[string]struct {
			Messages []struct {
				Ref string `json:"$ref"`
			} `json:"messages"`
		} `json:"operations"`
		Channels map[string]struct {
			Messages map[string]struct {
				Ref string `json:"$ref"`
			} `json:"messages"`
		} `json:"channels"`
		Components struct {
			Messages map[string]struct {
				Examples []struct {
					Name    string          `json:"name"`
					Headers map[string]any  `json:"headers"`
					Payload json.RawMessage `json:"payload"`
				} `json:"examples"`
			} `json:"messages"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	op, ok := doc.Operations[operation]
	if !ok {
		t.Fatalf("%s has no operation %s", file, operation)
	}
	var out []asyncAPIExample
	for _, m := range op.Messages {
		parts := strings.Split(strings.TrimPrefix(m.Ref, "#/channels/"), "/messages/")
		name := strings.TrimPrefix(doc.Channels[parts[0]].Messages[parts[1]].Ref, "#/components/messages/")
		for _, ex := range doc.Components.Messages[name].Examples {
			out = append(out, asyncAPIExample{Message: name, Name: ex.Name, Headers: ex.Headers, Payload: ex.Payload})
		}
	}
	return out
}

func eventOf(t *testing.T, ex asyncAPIExample) events.Event {
	t.Helper()
	headers := amqp.Table{}
	for k, v := range ex.Headers {
		headers[k] = v
	}
	e, err := events.DecodeCloudEvent(events.Message{Body: ex.Payload, ContentType: "application/json", Headers: headers})
	if err != nil {
		t.Fatalf("%s: %v", ex.Name, err)
	}
	return e
}

// The consumer-driven side: every result the worker's own document sends
// (exchange-worker/asyncapi.json) goes through the backend's decoder and
// handler, as the commands they answer stand in exchange_commands; and the
// backend's document receives the same.
func TestWorkerResultsAreReadByTheBackend(t *testing.T) {
	db := migrated(t)
	ctx := context.Background()
	// The examples' commands: add version 3 (…a1), remove version 4 (…a2).
	for _, c := range []struct {
		id, op  string
		version int64
	}{{"0193a1b2-0000-7000-8000-0000000000a1", "add", 3}, {"0193a1b2-0000-7000-8000-0000000000a2", "remove", 4}} {
		if _, err := db.Exec(ctx, `INSERT INTO exchange_commands (id, address, operation, version, state, created_at, expires_at, next_attempt_at, published_at)
			VALUES ($1, $2, $3, $4, 'published', $5, $6, $5, $5)`, c.id, "ad.soyad."+c.op+"@yildizskylab.com", c.op, c.version, t0, t0.Add(3*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	h := exchangesync.NewHandler(eligible, func() time.Time { return t0 }, nil)
	for _, file := range []string{"../../exchange-worker/asyncapi.json", "../../asyncapi.json"} {
		operation := "sendAliasResults"
		if file == "../../asyncapi.json" {
			operation = "receiveAliasResults"
		}
		examples := examplesOf(t, file, operation)
		if len(examples) != 3 {
			t.Fatalf("%s: %d examples", file, len(examples))
		}
		for _, ex := range examples {
			e := eventOf(t, ex)
			if _, err := consume(t, db, h, e); err != nil {
				t.Fatalf("%s %s: %v", file, ex.Name, err)
			}
		}
	}
	if got := states(t, db, "ad.soyad.add@yildizskylab.com"); got != "add 3 succeeded" && got != "add 3 failed" {
		t.Fatalf("%s", got)
	}
	if !strings.Contains(h.Prometheus(), `skymail_exchange_results_total{result="removed",outcome="recorded"} 1`) {
		t.Fatal(h.Prometheus())
	}
}

// The commands the backend's document sends are what the relay's encoder
// makes of the same command (exchangecmd): no address in them.
func TestAsyncAPICommandsAreWhatTheBackendSends(t *testing.T) {
	examples := examplesOf(t, "../../asyncapi.json", "sendAliasCommands")
	if len(examples) != 2 {
		t.Fatalf("%d examples", len(examples))
	}
	for _, ex := range examples {
		if bytes.Contains(ex.Payload, []byte("@")) {
			t.Fatalf("%s: an address in the example", ex.Name)
		}
		e := eventOf(t, ex)
		c, err := exchangecmd.DecodeCommand(e)
		if err != nil {
			t.Fatal(err)
		}
		_, msg, err := exchangecmd.EncodeCommand(c)
		if err != nil {
			t.Fatal(err)
		}
		var body, payload any
		_ = json.Unmarshal(msg.Body, &body)
		_ = json.Unmarshal(ex.Payload, &payload)
		headers := map[string]any{}
		for k, v := range msg.Headers {
			headers[k] = v
		}
		if !reflect.DeepEqual(body, payload) || !reflect.DeepEqual(headers, ex.Headers) {
			t.Fatalf("%s: the code makes %v %s, the document says %v %s", ex.Name, headers, msg.Body, ex.Headers, ex.Payload)
		}
	}
}

func TestHandleRefuses(t *testing.T) {
	db := migrated(t)
	h := exchangesync.NewHandler(eligible, nil, nil)
	_, msg, _ := exchangecmd.EncodeResult(exchangecmd.Done(exchangecmd.Command{ID: uuid.New(), Operation: exchangecmd.OperationAdd, Version: 1}, false, t0))
	e, err := events.DecodeCloudEvent(events.Message{Body: msg.Body, ContentType: msg.ContentType, Headers: msg.Headers})
	if err != nil {
		t.Fatal(err)
	}
	// A command SkyMail does not have: acked, not recorded.
	if _, err := consume(t, db, h, e); !errors.Is(err, events.ErrUnrelated) {
		t.Fatalf("%v", err)
	}
	// Not the worker's: the DLQ.
	e.Source = exchangecmd.CommandSource
	if _, err := consume(t, db, h, e); !events.IsPermanent(err) {
		t.Fatalf("%v", err)
	}
}
