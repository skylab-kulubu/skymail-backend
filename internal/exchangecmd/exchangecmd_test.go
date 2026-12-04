package exchangecmd_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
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

func key(t *testing.T, fill byte) exchangecmd.Key {
	t.Helper()
	k, err := exchangecmd.ParseKey(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{fill}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func command(op exchangecmd.Operation) exchangecmd.Command {
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	return exchangecmd.Command{
		ID: uuid.MustParse("0193a1b2-0000-7000-8000-0000000000a1"), Operation: op,
		Address: "kagan.kivanc@yildizskylab.com", Version: 3,
		CreatedAt: at, ExpiresAt: at.Add(exchangecmd.CommandLifetime),
	}
}

// decode is what the worker does with a publishing: the broker's delivery
// through the events decoder, then DecodeCommand.
func decode(t *testing.T, msg amqp.Publishing, ring exchangecmd.Keyring) (exchangecmd.Command, error) {
	t.Helper()
	e, err := events.DecodeCloudEvent(events.Message{Body: msg.Body, ContentType: msg.ContentType, Headers: msg.Headers})
	if err != nil {
		t.Fatalf("events decoder: %v", err)
	}
	return exchangecmd.DecodeCommand(e, ring, domain)
}

func TestParseKey(t *testing.T) {
	for _, bad := range []string{"", "not base64!", base64.StdEncoding.EncodeToString(make([]byte, 16))} {
		if _, err := exchangecmd.ParseKey(bad); err == nil {
			t.Fatalf("%q read as a key", bad)
		}
	}
	raw := bytes.Repeat([]byte{7}, 32)
	padded, _ := exchangecmd.ParseKey(base64.StdEncoding.EncodeToString(raw))
	bare, err := exchangecmd.ParseKey(base64.RawStdEncoding.EncodeToString(raw))
	if err != nil || padded.ID() != bare.ID() || len(padded.ID()) != 8 {
		t.Fatalf("kid %q %q %v", padded.ID(), bare.ID(), err)
	}
	secret := base64.StdEncoding.EncodeToString(raw)
	for _, s := range []string{padded.String(), padded.GoString()} {
		if strings.Contains(s, secret) || !strings.Contains(s, padded.ID()) {
			t.Fatalf("a key prints as %q", s)
		}
	}
	_, err = exchangecmd.KeyringFromEnv(func(name string) string {
		if name == exchangecmd.KeyEnv {
			return secret
		}
		return "c2hvcnQ="
	})
	if err == nil || !strings.Contains(err.Error(), exchangecmd.PreviousKeyEnv) || strings.Contains(err.Error(), "c2hvcnQ=") {
		t.Fatalf("a bad previous key: %v", err)
	}
}

func TestCommandRoundTrip(t *testing.T) {
	k := key(t, 1)
	for _, op := range []exchangecmd.Operation{exchangecmd.OperationAdd, exchangecmd.OperationRemove} {
		c := command(op)
		c.TraceParent = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
		routingKey, msg, err := exchangecmd.EncodeCommand(k, nil, c)
		if err != nil {
			t.Fatal(err)
		}
		if routingKey != "skymail.alias."+string(op) || msg.MessageId != c.ID.String() || msg.Type != c.Type() ||
			msg.AppId != "skymail" || msg.ContentType != "application/json" || msg.DeliveryMode != amqp.Persistent {
			t.Fatalf("%s: properties %+v", op, msg)
		}
		if bytes.Contains(msg.Body, []byte(c.Address)) || bytes.Contains(msg.Body, []byte("kagan")) {
			t.Fatalf("%s: the address is in the body", op)
		}
		for name, v := range msg.Headers {
			if s, _ := v.(string); len(s) >= 256 || strings.Contains(s, "@") {
				t.Fatalf("%s: header %s = %q", op, name, s)
			}
		}
		got, err := decode(t, msg, exchangecmd.Keyring{Current: k})
		if err != nil {
			t.Fatal(err)
		}
		if got != c {
			t.Fatalf("%s: decoded %+v, sent %+v", op, got, c)
		}
	}
}

// A ciphertext opens only for its own command: another id or type (an add
// made a remove) does not open, nor a key that is not the one it names.
func TestSealedAddressIsBoundToItsCommand(t *testing.T) {
	k := key(t, 1)
	c := command(exchangecmd.OperationAdd)
	_, msg, err := exchangecmd.EncodeCommand(k, nil, c)
	if err != nil {
		t.Fatal(err)
	}
	ring := exchangecmd.Keyring{Current: k}

	moved := clone(msg)
	moved.Headers["cloudEvents_id"] = uuid.New().String()
	assertReason(t, moved, ring, exchangecmd.ReasonUndecryptable)

	retyped := clone(msg)
	retyped.Headers["cloudEvents_type"] = exchangecmd.TypeRemove
	retyped.Headers["cloudEvents_dataschema"] = exchangecmd.DataSchema(exchangecmd.KeyRemove)
	assertReason(t, retyped, ring, exchangecmd.ReasonUndecryptable)

	assertReason(t, msg, exchangecmd.Keyring{Current: key(t, 2)}, exchangecmd.ReasonUndecryptable)

	tampered := clone(msg)
	var d map[string]any
	if err := json.Unmarshal(tampered.Body, &d); err != nil {
		t.Fatal(err)
	}
	d["alias"].(map[string]any)["kid"] = "zz"
	tampered.Body, _ = json.Marshal(d)
	assertReason(t, tampered, ring, exchangecmd.ReasonUndecryptable)
}

// During a rotation the worker opens commands sealed with the previous key.
func TestPreviousKeyOpens(t *testing.T) {
	old, current := key(t, 1), key(t, 2)
	_, msg, err := exchangecmd.EncodeCommand(old, nil, command(exchangecmd.OperationAdd))
	if err != nil {
		t.Fatal(err)
	}
	got, err := decode(t, msg, exchangecmd.Keyring{Current: current, Previous: old})
	if err != nil || got.Address != "kagan.kivanc@yildizskylab.com" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestDecodeCommandRefuses(t *testing.T) {
	k := key(t, 1)
	ring := exchangecmd.Keyring{Current: k}
	c := command(exchangecmd.OperationAdd)
	_, msg, _ := exchangecmd.EncodeCommand(k, nil, c)

	// Not a command the worker can answer: to the DLQ.
	for name, change := range map[string]func(*amqp.Publishing){
		"source": func(m *amqp.Publishing) { m.Headers["cloudEvents_source"] = "https://api.yildizskylab.com" },
		"type":   func(m *amqp.Publishing) { m.Headers["cloudEvents_type"] = exchangecmd.TypeAdded },
		"id":     func(m *amqp.Publishing) { m.Headers["cloudEvents_id"] = "7" },
		"dataschema": func(m *amqp.Publishing) {
			m.Headers["cloudEvents_dataschema"] = "tag:yildizskylab.com,2026:schema:skymail.alias.add:2"
		},
		"version": func(m *amqp.Publishing) {
			m.Body = []byte(`{"alias":{"kid":"00000000","nonce":"a","ciphertext":"b"},"version":0}`)
		},
		"data": func(m *amqp.Publishing) { m.Body = []byte(`[1]`) },
	} {
		m := clone(msg)
		change(&m)
		if _, err := decode(t, m, ring); !errors.Is(err, exchangecmd.ErrNotACommand) {
			t.Fatalf("%s: %v", name, err)
		}
	}

	// A command it can name: a failed result.
	noExpiry := clone(msg)
	noExpiry.Body = bytes.Replace(noExpiry.Body, []byte(`"expires_at"`), []byte(`"expiry"`), 1)
	assertReason(t, noExpiry, ring, exchangecmd.ReasonRejected)

	for _, address := range []string{
		"postmaster@yildizskylab.com", "Kagan@yildizskylab.com", "kagan@example.com",
		"kagan..kivanc@yildizskylab.com", "info@yildizskylab.com", strings.Repeat("a", 65) + "@yildizskylab.com",
	} {
		bad := c
		bad.Address = address
		_, m, _ := exchangecmd.EncodeCommand(k, nil, bad)
		assertReason(t, m, ring, exchangecmd.ReasonInvalidAlias)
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
	b := exchangecmd.Failed(c, exchangecmd.ReasonExpired, time.Now().Add(time.Hour))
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

func TestFingerprint(t *testing.T) {
	k1, k2 := key(t, 1), key(t, 2)
	a := k1.Fingerprint("kagan.kivanc@yildizskylab.com")
	if len(a) != 12 || a != k1.Fingerprint("kagan.kivanc@yildizskylab.com") || a == k1.Fingerprint("kagan@yildizskylab.com") ||
		a == k2.Fingerprint("kagan.kivanc@yildizskylab.com") {
		t.Fatalf("fingerprint %q", a)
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

func assertReason(t *testing.T, msg amqp.Publishing, ring exchangecmd.Keyring, reason string) {
	t.Helper()
	_, err := decode(t, msg, ring)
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
