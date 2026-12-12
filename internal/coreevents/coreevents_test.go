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
	"github.com/skylab-kulubu/skykit-go/events"
	"github.com/skylab-kulubu/skykit-go/events/outbox"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/coreevents"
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

// fakeBlocker is accessgate.Block: the people blocked, or err.
type fakeBlocker struct {
	err     error
	blocked []string
}

func (f *fakeBlocker) block(_ context.Context, _ pgx.Tx, sub string, _ time.Time) error {
	if f.err != nil {
		return f.err
	}
	f.blocked = append(f.blocked, sub)
	return nil
}

// fakeAccounts is core's answer about the account (Resolve), or err.
type fakeAccounts struct {
	m   core.Member
	err error
}

func (f fakeAccounts) Resolve(_ context.Context, subs []string) ([]core.Member, error) {
	if f.err != nil {
		return nil, f.err
	}
	m := f.m
	m.Sub = subs[0]
	return []core.Member{m}, nil
}

// fakeAccess is the disabled accounts' record: what was done, or err.
type fakeAccess struct {
	err  error
	done []string
}

func (f *fakeAccess) Disable(_ context.Context, _ pgx.Tx, sub string, _ time.Time) error {
	if f.err != nil {
		return f.err
	}
	f.done = append(f.done, "disable "+sub)
	return nil
}

func (f *fakeAccess) Enable(_ context.Context, _ pgx.Tx, sub string) error {
	if f.err != nil {
		return f.err
	}
	f.done = append(f.done, "enable "+sub)
	return nil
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
// transient. core.account.erasure_started blocks its person on /v1 first,
// whoever they are, and is then always recorded (its block commits).
func TestHandle(t *testing.T) {
	checked := membership.PersonReport{Mode: membership.ModeOn, Owner: true, Outcomes: map[string]int{"released_not_a_member": 1}}
	erasureStarted := event("core.account.erasure_started", `{"sub":"`+sub+`","version":5}`)
	for name, tc := range map[string]struct {
		e        events.Event
		report   membership.PersonReport
		err      error
		want     string // ok, unrelated, permanent, transient
		asked    bool
		blocked  bool
		blockErr error
	}{
		"erasure started, no address": {e: erasureStarted, want: "ok", asked: true, blocked: true},
		"erasure started, check off":  {e: erasureStarted, err: membership.ErrOff, want: "ok", asked: true, blocked: true},
		"erasure started, core down":  {e: erasureStarted, report: checked, err: errors.New("members resolve: 503"), want: "transient", asked: true, blocked: true},
		"erasure started, no record":  {e: erasureStarted, report: checked, blockErr: errors.New("accessgate: the block could not be recorded"), want: "transient"},
		"left the club":               {event("core.member.left", `{"sub":"`+sub+`","version":4}`), checked, nil, "ok", true, false, nil},
		"left YK":                     {event("core.yk.left", `{"sub":"`+sub+`","version":4}`), checked, nil, "ok", true, false, nil},
		"erasure started":             {erasureStarted, checked, nil, "ok", true, true, nil},
		"no address":                  {event("core.member.joined", `{"sub":"`+sub+`","version":4}`), membership.PersonReport{}, nil, "unrelated", true, false, nil},
		"check off":                   {event("core.yk.joined", `{"sub":"`+sub+`","version":4}`), membership.PersonReport{}, membership.ErrOff, "unrelated", true, false, nil},
		"a later type":                {event("core.team.renamed", `{"team":"x"}`), checked, nil, "unrelated", false, false, nil},
		"core down":                   {event("core.member.left", `{"sub":"`+sub+`","version":4}`), checked, errors.New("members resolve: 503"), "transient", true, false, nil},
		"the old source":              {events.Event{ID: "e", Source: "/core", Type: "com.yildizskylab.core.member.left", Data: []byte(`{"sub":"` + sub + `"}`)}, checked, nil, "permanent", false, false, nil},
		"schema 2":                    {events.Event{ID: "e", Source: "https://api.yildizskylab.com", Type: "com.yildizskylab.core.member.left", DataSchema: "tag:yildizskylab.com,2026:schema:core.member.left:2", Data: []byte(`{"sub":"` + sub + `"}`)}, checked, nil, "permanent", false, false, nil},
		"no person":                   {event("core.member.left", `{"version":4}`), checked, nil, "permanent", false, false, nil},
		"upper-case sub":              {event("core.member.left", `{"sub":"`+strings.ToUpper(sub)+`"}`), checked, nil, "permanent", false, false, nil},
		"not an object":               {event("core.member.left", `[]`), checked, nil, "permanent", false, false, nil},
		"no dataschema ok":            {events.Event{ID: "e", Source: "https://api.yildizskylab.com", Type: "com.yildizskylab.core.member.left", Data: []byte(`{"sub":"` + sub + `"}`)}, checked, nil, "ok", true, false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			p := &fakePerson{report: tc.report, err: tc.err}
			b := &fakeBlocker{err: tc.blockErr}
			var logs []string
			h := coreevents.NewHandler(p, nil, func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }).
				WithBlocker(b.block)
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
			if blocked := len(b.blocked) == 1 && b.blocked[0] == sub; blocked != tc.blocked {
				t.Fatalf("blocked %v", b.blocked)
			}
			for _, line := range logs {
				if strings.Contains(line, sub) {
					t.Fatalf("a log line names the person: %s", line)
				}
			}
		})
	}
	// Every known type's and outcome's series is there at 0 before the
	// first event; the type label is always the CloudEvents type, a type
	// SkyMail does not know too.
	h := coreevents.NewHandler(&fakePerson{report: checked}, nil, nil)
	for _, want := range []string{
		`skymail_core_events_total{type="com.yildizskylab.core.member.left",result="checked"} 0`,
		`skymail_core_events_total{type="com.yildizskylab.core.account.erasure_started",result="check_off"} 0`,
		`skymail_core_event_outcomes_total{outcome="release_held"} 0`,
		`skymail_core_event_outcomes_total{outcome="released_not_a_member"} 0`,
	} {
		if !strings.Contains(h.Prometheus(), want+"\n") {
			t.Fatalf("metrics lack %s:\n%s", want, h.Prometheus())
		}
	}
	_ = h.Handle(context.Background(), nil, event("core.member.left", `{"sub":"`+sub+`","version":4}`))
	_ = h.Handle(context.Background(), nil, event("core.team.renamed", `{"team":"x"}`))
	metrics := h.Prometheus()
	for _, want := range []string{
		`skymail_core_events_total{type="com.yildizskylab.core.member.left",result="checked"} 1`,
		`skymail_core_events_total{type="com.yildizskylab.core.team.renamed",result="unknown_type"} 1`,
		`skymail_core_event_outcomes_total{outcome="released_not_a_member"} 1`,
	} {
		if !strings.Contains(metrics, want+"\n") {
			t.Fatalf("metrics lack %s:\n%s", want, metrics)
		}
	}
	if strings.Contains(metrics, `type="other"`) || strings.Contains(metrics, `type="core.`) {
		t.Fatalf("a type label that is no CloudEvents type:\n%s", metrics)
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
	read, requests := 0, 0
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
				if e.Type == coreevents.TypeErasureRequested {
					// The erasure pair is checked against a real reply by
					// TestErasureContract. It never runs a membership check.
					requests++
					continue
				}
				p := &fakePerson{report: membership.PersonReport{Mode: membership.ModeOn, Owner: true, Outcomes: map[string]int{}}}
				if err := coreevents.NewHandler(p, nil, nil).WithBlocker((&fakeBlocker{}).block).WithAccounts(fakeAccounts{m: core.Member{Found: true, Enabled: true}}).WithAccess(&fakeAccess{}).Handle(context.Background(), nil, e); err != nil || len(p.asked) != 1 {
					t.Fatalf("%s: %v, asked %v", ex.Name, err, p.asked)
				}
				read++
			}
		}
	}
	if requests != 1 || read != len(coreevents.Types) {
		t.Fatalf("read %d examples for %d types", read, len(coreevents.Types))
	}
}

// The consumer-driven side: every example core's own asyncapi.json gives
// for core.events (contracts/core.asyncapi.json, the producer's copy pinned
// by SHA-256 in contracts/producers.json and checked in CI by
// scripts/asyncapi/upstream.cjs) goes through SkyMail's decoder and is
// checked by the handler: what core sends, SkyMail reads.
func TestProducerExamplesAreReadBySkyMail(t *testing.T) {
	raw, err := os.ReadFile("../../contracts/producers.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Producers []struct {
			File  string `json:"file"`
			Queue string `json:"queue"`
		} `json:"producers"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, p := range manifest.Producers {
		if p.Queue != coreevents.Queue {
			t.Fatalf("%s: a queue this test does not know: %s", p.File, p.Queue)
		}
		doc, err := os.ReadFile("../../contracts/" + p.File)
		if err != nil {
			t.Fatal(err)
		}
		var d struct {
			DefaultContentType string `json:"defaultContentType"`
			Channels           map[string]struct {
				Messages map[string]struct {
					Ref string `json:"$ref"`
				} `json:"messages"`
				Bindings struct {
					AMQP struct {
						Exchange struct {
							Name string `json:"name"`
						} `json:"exchange"`
					} `json:"amqp"`
				} `json:"bindings"`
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
		if err := json.Unmarshal(doc, &d); err != nil {
			t.Fatalf("%s: %v", p.File, err)
		}
		for name, channel := range d.Channels {
			// core.events: the exchange skymail.core is bound to.
			if channel.Bindings.AMQP.Exchange.Name != "core.events" {
				continue
			}
			for key, ref := range channel.Messages {
				m, ok := d.Components.Messages[strings.TrimPrefix(ref.Ref, "#/components/messages/")]
				if !ok {
					t.Fatalf("%s %s %s: %s is not in components", p.File, name, key, ref.Ref)
				}
				contentType := m.ContentType
				if contentType == "" {
					contentType = d.DefaultContentType
				}
				for _, ex := range m.Examples {
					e, err := events.DecodeCloudEvent(events.Message{Body: ex.Payload, ContentType: contentType})
					if err != nil || e.Legacy {
						t.Fatalf("%s %s: %+v %v", p.File, ex.Name, e, err)
					}
					if e.Type == coreevents.TypeErasureRequested {
						// The pinned producer predates the new command. On its
						// next refresh also check this example as a delivery.
						decode := coreevents.NewHandler(nil, nil, nil).WithErasure(nil, outbox.Outbox{}, time.Minute, nil).Subscription().Decode
						if _, err := decode(events.Message{Body: ex.Payload, ContentType: contentType, RoutingKey: "core.account.erasure_requested"}); err != nil {
							t.Fatal("producer erasure contract changed")
						}
						continue
					}
					person := &fakePerson{report: membership.PersonReport{Mode: membership.ModeOn, Owner: true, Outcomes: map[string]int{}}}
					if err := coreevents.NewHandler(person, nil, nil).WithBlocker((&fakeBlocker{}).block).WithAccounts(fakeAccounts{m: core.Member{Found: true, Enabled: true}}).WithAccess(&fakeAccess{}).Handle(context.Background(), nil, e); err != nil || len(person.asked) != 1 {
						t.Fatalf("%s %s: %v, asked %v", p.File, ex.Name, err, person.asked)
					}
					read++
				}
			}
		}
	}
	if read != len(coreevents.Types) {
		t.Fatalf("read %d of core's examples for %d types", read, len(coreevents.Types))
	}
}

// core.account.disabled and core.account.enabled block and unblock their
// person by core's answer now, whichever event came (order does not
// matter), whoever the person is, and are always recorded; a person core
// no longer knows or is erasing is left to the erasure; core down or the
// record failing is transient.
func TestAccountEvents(t *testing.T) {
	disabled := event("core.account.disabled", `{"sub":"`+sub+`","version":6}`)
	enabled := event("core.account.enabled", `{"sub":"`+sub+`","version":7}`)
	joined := event("core.member.joined", `{"sub":"`+sub+`","version":8}`)
	ykJoined := event("core.yk.joined", `{"sub":"`+sub+`","version":9}`)
	off := core.Member{Found: true, Member: true}
	on := core.Member{Found: true, Member: true, Enabled: true}
	for name, tc := range map[string]struct {
		e         events.Event
		answer    fakeAccounts
		report    membership.PersonReport
		accessErr error
		want      string
		done      []string
	}{
		"disabled":                       {e: disabled, answer: fakeAccounts{m: off}, want: "ok", done: []string{"disable " + sub}},
		"enabled":                        {e: enabled, answer: fakeAccounts{m: on}, want: "ok", done: []string{"enable " + sub}},
		"disabled, but core says on now": {e: disabled, answer: fakeAccounts{m: on}, want: "ok", done: []string{"enable " + sub}},
		"enabled, but core says off now": {e: enabled, answer: fakeAccounts{m: off}, want: "ok", done: []string{"disable " + sub}},
		"an owner's account":             {e: disabled, answer: fakeAccounts{m: off}, report: membership.PersonReport{Mode: membership.ModeOn, Owner: true}, want: "ok", done: []string{"disable " + sub}},
		"being erased":                   {e: disabled, answer: fakeAccounts{m: core.Member{Found: true, Erasing: true}}, want: "ok"},
		"gone":                           {e: enabled, answer: fakeAccounts{}, want: "ok"},
		"core down":                      {e: disabled, answer: fakeAccounts{err: errors.New("members resolve: 503")}, want: "transient"},
		"no record":                      {e: disabled, answer: fakeAccounts{m: off}, accessErr: errors.New("accessgate: the block could not be recorded"), want: "transient"},
		// One turned off, gone from every Group and turned on again gets no
		// core.account.enabled (core no longer records them): joining
		// again asks core and takes the block away.
		"joins again, turned on meanwhile": {e: joined, answer: fakeAccounts{m: on}, want: "ok", done: []string{"enable " + sub}},
		"joins YK turned off":              {e: ykJoined, answer: fakeAccounts{m: off}, want: "ok", done: []string{"disable " + sub}},
		"joins, core down":                 {e: joined, answer: fakeAccounts{err: errors.New("members resolve: 503")}, want: "transient"},
	} {
		t.Run(name, func(t *testing.T) {
			access := &fakeAccess{err: tc.accessErr}
			h := coreevents.NewHandler(&fakePerson{report: tc.report}, nil, nil).WithBlocker((&fakeBlocker{}).block).
				WithAccounts(tc.answer).WithAccess(access)
			err := h.Handle(context.Background(), nil, tc.e)
			got := "transient"
			switch {
			case err == nil:
				got = "ok"
			case errors.Is(err, events.ErrUnrelated):
				got = "unrelated"
			}
			if got != tc.want {
				t.Fatalf("%s: %v, want %s", got, err, tc.want)
			}
			if strings.Join(access.done, ",") != strings.Join(tc.done, ",") {
				t.Fatalf("done %v, want %v", access.done, tc.done)
			}
		})
	}
	// A join without core to ask is the check's alone.
	access := &fakeAccess{}
	if err := coreevents.NewHandler(&fakePerson{}, nil, nil).WithAccess(access).Handle(context.Background(), nil, joined); !errors.Is(err, events.ErrUnrelated) || len(access.done) > 0 {
		t.Fatalf("a join without core: %v %v", err, access.done)
	}
	// Without core (no CORE_URL) the event waits: transient, nothing done.
	access = &fakeAccess{}
	if err := coreevents.NewHandler(&fakePerson{}, nil, nil).WithAccess(access).Handle(context.Background(), nil, disabled); err == nil || events.IsPermanent(err) || len(access.done) > 0 {
		t.Fatalf("without core: %v %v", err, access.done)
	}
}
