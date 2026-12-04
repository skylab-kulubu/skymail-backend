package exchangecmd_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/events"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
)

const domain = "yildizskylab.com"

func command(op exchangecmd.Operation) exchangecmd.Command {
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	return exchangecmd.Command{
		ID: uuid.MustParse("0193a1b2-0000-7000-8000-0000000000a1"), Operation: op, Version: 3,
		CreatedAt: at, ExpiresAt: at.Add(exchangecmd.CommandLifetime),
	}
}

// decode is what the worker does with a publishing: the broker's delivery
// through the events decoder, then DecodeCommand.
func decode(t *testing.T, msg amqp.Publishing) (exchangecmd.Command, error) {
	t.Helper()
	e, err := events.DecodeCloudEvent(events.Message{Body: msg.Body, ContentType: msg.ContentType, Headers: msg.Headers})
	if err != nil {
		t.Fatalf("events decoder: %v", err)
	}
	return exchangecmd.DecodeCommand(e)
}

func TestCommandRoundTrip(t *testing.T) {
	for _, op := range []exchangecmd.Operation{exchangecmd.OperationAdd, exchangecmd.OperationRemove} {
		c := command(op)
		c.TraceParent = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
		routingKey, msg, err := exchangecmd.EncodeCommand(c)
		if err != nil {
			t.Fatal(err)
		}
		if routingKey != "skymail.alias."+string(op) || msg.MessageId != c.ID.String() || msg.Type != c.Type() ||
			msg.AppId != "skymail" || msg.ContentType != "application/json" || msg.DeliveryMode != amqp.Persistent {
			t.Fatalf("%s: properties %+v", op, msg)
		}
		// The claim check: the data is the version and the expiry, nothing
		// of the address.
		var data map[string]any
		if err := json.Unmarshal(msg.Body, &data); err != nil || len(data) != 2 ||
			data["version"] != float64(3) || data["expires_at"] != "2026-12-04T15:00:00Z" || bytes.Contains(msg.Body, []byte("@")) {
			t.Fatalf("%s: data %s", op, msg.Body)
		}
		for name, v := range msg.Headers {
			if s, _ := v.(string); len(s) >= 256 || strings.Contains(s, "@") {
				t.Fatalf("%s: header %s = %q", op, name, s)
			}
		}
		got, err := decode(t, msg)
		if err != nil {
			t.Fatal(err)
		}
		if got != c {
			t.Fatalf("%s: decoded %+v, sent %+v", op, got, c)
		}
	}
}

func TestDecodeCommandRefuses(t *testing.T) {
	_, msg, _ := exchangecmd.EncodeCommand(command(exchangecmd.OperationAdd))

	// Not a command the worker can answer: to the DLQ.
	for name, change := range map[string]func(*amqp.Publishing){
		"source": func(m *amqp.Publishing) { m.Headers["cloudEvents_source"] = "https://api.yildizskylab.com" },
		"type":   func(m *amqp.Publishing) { m.Headers["cloudEvents_type"] = exchangecmd.TypeAdded },
		"id":     func(m *amqp.Publishing) { m.Headers["cloudEvents_id"] = "7" },
		"dataschema": func(m *amqp.Publishing) {
			m.Headers["cloudEvents_dataschema"] = "tag:yildizskylab.com,2026:schema:skymail.alias.add:2"
		},
		"version": func(m *amqp.Publishing) {
			m.Body = []byte(`{"version":0,"expires_at":"2026-12-04T15:00:00Z"}`)
		},
		"data": func(m *amqp.Publishing) { m.Body = []byte(`[1]`) },
	} {
		m := clone(msg)
		change(&m)
		if _, err := decode(t, m); !errors.Is(err, exchangecmd.ErrNotACommand) {
			t.Fatalf("%s: %v", name, err)
		}
	}

	// A command it can name: a failed result.
	noExpiry := clone(msg)
	noExpiry.Body = bytes.Replace(noExpiry.Body, []byte(`"expires_at"`), []byte(`"expiry"`), 1)
	_, err := decode(t, noExpiry)
	assertReason(t, err, exchangecmd.ReasonRejected)

	// A field it does not know is left alone (tolerant reader): an address
	// a later version might add is not read.
	extra := clone(msg)
	extra.Body = []byte(`{"version":3,"expires_at":"2026-12-04T15:00:00Z","alias":"x@yildizskylab.com"}`)
	if got, err := decode(t, extra); err != nil || got != command(exchangecmd.OperationAdd) {
		t.Fatalf("%+v %v", got, err)
	}
}

// The claim check's record: the command's own id, operation and version,
// and an alias the worker may set.
func TestClaimCheck(t *testing.T) {
	c := command(exchangecmd.OperationAdd)
	claim := exchangecmd.Claim{ID: c.ID, Operation: c.Operation, Address: "kagan.kivanc@yildizskylab.com", Version: c.Version}
	if err := claim.Check(c, domain); err != nil {
		t.Fatal(err)
	}
	for _, change := range map[string]func(*exchangecmd.Claim){
		"another command":   func(r *exchangecmd.Claim) { r.ID = uuid.New() },
		"another operation": func(r *exchangecmd.Claim) { r.Operation = exchangecmd.OperationRemove },
		"another version":   func(r *exchangecmd.Claim) { r.Version = 4 },
	} {
		r := claim
		change(&r)
		assertReason(t, r.Check(c, domain), exchangecmd.ReasonRejected)
	}
	for _, address := range []string{
		"postmaster@yildizskylab.com", "Kagan@yildizskylab.com", "kagan@example.com", "",
		"kagan..kivanc@yildizskylab.com", "info@yildizskylab.com", strings.Repeat("a", 65) + "@yildizskylab.com",
	} {
		r := claim
		r.Address = address
		assertReason(t, r.Check(c, domain), exchangecmd.ReasonInvalidAlias)
	}
	for _, s := range []string{claim.String(), claim.GoString(), fmt.Sprintf("%v %+v %#v", claim, claim, claim)} {
		if strings.Contains(s, "@") || strings.Contains(s, "kagan") {
			t.Fatalf("a claim prints its address: %s", s)
		}
	}
	if exchangecmd.ClaimPath(c.ID) != "/v1/exchange-commands/0193a1b2-0000-7000-8000-0000000000a1" {
		t.Fatal(exchangecmd.ClaimPath(c.ID))
	}
}

func TestExpired(t *testing.T) {
	c := command(exchangecmd.OperationRemove)
	if c.Expired(c.ExpiresAt.Add(-time.Second)) || !c.Expired(c.ExpiresAt) {
		t.Fatal("expired at expires_at, not before")
	}
}

func TestResultRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 4, 12, 0, 5, 0, time.UTC)
	for _, r := range []exchangecmd.Result{
		exchangecmd.Done(command(exchangecmd.OperationAdd), false, at),
		exchangecmd.Done(command(exchangecmd.OperationRemove), true, at),
		exchangecmd.Failed(command(exchangecmd.OperationAdd), exchangecmd.ReasonAddressInUse, at),
	} {
		routingKey, msg, err := exchangecmd.EncodeResult(r)
		if err != nil {
			t.Fatal(err)
		}
		if routingKey != "skymail.alias."+r.Outcome || msg.AppId != "skymail-exchange-worker" || msg.MessageId != r.ID().String() {
			t.Fatalf("%s: %s %+v", r.Outcome, routingKey, msg)
		}
		e, err := events.DecodeCloudEvent(events.Message{Body: msg.Body, ContentType: msg.ContentType, Headers: msg.Headers})
		if err != nil {
			t.Fatal(err)
		}
		got, err := exchangecmd.DecodeResult(e)
		if err != nil || got != r {
			t.Fatalf("decoded %+v %v, sent %+v", got, err, r)
		}
	}
	if _, _, err := exchangecmd.EncodeResult(exchangecmd.Failed(command(exchangecmd.OperationAdd), "because", at)); err == nil {
		t.Fatal("an unknown reason was sent")
	}
}

// The same command gives the same result id however often it is handled,
// whatever the outcome: the backend keeps the first.
func TestResultIDIsTheCommands(t *testing.T) {
	c := command(exchangecmd.OperationAdd)
	a := exchangecmd.Done(c, false, time.Now())
	b := exchangecmd.Failed(c, exchangecmd.ReasonInvalidAlias, time.Now().Add(time.Hour))
	if a.ID() != b.ID() || a.ID() == c.ID || a.ID().Version() != 5 {
		t.Fatalf("%s %s", a.ID(), b.ID())
	}
	if exchangecmd.ResultNamespace.String() != "ae25264f-78ee-5112-8e2a-792d7b245dfb" {
		t.Fatalf("namespace %s", exchangecmd.ResultNamespace)
	}
	other := c
	other.ID = uuid.New()
	if exchangecmd.Done(other, false, time.Now()).ID() == a.ID() {
		t.Fatal("two commands, one result id")
	}
}

func TestDecodeResultRefuses(t *testing.T) {
	at := time.Now()
	_, msg, _ := exchangecmd.EncodeResult(exchangecmd.Done(command(exchangecmd.OperationAdd), false, at))
	for name, change := range map[string]func(*amqp.Publishing){
		"source": func(m *amqp.Publishing) { m.Headers["cloudEvents_source"] = exchangecmd.CommandSource },
		"type":   func(m *amqp.Publishing) { m.Headers["cloudEvents_type"] = exchangecmd.TypeAdd },
		"schema": func(m *amqp.Publishing) { m.Headers["cloudEvents_dataschema"] = "x:2" },
		"already": func(m *amqp.Publishing) {
			m.Body = []byte(`{"command_id":"0193a1b2-0000-7000-8000-0000000000a1","version":3}`)
		},
		"version": func(m *amqp.Publishing) {
			m.Body = []byte(`{"command_id":"0193a1b2-0000-7000-8000-0000000000a1","already":true}`)
		},
	} {
		m := clone(msg)
		change(&m)
		e, err := events.DecodeCloudEvent(events.Message{Body: m.Body, ContentType: m.ContentType, Headers: m.Headers})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := exchangecmd.DecodeResult(e); !errors.Is(err, exchangecmd.ErrNotAResult) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// The worker refuses the names SkyMail never gives a person.
func TestReservedIsAddressesReserved(t *testing.T) {
	for _, local := range addresses.Reserved {
		if exchangecmd.ValidAlias(local+"@"+domain, domain) {
			t.Fatalf("%s is reserved in addresses, not in exchangecmd", local)
		}
	}
	// And nothing else: every other suggestion form passes.
	for _, local := range []string{"kagan", "kagan.kivanc", "a-b.c1", "infos", "yk2"} {
		if !exchangecmd.ValidAlias(local+"@"+domain, domain) || slices.Contains(addresses.Reserved, local) {
			t.Fatalf("%s", local)
		}
	}
}

func clone(m amqp.Publishing) amqp.Publishing {
	headers := amqp.Table{}
	for k, v := range m.Headers {
		headers[k] = v
	}
	m.Headers = headers
	m.Body = append([]byte(nil), m.Body...)
	return m
}

func assertReason(t *testing.T, err error, reason string) {
	t.Helper()
	var ce *exchangecmd.CommandError
	if !errors.As(err, &ce) || ce.Reason != reason {
		t.Fatalf("want %s, got %v", reason, err)
	}
	if ce.Command.ID == uuid.Nil || ce.Command.Version != 3 {
		t.Fatalf("the failed command is not named: %+v", ce.Command)
	}
	if strings.Contains(err.Error(), "@") {
		t.Fatalf("the error names an address: %v", err)
	}
}
