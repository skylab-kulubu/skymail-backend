package coreevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skykit-go/events/outbox"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
)

const (
	sampleRequest = "0193a1b2-0000-7000-8000-100000000001"
	sampleEvent   = "0193a1b2-0000-7000-8000-000000000008"
	sampleSubject = "5f7c2a8e-0000-4000-8000-000000000001"
	sampleData    = `{"request_id":"` + sampleRequest + `","sub":"` + sampleSubject + `"}`
)

func requestEvent() events.Event {
	return events.Event{ID: sampleEvent, Type: TypeErasureRequested, DataSchema: requestSchema, Source: Source,
		Data: json.RawMessage(sampleData)}
}

type erasureStub struct {
	calls   int
	receipt erasure.Receipt
	err     error
	tx      pgx.Tx
	command erasure.Command
}

func (s *erasureStub) EraseIn(ctx context.Context, tx pgx.Tx, c erasure.Command) (erasure.Receipt, error) {
	s.calls++
	s.command, s.tx = c, tx
	if deadline, ok := ctx.Deadline(); !ok || deadline != c.Deadline || time.Until(deadline) < 15*time.Second {
		return erasure.Receipt{}, errors.New("missing event deadline")
	}
	return s.receipt, s.err
}

type insertTx struct {
	pgx.Tx
	args []any
	err  error
}

func (tx *insertTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if !strings.Contains(sql, `INSERT INTO "account_erasure_replies"`) || !strings.Contains(sql, "ON CONFLICT (id) DO NOTHING") {
		return pgconn.CommandTag{}, errors.New("unexpected statement")
	}
	tx.args = args
	return pgconn.NewCommandTag("INSERT 0 1"), tx.err
}

func testReceipt() erasure.Receipt {
	counts := make(map[string]int64)
	for _, key := range erasure.CountKeys {
		counts[key] = 0
	}
	counts["addresses_released"] = 1
	return erasure.Receipt{RequestID: uuid.MustParse(sampleRequest), CompletedAt: time.Date(2026, 12, 12, 12, 0, 1, 0, time.UTC), Counts: counts}
}

func TestErasureRequested(t *testing.T) {
	ctx := context.Background()
	var logs strings.Builder
	logf := func(f string, args ...any) { fmt.Fprintf(&logs, f, args...) }
	h := NewHandler(nil, nil, logf)
	if err := h.Handle(ctx, nil, requestEvent()); !events.IsPermanent(err) {
		t.Fatal("a disabled erasure must go to the dead-letter queue")
	}
	box, err := outbox.New(ReplyTable)
	if err != nil {
		t.Fatal(err)
	}
	wakes := 0
	s := &erasureStub{receipt: testReceipt()}
	h.WithErasure(s, box, 30*time.Second, func() { wakes++ })
	for name, bad := range map[string]func(*events.Event){
		"source":           func(e *events.Event) { e.Source = "private@example.invalid" },
		"schema":           func(e *events.Event) { e.DataSchema = "wrong:1" },
		"missing schema":   func(e *events.Event) { e.DataSchema = "" },
		"version":          func(e *events.Event) { e.DataSchema = requestSchema + "0" },
		"bad id":           func(e *events.Event) { e.ID = "private@example.invalid" },
		"wrong id version": func(e *events.Event) { e.ID = sampleSubject },
		"extra subject":    func(e *events.Event) { e.Subject = sampleSubject },
		"placeholder": func(e *events.Event) {
			e.Data = []byte(strings.ReplaceAll(sampleData, sampleSubject, addresses.ErasedOwner))
		},
		"empty id": func(e *events.Event) {
			e.Data = []byte(strings.ReplaceAll(sampleData, sampleRequest, uuid.Nil.String()))
		},
		"bad request": func(e *events.Event) { e.Data = []byte(strings.ReplaceAll(sampleData, sampleRequest, "x")) },
		"bad subject": func(e *events.Event) { e.Data = []byte(strings.ReplaceAll(sampleData, sampleSubject, "x")) },
		"upper":       func(e *events.Event) { e.Data = []byte(strings.ToUpper(sampleData)) },
		"extra field": func(e *events.Event) {
			e.Data = []byte(sampleData[:len(sampleData)-1] + `,"emails":["private@example.invalid"]}`)
		},
		"duplicate":       func(e *events.Event) { e.Data = []byte(`{"sub":"bad",` + sampleData[1:]) },
		"trailing":        func(e *events.Event) { e.Data = []byte(sampleData + ` {}`) },
		"sub as event id": func(e *events.Event) { e.Data = []byte(strings.ReplaceAll(sampleData, sampleSubject, e.ID)) },
		"sub as request":  func(e *events.Event) { e.Data = []byte(strings.ReplaceAll(sampleData, sampleSubject, sampleRequest)) },
	} {
		e := requestEvent()
		bad(&e)
		err := h.Handle(ctx, nil, e)
		if !events.IsPermanent(err) || strings.Contains(err.Error(), sampleSubject) || strings.Contains(err.Error(), "private@") {
			t.Fatalf("%s: wanted a fixed permanent failure", name)
		}
	}
	if s.calls != 0 || wakes != 0 {
		t.Fatal("invalid events triggered work")
	}
	for _, failure := range []error{erasure.ErrSubjectNotBlocked, erasure.ErrSubjectUnverifiable, erasure.ErrMailboxUnavailable, erasure.ErrInProgress, errors.New(sampleSubject + " private@example.invalid")} {
		s.err = failure
		err := h.Handle(ctx, nil, requestEvent())
		if err == nil || events.IsPermanent(err) || strings.Contains(err.Error(), sampleSubject) || strings.Contains(err.Error(), "private@") || wakes != 0 {
			t.Fatal("transient failure leaked data or acknowledged work")
		}
	}
	s.err = nil
	tx := &insertTx{err: errors.New(sampleSubject)}
	if err := h.Handle(ctx, tx, requestEvent()); err == nil || events.IsPermanent(err) || strings.Contains(err.Error(), sampleSubject) || wakes != 0 {
		t.Fatal("insert failure must roll back without waking the relay")
	}
	tx.err = nil
	for i, id := range []string{sampleEvent, sampleEvent, "0193a1b2-0000-7000-8000-000000000009"} {
		e := requestEvent()
		e.ID = id
		if err := h.Handle(ctx, tx, e); err != nil {
			t.Fatal(err)
		}
		want := "af2b894e-d564-5baf-8022-f85395c02750"
		if i == 2 {
			want = "e5a834a9-37a6-5a43-8e19-4ee50565152f"
		}
		if s.tx != tx || s.command.Subject != sampleSubject || s.command.RequestID.String() != sampleRequest ||
			len(tx.args) != 4 || tx.args[0] != want || tx.args[1] != "skymail.account.erasure_completed" ||
			tx.args[2] != "com.yildizskylab.skymail.account.erasure_completed" || wakes != i+1 {
			t.Fatal("wrong command, transaction, routing key, reply ID or wake")
		}
		body := tx.args[3].([]byte)
		reply, err := events.DecodeCloudEvent(events.Message{Body: body})
		if err != nil || reply.ID != want || reply.Source != "https://mail.yildizskylab.com" ||
			reply.DataSchema != "tag:yildizskylab.com,2026:schema:skymail.account.erasure_completed:1" ||
			!reply.Time.Equal(s.receipt.CompletedAt) || strings.Contains(string(body), sampleSubject) {
			t.Fatal("unexpected reply envelope")
		}
		var data map[string]any
		if err := json.Unmarshal(reply.Data, &data); err != nil || len(data) != 3 || data["request_id"] != sampleRequest ||
			data["completed_at"] != "2026-12-12T12:00:01Z" || len(data["counts"].(map[string]any)) != 14 {
			t.Fatal("unexpected reply data")
		}
	}
	for _, text := range []string{logs.String(), h.Prometheus()} {
		if strings.Contains(text, sampleSubject) || strings.Contains(text, "private@") || strings.Contains(text, sampleData) {
			t.Fatal("personal data in diagnostics")
		}
	}
}

func TestErasureWireValidation(t *testing.T) {
	msg := events.Message{RoutingKey: requestKey, ContentType: events.CloudEventsContentType}
	box, _ := outbox.New(ReplyTable)
	decode := NewHandler(nil, nil, nil).WithErasure(&erasureStub{}, box, time.Minute, nil).Subscription().Decode
	for _, tc := range []struct {
		key, id, source string
		valid           bool
	}{
		{requestKey, sampleEvent, Source, true},
		{"core.account.erasure_started", sampleEvent, Source, false},
		{requestKey, "private@example.invalid", Source, false},
		{requestKey, sampleEvent, "private@example.invalid", false},
	} {
		msg.RoutingKey = tc.key
		msg.Body = []byte(fmt.Sprintf(`{"specversion":"1.0","time":"2026-12-12T12:00:00Z","datacontenttype":"application/json","id":%q,"source":%q,"type":%q,"dataschema":%q,"data":%s}`, tc.id, tc.source, TypeErasureRequested, requestSchema, sampleData))
		if tc.valid {
			if _, err := NewHandler(nil, nil, nil).Subscription().Decode(msg); !events.IsPermanent(err) {
				t.Fatal("disabled event reached the store")
			}
			body := string(msg.Body)
			for _, bad := range []string{
				body + "]", body + "}", body + " {}",
				`{"traceparent":null,` + body[1:], `{"traceparent":{},` + body[1:],
				strings.Replace(body, `"time"`, `"TIME"`, 1),
				strings.Replace(body, `"datacontenttype":"application/json",`, "", 1),
				strings.Replace(body, `"time":"2026-12-12T12:00:00Z",`, "", 1),
				strings.Replace(body, `"data"`, `"DATA"`, 1),
				`{"data":{},` + body[1:], `{"source":"bad",` + body[1:], `{"id":"bad",` + body[1:],
				`{"type":"bad",` + body[1:], `{"extra":"private@example.invalid",` + body[1:],
			} {
				other := msg
				other.Body = []byte(bad)
				if _, err := decode(other); err == nil || strings.Contains(err.Error(), "private@") {
					t.Fatal("ambiguous or incomplete envelope accepted")
				}
			}
		}
		_, err := decode(msg)
		if (err == nil) != tc.valid || err != nil && strings.Contains(err.Error(), "private@") {
			t.Fatal("the decoder must reject untrusted metadata before the consumer logs it")
		}
	}
}

func TestErasureContract(t *testing.T) {
	type ref struct {
		Ref string `json:"$ref"`
	}
	var doc struct {
		Operations map[string]struct {
			Action   string
			Channel  ref
			Messages []ref
		}
		Channels map[string]struct {
			Address  string
			Messages map[string]ref
			Bindings struct {
				AMQP struct {
					Exchange struct{ Name, Type string }
					Queue    struct{ Name string }
				}
			}
			Parameters map[string]struct{ Enum []string }
		}
		Components struct {
			Messages map[string]struct {
				Examples []struct{ Payload json.RawMessage }
			}
		}
	}
	raw, err := os.ReadFile("../../asyncapi.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, op := range []struct{ name, action, ch, key, message string }{
		{"receiveErasureRequested", "receive", "skymailCore", "erasureRequested", "CoreErasureRequested"},
		{"sendErasureCompleted", "send", "skymailErasureReplies", "erasureCompleted", "SkyMailErasureCompleted"},
	} {
		o := doc.Operations[op.name]
		channel := doc.Channels[op.ch]
		if o.Action != op.action || o.Channel.Ref != "#/channels/"+op.ch || len(o.Messages) != 1 ||
			o.Messages[0].Ref != o.Channel.Ref+"/messages/"+op.key || channel.Messages[op.key].Ref != "#/components/messages/"+op.message {
			t.Fatal("contract operation differs from wire path")
		}
		if op.action == "receive" && (channel.Address != Queue || channel.Bindings.AMQP.Queue.Name != Queue) {
			t.Fatal("wrong request queue")
		}
		if op.action == "send" && (channel.Bindings.AMQP.Exchange.Name != ReplyExchange || channel.Bindings.AMQP.Exchange.Type != "topic" ||
			!reflect.DeepEqual(channel.Parameters["routingKey"].Enum, []string{replyKey})) {
			t.Fatal("wrong reply routing")
		}
	}
	box, err := outbox.New(ReplyTable)
	if err != nil {
		t.Fatal(err)
	}
	migration, err := os.ReadFile("../../db/migrations/20261212223000_account_erasure_replies.up.sql")
	if err != nil || !strings.Contains(string(migration), box.Schema()) {
		t.Fatal("migration differs from skykit-go/events/outbox.Schema")
	}
	h := NewHandler(nil, nil, nil).WithErasure(&erasureStub{receipt: testReceipt()}, box, 30*time.Second, nil)
	msg := doc.Components.Messages["CoreErasureRequested"].Examples[0].Payload
	e, err := h.Subscription().Decode(events.Message{Body: msg, RoutingKey: requestKey, ContentType: events.CloudEventsContentType})
	if err != nil {
		t.Fatal(err)
	}
	tx := &insertTx{}
	if err = h.Handle(context.Background(), tx, e); err != nil {
		t.Fatal(err)
	}
	var want, got any
	if json.Unmarshal(doc.Components.Messages["SkyMailErasureCompleted"].Examples[0].Payload, &want) != nil ||
		json.Unmarshal(tx.args[3].([]byte), &got) != nil || !reflect.DeepEqual(want, got) {
		t.Fatal("wire reply and send example differ")
	}
}
