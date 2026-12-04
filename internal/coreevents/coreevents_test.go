package coreevents_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skylab-kulubu/skymail-backend/internal/coreevents"
	"github.com/skylab-kulubu/skymail-backend/internal/events"
	"github.com/skylab-kulubu/skymail-backend/internal/membership"
)

type fakePerson struct {
	report membership.PersonReport
	err    error
	asked  []string
}

func (f *fakePerson) Person(_ context.Context, _ pgx.Tx, sub string, _ time.Time) (membership.PersonReport, error) {
	f.asked = append(f.asked, sub)
	return f.report, f.err
}

const sub = "5f7c2a8e-0000-4000-8000-000000000001"

func event(typ, data string) events.Event {
	return events.Event{ID: "e-1", Source: "https://api.yildizskylab.com", Type: "com.yildizskylab." + typ,
		DataSchema: "tag:yildizskylab.com,2026:schema:" + typ + ":1", Data: []byte(data)}
}

// What SkyMail does with each event: core's five types check their person;
// a person without an active address, the check off and a type SkyMail does
// not know are unrelated; another source, another schema version or data
// without a person go to the DLQ; core or the database not answering is
// transient.
func TestHandle(t *testing.T) {
	checked := membership.PersonReport{Mode: membership.ModeOn, Owner: true, Outcomes: map[string]int{"released_not_a_member": 1}}
	for name, tc := range map[string]struct {
		e      events.Event
		report membership.PersonReport
		err    error
		want   string // ok, unrelated, permanent, transient
		asked  bool
	}{
		"left the club":    {event("core.member.left", `{"sub":"`+sub+`","version":4}`), checked, nil, "ok", true},
		"left YK":          {event("core.yk.left", `{"sub":"`+sub+`","version":4}`), checked, nil, "ok", true},
		"erasure started":  {event("core.account.erasure_started", `{"sub":"`+sub+`","version":5}`), checked, nil, "ok", true},
		"no address":       {event("core.member.joined", `{"sub":"`+sub+`","version":4}`), membership.PersonReport{}, nil, "unrelated", true},
		"check off":        {event("core.yk.joined", `{"sub":"`+sub+`","version":4}`), membership.PersonReport{}, membership.ErrOff, "unrelated", true},
		"a later type":     {event("core.team.renamed", `{"team":"x"}`), checked, nil, "unrelated", false},
		"core down":        {event("core.member.left", `{"sub":"`+sub+`","version":4}`), checked, errors.New("members resolve: 503"), "transient", true},
		"the old source":   {events.Event{ID: "e", Source: "/core", Type: "com.yildizskylab.core.member.left", Data: []byte(`{"sub":"` + sub + `"}`)}, checked, nil, "permanent", false},
		"schema 2":         {events.Event{ID: "e", Source: "https://api.yildizskylab.com", Type: "com.yildizskylab.core.member.left", DataSchema: "tag:yildizskylab.com,2026:schema:core.member.left:2", Data: []byte(`{"sub":"` + sub + `"}`)}, checked, nil, "permanent", false},
		"no person":        {event("core.member.left", `{"version":4}`), checked, nil, "permanent", false},
		"upper-case sub":   {event("core.member.left", `{"sub":"`+strings.ToUpper(sub)+`"}`), checked, nil, "permanent", false},
		"not an object":    {event("core.member.left", `[]`), checked, nil, "permanent", false},
		"no dataschema ok": {events.Event{ID: "e", Source: "https://api.yildizskylab.com", Type: "com.yildizskylab.core.member.left", Data: []byte(`{"sub":"` + sub + `"}`)}, checked, nil, "ok", true},
	} {
		t.Run(name, func(t *testing.T) {
			p := &fakePerson{report: tc.report, err: tc.err}
			var logs []string
			h := coreevents.NewHandler(p, nil, func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })
			if h.Subscription().Queue != "skymail.core" {
				t.Fatal("queue")
			}
			err := h.Handle(context.Background(), nil, tc.e)
			got := "transient"
			switch {
			case err == nil:
				got = "ok"
			case errors.Is(err, events.ErrUnrelated):
				got = "unrelated"
			case events.IsPermanent(err):
				got = "permanent"
			}
			if got != tc.want {
				t.Fatalf("%s: %v, want %s", got, err, tc.want)
			}
			if asked := len(p.asked) == 1 && p.asked[0] == sub; asked != tc.asked {
				t.Fatalf("asked %v", p.asked)
			}
			for _, line := range logs {
				if strings.Contains(line, sub) {
					t.Fatalf("a log line names the person: %s", line)
				}
			}
		})
	}
	h := coreevents.NewHandler(&fakePerson{report: checked}, nil, nil)
	_ = h.Handle(context.Background(), nil, event("core.member.left", `{"sub":"`+sub+`","version":4}`))
	metrics := h.Prometheus()
	for _, want := range []string{
		`skymail_core_events_total{type="com.yildizskylab.core.member.left",result="checked"} 1`,
		`skymail_core_event_outcomes_total{outcome="released_not_a_member"} 1`,
	} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("metrics lack %s:\n%s", want, metrics)
		}
	}
}

// Every example of SkyMail's asyncapi.json on skymail.core goes through the
// queue's decoder, as the broker would hand it over, and is checked by the
// handler: the catalog says what SkyMail reads, and SkyMail reads it.
func TestAsyncAPIExamplesAreWhatSkyMailReads(t *testing.T) {
	raw, err := os.ReadFile("../../asyncapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		DefaultContentType string `json:"defaultContentType"`
		Channels           map[string]struct {
			Address  string `json:"address"`
			Messages map[string]struct {
				Ref string `json:"$ref"`
			} `json:"messages"`
		} `json:"channels"`
		Components struct {
			Messages map[string]struct {
				ContentType string `json:"contentType"`
				Examples    []struct {
					Name    string          `json:"name"`
					Payload json.RawMessage `json:"payload"`
				} `json:"examples"`
			} `json:"messages"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, channel := range doc.Channels {
		if channel.Address != coreevents.Queue {
			continue
		}
		for _, ref := range channel.Messages {
			m := doc.Components.Messages[strings.TrimPrefix(ref.Ref, "#/components/messages/")]
			for _, ex := range m.Examples {
				e, err := events.DecodeCloudEvent(events.Message{Body: ex.Payload, ContentType: m.ContentType})
				if err != nil {
					t.Fatalf("%s: %v", ex.Name, err)
				}
				p := &fakePerson{report: membership.PersonReport{Mode: membership.ModeOn, Owner: true, Outcomes: map[string]int{}}}
				if err := coreevents.NewHandler(p, nil, nil).Handle(context.Background(), nil, e); err != nil || len(p.asked) != 1 {
					t.Fatalf("%s: %v, asked %v", ex.Name, err, p.asked)
				}
				read++
			}
		}
	}
	if read != len(coreevents.Types) {
		t.Fatalf("read %d examples for %d types", read, len(coreevents.Types))
	}
}
