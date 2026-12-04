package exchangeworker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/skylab-kulubu/skymail-backend/internal/events"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangeworker"
)

// asyncAPIExample is one example of a message of a document.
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
		// #/channels/<channel>/messages/<key> → #/components/messages/<name>
		parts := strings.Split(strings.TrimPrefix(m.Ref, "#/channels/"), "/messages/")
		ref := doc.Channels[parts[0]].Messages[parts[1]].Ref
		name := strings.TrimPrefix(ref, "#/components/messages/")
		for _, ex := range doc.Components.Messages[name].Examples {
			out = append(out, asyncAPIExample{Message: name, Name: ex.Name, Headers: ex.Headers, Payload: ex.Payload})
		}
	}
	return out
}

// asTable is an example's headers as AMQP carries them.
func asTable(headers map[string]any) amqp.Table {
	table := amqp.Table{}
	for k, v := range headers {
		table[k] = v
	}
	return table
}

// The commands the worker receives, as the document gives them, go through
// the worker's decoder; and they are what exchangecmd (the backend's
// encoder) makes of the same command: no address in them (the claim check).
func TestAsyncAPICommandsAreWhatTheWorkerReads(t *testing.T) {
	examples := examplesOf(t, "../../exchange-worker/asyncapi.json", "receiveAliasCommands")
	if len(examples) != 2 {
		t.Fatalf("%d command examples", len(examples))
	}
	for _, ex := range examples {
		if bytes.Contains(ex.Payload, []byte("@")) {
			t.Fatalf("%s: an address in the example", ex.Name)
		}
		e, err := events.DecodeCloudEvent(events.Message{Body: ex.Payload, ContentType: "application/json", Headers: asTable(ex.Headers)})
		if err != nil {
			t.Fatalf("%s: %v", ex.Name, err)
		}
		c, err := exchangecmd.DecodeCommand(e)
		if err != nil || c.Type() != e.Type || c.Version < 1 {
			t.Fatalf("%s: %+v %v", ex.Name, c, err)
		}
		_, msg, err := exchangecmd.EncodeCommand(c)
		if err != nil {
			t.Fatal(err)
		}
		sameMessage(t, ex, msg)
	}
}

// The results the worker sends are, byte for byte in their JSON, what the
// worker's code makes of the examples' commands.
func TestAsyncAPIResultsAreWhatTheWorkerSends(t *testing.T) {
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	command := func(op exchangecmd.Operation, id string, version int64) exchangecmd.Command {
		return exchangecmd.Command{ID: uuid.MustParse(id), Operation: op, Version: version, CreatedAt: at, ExpiresAt: at.Add(exchangecmd.CommandLifetime)}
	}
	add := command(exchangecmd.OperationAdd, "0193a1b2-0000-7000-8000-0000000000a1", 3)
	remove := command(exchangecmd.OperationRemove, "0193a1b2-0000-7000-8000-0000000000a2", 4)
	want := map[string]exchangecmd.Result{
		"AliasAdded":   exchangecmd.Done(add, false, at.Add(5*time.Second)),
		"AliasRemoved": exchangecmd.Done(remove, true, at.Add(5*time.Second)),
		"AliasFailed":  exchangecmd.Failed(add, exchangecmd.ReasonAddressInUse, at.Add(5*time.Second)),
	}
	examples := examplesOf(t, "../../exchange-worker/asyncapi.json", "sendAliasResults")
	if len(examples) != len(want) {
		t.Fatalf("%d result examples", len(examples))
	}
	for _, ex := range examples {
		r, ok := want[ex.Message]
		if !ok {
			t.Fatalf("an example of %s", ex.Message)
		}
		_, msg, err := exchangecmd.EncodeResult(r)
		if err != nil {
			t.Fatal(err)
		}
		sameMessage(t, ex, msg)
	}
}

// sameMessage fails unless msg's headers and body are the example's.
func sameMessage(t *testing.T, ex asyncAPIExample, msg amqp.Publishing) {
	t.Helper()
	var body, payload any
	if err := json.Unmarshal(msg.Body, &body); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(ex.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	headers := map[string]any{}
	for k, v := range msg.Headers {
		headers[k] = v
	}
	if !reflect.DeepEqual(body, payload) || !reflect.DeepEqual(headers, ex.Headers) {
		t.Fatalf("%s %s: the code makes\n%v\n%s\nthe document says\n%v\n%s", ex.Message, ex.Name, headers, msg.Body, ex.Headers, ex.Payload)
	}
}

// The consumer-driven side: the commands the backend's own document sends
// (asyncapi.json, sendAliasCommands) go through the worker's decoder, their
// records (as GET /v1/exchange-commands/{id} gives them) name the address,
// and the worker applies them.
func TestBackendCommandsAreReadByTheWorker(t *testing.T) {
	examples := examplesOf(t, "../../asyncapi.json", "sendAliasCommands")
	if len(examples) != 2 {
		t.Fatalf("%d command examples", len(examples))
	}
	h := newHarness(t)
	h.worker = exchangeworker.NewWorker(events.Config{}, h.claims, "yildizskylab.com", h.fake,
		h.results, h.retries, h.metrics, exchangeworker.Options{Now: func() time.Time { return h.now }, Logf: h.log.logf})
	for _, ex := range examples {
		e, err := events.DecodeCloudEvent(events.Message{Body: ex.Payload, ContentType: "application/json", Headers: asTable(ex.Headers)})
		if err != nil {
			t.Fatal(err)
		}
		c, err := exchangecmd.DecodeCommand(e)
		if err != nil {
			t.Fatal(err)
		}
		h.claims.Put(exchangecmd.Claim{ID: c.ID, Operation: c.Operation, Address: "ad.soyad@yildizskylab.com", Version: c.Version})
	}
	// The examples' commands expire at 15:00 on the day of the examples.
	h.now = time.Date(2026, 12, 4, 12, 0, 1, 0, time.UTC)
	for _, ex := range examples {
		h.results.msgs, h.order = nil, nil
		h.worker.Handle(context.Background(), amqp.Delivery{
			Acknowledger: &acker{order: &h.order}, Exchange: exchangecmd.CommandExchange,
			Headers: asTable(ex.Headers), ContentType: "application/json", Body: ex.Payload,
		})
		r := h.result(t)
		if r.Outcome == exchangecmd.OutcomeFailed {
			t.Fatalf("%s: %+v", ex.Name, r)
		}
	}
	if h.fake.Has("ad.soyad@yildizskylab.com") {
		t.Fatal("added, then removed: still there")
	}
}
