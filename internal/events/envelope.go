// Bu dosya skylab-kulubu/core-backend@8e1db17b internal/events/envelope.go dosyasından kopyalanmıştır
// (core'un tüketicisi; scripts/events-copy.sh, ADR-0071 eki 2026-12-04: aynı kalıp).

package events

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MaxBody is the largest message core reads (ADR-0071: a publisher refuses
// a larger one). A larger delivery is not an event core can trust.
const MaxBody = 64 << 10

// maxAttribute bounds an id or a source: they are a primary key's columns.
const maxAttribute = 255

// CloudEventsContentType is the AMQP content-type of a structured-mode
// CloudEvent.
const CloudEventsContentType = "application/cloudevents+json"

// Message is a delivery as a Decoder sees it: its body and the AMQP
// properties a decoder may read.
type Message struct {
	Body        []byte
	ContentType string
	MessageID   string
	Type        string
	AppID       string
	Headers     map[string]any
	// RoutingKey is the key it was published with.
	RoutingKey string
}

// Event is one Integration event, decoded. Source and ID together name it
// (CloudEvents: a consumer may treat a repeat of the pair as a duplicate).
type Event struct {
	ID      string
	Source  string
	Type    string
	Subject string
	// DataSchema is the schema URN; its last part is the schema version
	// (urn:skylab:schema:forms.response.created:1).
	DataSchema string
	// Time is when it happened; zero when the publisher sent none.
	Time time.Time
	// Data is the event's data, as JSON.
	Data json.RawMessage
	// TraceParent is the W3C Trace Context of the request that caused it
	// (CloudEvents Distributed Tracing extension); empty when the publisher
	// sent none or an invalid one. Log lines carry its trace id, nothing
	// stores it.
	TraceParent string
	// Queue it arrived on, and whether the broker delivered it before.
	Queue       string
	Redelivered bool
	// Legacy is an event in a name or format the ADR-0071 2026-12-04
	// addendum retires (Keycloak's body without CloudEvents headers, Forms'
	// /forms and forms.* names): still read, counted
	// (skymail_events_legacy_envelope_total) and logged until the migration's
	// last step drops it.
	Legacy bool
}

// TraceID is TraceParent's trace id, 32 hex digits; empty without one, or
// when TraceParent was set by hand to something that is not one.
func (e Event) TraceID() string {
	if len(e.TraceParent) < 35 || e.TraceParent[2] != '-' || !traceIDFormat.MatchString(e.TraceParent[3:35]) {
		return ""
	}
	return e.TraceParent[3:35]
}

// traceIDFormat is a trace id: 32 lower-case hex digits.
var traceIDFormat = regexp.MustCompile(`^[0-9a-f]{32}$`)

// traceParentFormat is W3C Trace Context version 00's fields: version, trace
// id, parent id and flags, lower-case hex.
var traceParentFormat = regexp.MustCompile(`^[0-9a-f]{2}-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$`)

// traceParent is the extension's value when it is a valid traceparent with
// a non-zero trace id and parent id, otherwise empty: the extension is
// optional, so a bad one is ignored and the event is not refused. Version 00
// is exactly 55 characters; a later version (01..fe) is read by its first 55,
// which must be followed by nothing or a "-", and only those are kept (W3C
// Trace Context, versioning of traceparent). Version ff is invalid.
func traceParent(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil || len(value) < 55 {
		return ""
	}
	head := value[:55]
	if !traceParentFormat.MatchString(head) || head[:2] == "ff" {
		return ""
	}
	if len(value) > 55 && (head[:2] == "00" || value[55] != '-') {
		return ""
	}
	if head[3:35] == strings.Repeat("0", 32) || head[36:52] == strings.Repeat("0", 16) {
		return ""
	}
	return head
}

// SchemaVersion is the number after DataSchema's last colon, false when
// there is none.
func (e Event) SchemaVersion() (int, bool) {
	i := strings.LastIndexByte(e.DataSchema, ':')
	if i < 0 {
		return 0, false
	}
	v, err := strconv.Atoi(e.DataSchema[i+1:])
	if err != nil || v < 1 {
		return 0, false
	}
	return v, true
}

// Decoder turns a delivery into an Event. An error is an envelope core cannot
// trust: the delivery is rejected without requeue, to the queue's DLQ.
type Decoder func(Message) (Event, error)

// ErrInvalidEnvelope is every decoding failure.
var ErrInvalidEnvelope = errors.New("events: invalid envelope")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidEnvelope, fmt.Sprintf(format, args...))
}

// cloudEvent is the structured-mode JSON. data_base64 is read only to refuse
// it: core's events carry JSON data.
type cloudEvent struct {
	SpecVersion     string          `json:"specversion"`
	ID              string          `json:"id"`
	Source          string          `json:"source"`
	Type            string          `json:"type"`
	Subject         string          `json:"subject"`
	Time            string          `json:"time"`
	DataContentType string          `json:"datacontenttype"`
	DataSchema      string          `json:"dataschema"`
	Data            json.RawMessage `json:"data"`
	DataBase64      json.RawMessage `json:"data_base64"`
	// TraceParent is raw: a value of the wrong JSON type is ignored, not
	// a reason to refuse the event.
	TraceParent json.RawMessage `json:"traceparent"`
}

// DecodeCloudEvent reads a CloudEvents 1.0 event (ADR-0071 §5 and its
// 2026-12-04 addendum) in either content mode of the CloudEvents AMQP
// binding, which the receiver tells apart by the AMQP content-type:
//   - structured: the content-type is application/cloudevents+json (or
//     absent and the message has no CloudEvents headers), the body is the
//     JSON event format;
//   - binary: any other content-type, the attributes are application headers
//     named cloudEvents_<attribute> (or cloudEvents:<attribute>), the body is
//     the data and the content-type its datacontenttype, which must be
//     application/json.
//
// In both, specversion 1.0 and a non-empty id, source and type are required,
// time when present is RFC 3339, the data is JSON. A valid traceparent
// extension is read, an invalid one ignored. Attributes it does not know are
// left alone.
func DecodeCloudEvent(m Message) (Event, error) {
	if len(m.Body) > MaxBody {
		return Event{}, invalid("body of %d bytes is over %d", len(m.Body), MaxBody)
	}
	if m.ContentType != "" {
		media, _, err := mime.ParseMediaType(m.ContentType)
		if err != nil {
			return Event{}, invalid("content-type is not a media type")
		}
		if !strings.HasPrefix(media, "application/cloudevents") {
			return decodeBinary(m)
		}
		if media != CloudEventsContentType {
			return Event{}, invalid("content-type is not %s", CloudEventsContentType)
		}
	} else if hasBinaryAttributes(m.Headers) {
		return decodeBinary(m)
	}
	var ce cloudEvent
	decoder := json.NewDecoder(bytes.NewReader(m.Body))
	if err := decoder.Decode(&ce); err != nil {
		return Event{}, invalid("body is not a JSON object")
	}
	if decoder.More() {
		return Event{}, invalid("body has more than one JSON value")
	}
	if ce.SpecVersion != "1.0" {
		return Event{}, invalid("specversion is not 1.0")
	}
	for _, attr := range []struct{ name, value string }{{"id", ce.ID}, {"source", ce.Source}, {"type", ce.Type}} {
		if attr.value == "" {
			return Event{}, invalid("%s is missing", attr.name)
		}
		if len(attr.value) > maxAttribute {
			return Event{}, invalid("%s is longer than %d bytes", attr.name, maxAttribute)
		}
	}
	if len(ce.DataBase64) > 0 {
		return Event{}, invalid("data_base64 is not supported")
	}
	if ce.DataContentType != "" {
		media, _, err := mime.ParseMediaType(ce.DataContentType)
		if err != nil || media != "application/json" {
			return Event{}, invalid("datacontenttype is not application/json")
		}
	}
	event := Event{
		ID: ce.ID, Source: ce.Source, Type: ce.Type, Subject: ce.Subject,
		DataSchema: ce.DataSchema, Data: ce.Data, TraceParent: traceParent(ce.TraceParent),
	}
	if ce.Time != "" {
		at, err := time.Parse(time.RFC3339Nano, ce.Time)
		if err != nil {
			return Event{}, invalid("time is not RFC 3339")
		}
		event.Time = at.UTC()
	}
	if len(bytes.TrimSpace(event.Data)) == 0 || bytes.Equal(bytes.TrimSpace(event.Data), []byte("null")) {
		event.Data = nil
	}
	return event, nil
}

// The prefixes of a CloudEvents attribute's application property in the AMQP
// binding's binary mode; "_" is preferred, ":" is read as well.
const (
	binaryPrefix      = "cloudEvents_"
	binaryPrefixColon = "cloudEvents:"
)

// hasBinaryAttributes: the headers carry a CloudEvent in binary mode.
func hasBinaryAttributes(headers map[string]any) bool {
	_, underscore := headers[binaryPrefix+"specversion"]
	_, colon := headers[binaryPrefixColon+"specversion"]
	return underscore || colon
}

// binaryAttribute is a CloudEvents attribute's header as a string: an AMQP
// string, or a timestamp (the binding's native form of time) in RFC 3339;
// false when the header is absent. Another type is an error.
func binaryAttribute(headers map[string]any, name string) (string, bool, error) {
	value, ok := headers[binaryPrefix+name]
	if !ok {
		value, ok = headers[binaryPrefixColon+name]
	}
	if !ok {
		return "", false, nil
	}
	switch v := value.(type) {
	case string:
		return v, true, nil
	case []byte:
		return string(v), true, nil
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano), true, nil
	default:
		return "", true, invalid("header %s%s is not a string", binaryPrefix, name)
	}
}

// decodeBinary reads a CloudEvent in the AMQP binding's binary mode: the
// attributes from the headers, the body as the data.
func decodeBinary(m Message) (Event, error) {
	if m.ContentType != "" {
		media, _, err := mime.ParseMediaType(m.ContentType)
		if err != nil || media != "application/json" {
			return Event{}, invalid("content-type (datacontenttype) is not application/json")
		}
	}
	attr := map[string]string{}
	for _, name := range []string{"specversion", "id", "source", "type", "subject", "time", "dataschema", "traceparent"} {
		value, ok, err := binaryAttribute(m.Headers, name)
		if err != nil {
			return Event{}, err
		}
		if ok {
			attr[name] = value
		}
	}
	if attr["specversion"] != "1.0" {
		return Event{}, invalid("specversion is not 1.0")
	}
	for _, name := range []string{"id", "source", "type"} {
		if attr[name] == "" {
			return Event{}, invalid("%s is missing", name)
		}
		if len(attr[name]) > maxAttribute {
			return Event{}, invalid("%s is longer than %d bytes", name, maxAttribute)
		}
	}
	event := Event{
		ID: attr["id"], Source: attr["source"], Type: attr["type"], Subject: attr["subject"],
		DataSchema: attr["dataschema"],
	}
	if raw, err := json.Marshal(attr["traceparent"]); err == nil {
		event.TraceParent = traceParent(raw)
	}
	if attr["time"] != "" {
		at, err := time.Parse(time.RFC3339Nano, attr["time"])
		if err != nil {
			return Event{}, invalid("time is not RFC 3339")
		}
		event.Time = at.UTC()
	}
	if body := bytes.TrimSpace(m.Body); len(body) > 0 {
		if !json.Valid(body) {
			return Event{}, invalid("data is not JSON")
		}
		if !bytes.Equal(body, []byte("null")) {
			event.Data = json.RawMessage(body)
		}
	}
	return event, nil
}
