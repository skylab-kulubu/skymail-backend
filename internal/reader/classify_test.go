package reader

import (
	"reflect"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
)

const (
	info   = "info@yildizskylab.com"
	kagan  = "kagan.kivanc@yildizskylab.com"
	ayse   = "ayse.yilmaz@yildizskylab.com"
	eski   = "eski.uye@yildizskylab.com"
	yeni   = "yeni.adres@yildizskylab.com"
	dis    = "sponsor@example.com"
	subK   = "11111111-1111-4111-8111-111111111111"
	subA   = "22222222-2222-4222-8222-222222222222"
	subOld = "33333333-3333-4333-8333-333333333333"
	subNew = "44444444-4444-4444-8444-444444444444"
)

var (
	day0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	now  = day0.Add(48 * time.Hour)
)

func period(address, owner string, from time.Time, until *time.Time) addresses.Period {
	return addresses.Period{Address: address, OwnerSub: &owner, From: from, Until: until}
}

func at(t time.Time) *time.Time { return &t }

// periods: kagan and ayse active since day0; eski was subOld's until a day
// ago (in quarantine now); yeni went from subOld (until day0+1h) to subNew
// (from day0+2d).
func testPeriods() map[string][]addresses.Period {
	return map[string][]addresses.Period{
		kagan: {period(kagan, subK, day0, nil)},
		ayse:  {period(ayse, subA, day0, nil)},
		eski:  {period(eski, subOld, day0.Add(-30*24*time.Hour), at(now.Add(-24*time.Hour)))},
		yeni: {
			period(yeni, subOld, day0.Add(-30*24*time.Hour), at(day0.Add(time.Hour))),
			period(yeni, subNew, day0.Add(48*time.Hour), nil),
		},
	}
}

func TestClassify(t *testing.T) {
	ps := testPeriods()
	owners := map[string][]addresses.Period{
		subK:   {ps[kagan][0]},
		subA:   {ps[ayse][0]},
		subOld: {ps[eski][0], ps[yeni][0]},
	}
	k, a, n := subK, subA, subNew
	received := func(to, cc []string) Facts {
		return Facts{Direction: DirectionReceived, ReceivedAt: now, From: dis, To: to, Cc: cc}
	}
	cases := []struct {
		name string
		f    Facts
		l    Lookups
		want Result
	}{
		{"To one person", received([]string{kagan}, nil), Lookups{},
			Result{Access: []Access{{PersonView(subK), ViaTo}}, Class: "person"}},
		{"Cc one person", received([]string{dis}, []string{ayse}), Lookups{},
			Result{Access: []Access{{PersonView(subA), ViaCc}}, Class: "person"}},
		{"two people, To and Cc", received([]string{kagan}, []string{ayse}), Lookups{},
			Result{Access: []Access{{PersonView(subK), ViaTo}, {PersonView(subA), ViaCc}}, Class: "person"}},
		{"same person in To and Cc counts once", received([]string{kagan}, []string{kagan}), Lookups{},
			Result{Access: []Access{{PersonView(subK), ViaTo}}, Class: "person"}},
		{"a person and info@: both", received([]string{kagan, info}, nil), Lookups{},
			Result{Access: []Access{{PersonView(subK), ViaTo}, {TeamView, ViaInfo}}, Class: "person_team"}},
		{"only info@", received([]string{info}, nil), Lookups{},
			Result{Access: []Access{{TeamView, ViaInfo}}, Class: "team"}},
		{"Bcc: no address anywhere", Facts{Direction: DirectionReceived, ReceivedAt: now, From: dis, To: []string{dis}, P2Bcc: true}, Lookups{},
			Result{Access: []Access{{TeamView, ViaUnowned}}, Hint: HintBcc, Class: "team"}},
		{"nobody's, not a Bcc", received([]string{"list@example.org"}, nil), Lookups{},
			Result{Access: []Access{{TeamView, ViaUnowned}}, Class: "team"}},
		{"released address: unowned with the hint", received([]string{eski}, nil), Lookups{},
			Result{Access: []Access{{TeamView, ViaUnowned}}, Hint: HintReleasedAddress, Class: "team"}},
		{"released address and info@: still the hint", received([]string{eski, info}, nil), Lookups{},
			Result{Access: []Access{{TeamView, ViaUnowned}}, Hint: HintReleasedAddress, Class: "team"}},
		{"released address next to an active one: the person only", received([]string{eski, kagan}, nil), Lookups{},
			Result{Access: []Access{{PersonView(subK), ViaTo}}, Class: "person"}},
		{"reply chain: the parent's people", received([]string{info}, nil),
			Lookups{Parent: &Parent{Views: []string{PersonView(subK)}}, OwnerPeriods: owners},
			Result{Access: []Access{{PersonView(subK), ViaThread}, {TeamView, ViaInfo}}, Class: "person_team"}},
		{"reply chain, Bcc'd: the parent's people", Facts{Direction: DirectionReceived, ReceivedAt: now, From: dis, To: []string{dis}, P2Bcc: true},
			Lookups{Parent: &Parent{Views: []string{PersonView(subK), PersonView(subA)}}, OwnerPeriods: owners},
			Result{Access: []Access{{PersonView(subK), ViaThread}, {PersonView(subA), ViaThread}}, Class: "person"}},
		{"reply chain to a team message stays in the team", received([]string{dis}, nil),
			Lookups{Parent: &Parent{Views: []string{TeamView}}},
			Result{Access: []Access{{TeamView, ViaThread}}, Class: "team"}},
		{"reply chain: a person without an address then gets nothing", received([]string{dis}, nil),
			Lookups{Parent: &Parent{Views: []string{PersonView(subOld)}}, OwnerPeriods: owners},
			Result{Access: []Access{{TeamView, ViaUnowned}}, Class: "team"}},
		{"addressed people win over the reply chain", received([]string{ayse}, nil),
			Lookups{Parent: &Parent{Views: []string{PersonView(subK)}}, OwnerPeriods: owners},
			Result{Access: []Access{{PersonView(subA), ViaTo}}, Class: "person"}},
		{"Outlook send from a club address", Facts{Direction: DirectionSent, ReceivedAt: now, From: kagan, To: []string{dis, ayse}}, Lookups{},
			Result{Access: []Access{{PersonView(subK), ViaFrom}}, Class: "person"}},
		{"Outlook send as info@", Facts{Direction: DirectionSent, ReceivedAt: now, From: info, To: []string{dis}}, Lookups{},
			Result{Access: []Access{{TeamView, ViaInfo}}, Class: "team"}},
		{"Outlook send from a released address", Facts{Direction: DirectionSent, ReceivedAt: now, From: eski, To: []string{dis}}, Lookups{},
			Result{Access: []Access{{TeamView, ViaUnowned}}, Hint: HintReleasedAddress, Class: "team"}},
		{"SkyMail send by a person", Facts{Direction: DirectionSent, ReceivedAt: now, From: kagan, To: []string{dis}},
			Lookups{Send: &Send{SenderSub: &k, From: kagan}},
			Result{Access: []Access{{PersonView(subK), ViaSent}}, Class: "person"}},
		{"SkyMail send as info@ by a person", Facts{Direction: DirectionSent, ReceivedAt: now, From: info, To: []string{dis}},
			Lookups{Send: &Send{SenderSub: &a, From: info}},
			Result{Access: []Access{{TeamView, ViaSent}}, Class: "team"}},
		{"SkyMail send whose sender was erased", Facts{Direction: DirectionSent, ReceivedAt: now, From: kagan, To: []string{dis}},
			Lookups{Send: &Send{From: kagan}},
			Result{Access: []Access{{TeamView, ViaUnowned}}, Class: "team"}},
		{"the delivered copy of a send to a colleague: the colleague", Facts{Direction: DirectionReceived, ReceivedAt: now, From: kagan, To: []string{ayse}}, Lookups{},
			Result{Access: []Access{{PersonView(subA), ViaTo}}, Class: "person"}},
		{"the delivered copy of info@'s own send, Bcc to a colleague: the colleague, not the team",
			Facts{Direction: DirectionReceived, ReceivedAt: now, From: kagan, To: []string{dis}, P2Bcc: true},
			Lookups{SentBcc: []string{ayse}},
			Result{Access: []Access{{PersonView(subA), ViaBcc}}, Class: "person"}},
		{"… Bcc to a colleague and info@: both",
			Facts{Direction: DirectionReceived, ReceivedAt: now, From: kagan, To: []string{dis}, P2Bcc: true},
			Lookups{SentBcc: []string{ayse, info}},
			Result{Access: []Access{{PersonView(subA), ViaBcc}, {TeamView, ViaInfo}}, Class: "person_team"}},
		{"… Bcc to info@ alone: the team",
			Facts{Direction: DirectionReceived, ReceivedAt: now, From: kagan, To: []string{dis}, P2Bcc: true},
			Lookups{SentBcc: []string{info}},
			Result{Access: []Access{{TeamView, ViaInfo}}, Class: "team"}},
		{"a sent copy's own Bcc gives nothing: its sender has it",
			Facts{Direction: DirectionSent, ReceivedAt: now, From: kagan, To: []string{dis}},
			Lookups{SentBcc: []string{ayse}},
			Result{Access: []Access{{PersonView(subK), ViaFrom}}, Class: "person"}},
		{"Outlook send by the new owner", Facts{Direction: DirectionSent, ReceivedAt: now, From: yeni, To: []string{dis}}, Lookups{},
			Result{Access: []Access{{PersonView(n), ViaFrom}}, Class: "person"}},
		// The delivered copy indexed before its sent copy (Graph lists them
		// in either order): its Bcc is unknown, the message is its sender's.
		{"a person's send come back by Bcc, its sent copy not indexed yet: the sender, not the team",
			Facts{Direction: DirectionReceived, ReceivedAt: now, From: kagan, To: []string{dis}, P2Bcc: true}, Lookups{},
			Result{Access: []Access{{PersonView(subK), ViaFrom}}, Class: "person"}},
		{"… in a conversation the team had: still the sender only",
			Facts{Direction: DirectionReceived, ReceivedAt: now, From: kagan, To: []string{dis}, P2Bcc: true},
			Lookups{Parent: &Parent{Views: []string{PersonView(subA), TeamView}}, OwnerPeriods: owners},
			Result{Access: []Access{{PersonView(subK), ViaFrom}}, Class: "person"}},
		{"… its sent copy's Bcc a released address: the sender",
			Facts{Direction: DirectionReceived, ReceivedAt: now, From: kagan, To: []string{dis}, P2Bcc: true},
			Lookups{SentBcc: []string{eski}},
			Result{Access: []Access{{PersonView(subK), ViaFrom}}, Class: "person"}},
		{"a person's send come back to a released address: the sender",
			Facts{Direction: DirectionReceived, ReceivedAt: now, From: kagan, To: []string{eski}}, Lookups{},
			Result{Access: []Access{{PersonView(subK), ViaFrom}}, Class: "person"}},
		{"info@'s own send come back by Bcc, its sent copy not indexed yet: the team",
			Facts{Direction: DirectionReceived, ReceivedAt: now, From: info, To: []string{dis}, P2Bcc: true},
			Lookups{Parent: &Parent{Views: []string{PersonView(subA)}}, OwnerPeriods: owners},
			Result{Access: []Access{{TeamView, ViaInfo}}, Class: "team"}},
		{"from an address nobody had then, by Bcc: nobody's",
			Facts{Direction: DirectionReceived, ReceivedAt: now, From: eski, To: []string{dis}, P2Bcc: true}, Lookups{},
			Result{Access: []Access{{TeamView, ViaUnowned}}, Hint: HintBcc, Class: "team"}},
		// Plus addressing: kagan.kivanc+x@ is kagan.kivanc@.
		{"To a person with a plus tag: the person", received([]string{"kagan.kivanc+abc@yildizskylab.com"}, nil), Lookups{},
			Result{Access: []Access{{PersonView(subK), ViaTo}}, Class: "person"}},
		{"To info@ with a plus tag: the team", received([]string{"info+x@yildizskylab.com"}, nil), Lookups{},
			Result{Access: []Access{{TeamView, ViaInfo}}, Class: "team"}},
		{"a plus tag in the sent copy's Bcc", Facts{Direction: DirectionReceived, ReceivedAt: now, From: kagan, To: []string{dis}, P2Bcc: true},
			Lookups{SentBcc: []string{"ayse.yilmaz+x@yildizskylab.com", "info+y@yildizskylab.com"}},
			Result{Access: []Access{{PersonView(subA), ViaBcc}, {TeamView, ViaInfo}}, Class: "person_team"}},
		{"Outlook send from a club address with a plus tag", Facts{Direction: DirectionSent, ReceivedAt: now, From: "kagan.kivanc+x@yildizskylab.com", To: []string{dis}}, Lookups{},
			Result{Access: []Access{{PersonView(subK), ViaFrom}}, Class: "person"}},
		{"a plus tag on another domain is another address", received([]string{"kagan.kivanc+x@example.com"}, nil), Lookups{},
			Result{Access: []Access{{TeamView, ViaUnowned}}, Class: "team"}},
		// The send UUID is SkyMail's only on a sent item.
		{"a received message carrying a send UUID is not SkyMail's send", received([]string{ayse}, nil),
			Lookups{Send: &Send{SenderSub: &k, From: kagan}},
			Result{Access: []Access{{PersonView(subA), ViaTo}}, Class: "person"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.l.Periods == nil {
				c.l.Periods = ps
			}
			got := Classify(info, c.f, c.l)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %+v\nwant %+v", got, c.want)
			}
		})
	}
}

// The owner when the message arrived, not today's (ticket 13): yeni was
// subOld's, then nobody's, then subNew's.
func TestClassifyUsesTheOwnerWhenTheMessageArrived(t *testing.T) {
	ps := testPeriods()
	for _, c := range []struct {
		at   time.Time
		want Result
	}{
		{day0, Result{Access: []Access{{PersonView(subOld), ViaTo}}, Class: "person"}},
		{day0.Add(2 * time.Hour), Result{Access: []Access{{TeamView, ViaUnowned}}, Hint: HintReleasedAddress, Class: "team"}},
		{day0.Add(47 * time.Hour), Result{Access: []Access{{TeamView, ViaUnowned}}, Hint: HintReleasedAddress, Class: "team"}},
		{day0.Add(48 * time.Hour), Result{Access: []Access{{PersonView(subNew), ViaTo}}, Class: "person"}},
	} {
		got := Classify(info, Facts{Direction: DirectionReceived, ReceivedAt: c.at, From: dis, To: []string{yeni}}, Lookups{Periods: ps})
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("at %s: got %+v, want %+v", c.at, got, c.want)
		}
	}
	// Before anyone had it: nobody's, no hint.
	got := Classify(info, Facts{Direction: DirectionReceived, ReceivedAt: day0.Add(-60 * 24 * time.Hour), From: dis, To: []string{yeni}}, Lookups{Periods: ps})
	if want := (Result{Access: []Access{{TeamView, ViaUnowned}}, Class: "team"}); !reflect.DeepEqual(got, want) {
		t.Fatalf("before: %+v", got)
	}
}

func TestClubAddress(t *testing.T) {
	for in, want := range map[string]string{
		"kagan.kivanc+abc@yildizskylab.com": kagan,
		"kagan.kivanc+a+b@yildizskylab.com": kagan,
		"info+x@yildizskylab.com":           info,
		kagan:                               kagan,
		"+x@yildizskylab.com":               "+x@yildizskylab.com",
		"kagan+x@example.com":               "kagan+x@example.com",
		"kagan+x@sub.yildizskylab.com":      "kagan+x@sub.yildizskylab.com",
		"":                                  "",
	} {
		if got := ClubAddress(info, in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
