package reader

import (
	"slices"
	"strings"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
)

// The views a message is seen in (SPEC §6.4): a person's "Benim
// postalarım", or the team's "info@ / Sahipsiz".
const TeamView = "team"

// PersonView is the view of the person whose Keycloak subject is sub.
func PersonView(sub string) string { return "person:" + sub }

// Why a view sees a message (the access row's via; SPEC §6.2).
const (
	ViaSent     = "sent"     // SkyMail sent it (its send UUID)
	ViaFrom     = "from"     // sent from a club address in Outlook
	ViaTo       = "to"       // the view's address is in To
	ViaCc       = "cc"       // … in Cc
	ViaBcc      = "bcc"      // … a Bcc of a message sent from info@ itself
	ViaThread   = "thread"   // a reply to a message the view had
	ViaInfo     = "info"     // info@ was a recipient, or it was sent as info@
	ViaUnowned  = "unowned"  // nobody's: a Bcc, a released address, no address
	ViaAssigned = "assigned" // YK gave it to someone (ticket 18)
)

// Hints shown in the team view (SPEC §8).
const (
	HintBcc             = "bcc"              // info@ was a Bcc (D3)
	HintReleasedAddress = "released_address" // it came to an address nobody had then
)

// Directions of an item.
const (
	DirectionReceived = "received"
	DirectionSent     = "sent"
)

// Access is one view of a message and why.
type Access struct {
	View string
	Via  string
}

// Facts are what classification reads of a message.
type Facts struct {
	Direction  string
	ReceivedAt time.Time
	// Lower-case addresses.
	From   string
	To, Cc []string
	// P2Bcc: the mailbox was a Bcc recipient (its only trace, D3).
	P2Bcc bool
}

// Send is SkyMail's record of a send whose UUID the message carries.
type Send struct {
	// SenderSub is nil after the sender's account erasure.
	SenderSub *string
	From      string
}

// Parent is the known message a reply points at (In-Reply-To, then
// References): the views that had it.
type Parent struct {
	Views []string
}

// Lookups are what classification needs from the database.
type Lookups struct {
	// Send is the send the message's UUID names, nil when none does.
	Send *Send
	// Periods are the stretches of the club addresses in From, To and Cc.
	Periods map[string][]addresses.Period
	// Parent is the known message it replies to, nil when there is none.
	Parent *Parent
	// OwnerPeriods are the stretches the people of Parent's views had an
	// address for, by subject.
	OwnerPeriods map[string][]addresses.Period
	// SentBcc are the Bcc addresses (lower-case) of the sent copy of the
	// same message, when info@ sent it (as itself or a club address): the
	// delivered copy names them nowhere (D3), the sent copy does.
	SentBcc []string
}

// Result is a message's classification: who sees it, the team view's hint,
// and the class (person, team or person_team).
type Result struct {
	Access []Access
	Hint   string
	Class  string
}

// Classify applies SPEC §6.2 in order to a message of mailbox (info@), using
// the owner each address had when the message arrived (f.ReceivedAt), never
// today's: mail that came while an address was pending, released,
// quarantined or another person's stays where it fell. Addresses on the
// mailbox's domain are compared without their plus tag (ClubAddress).
//
//  1. SkyMail sent it (a sent item with its send UUID): the sender's view,
//     or the team's when it went from info@.
//  2. A sent item (Sent Items) from a club address that was active then: its
//     owner's view. Of a sent item no recipient gets anything: whoever of
//     them is the mailbox gets the delivered copy.
//  3. A received message with active club addresses in To or Cc, or in the
//     Bcc of its own sent copy (a message info@ sent to itself): each
//     owner's view. Otherwise, unless info@ is a recipient, the mailbox's
//     own send come back (from a club address active then, or from info@):
//     its sender's view, as its sent copy's (2, 6). Graph lists the two
//     copies in either order, and a delivered copy indexed before its sent
//     copy knows no Bcc: a person's message never falls to the team for it.
//  4. A reply to a known message: each view that had it, a person only
//     while they had an address.
//  5. A club address in To or Cc that nobody had then but someone had
//     before (released, available): the team, "released address".
//  6. info@ in To or Cc, or a sent item from info@: the team.
//  7. Otherwise (a Bcc among them) the team, "Bcc" when P2-Type says so.
//
// Steps 3 and 4 add the team too when info@ is in To or Cc: a message to a
// person and to info@ is seen in both.
func Classify(mailbox string, f Facts, l Lookups) Result {
	mailbox = strings.ToLower(mailbox)
	club := func(list []string) []string {
		out := make([]string, len(list))
		for i, a := range list {
			out[i] = ClubAddress(mailbox, a)
		}
		return out
	}
	f.From = ClubAddress(mailbox, f.From)
	f.To, f.Cc, l.SentBcc = club(f.To), club(f.Cc), club(l.SentBcc)
	var r Result
	add := func(view, via string) {
		for _, a := range r.Access {
			if a.View == view {
				return
			}
		}
		r.Access = append(r.Access, Access{View: view, Via: via})
	}
	recipients := slices.Concat(f.To, f.Cc)
	toInfo := slices.Contains(recipients, mailbox) || (f.Direction == DirectionReceived && slices.Contains(l.SentBcc, mailbox))
	finish := func() Result {
		person, team := false, false
		for _, a := range r.Access {
			if a.View == TeamView {
				team = true
			} else {
				person = true
			}
		}
		switch {
		case person && team:
			r.Class = "person_team"
		case person:
			r.Class = "person"
		default:
			r.Class = "team"
		}
		return r
	}

	// 1. SkyMail's own send.
	if s := l.Send; s != nil && f.Direction == DirectionSent {
		switch {
		case strings.EqualFold(s.From, mailbox):
			add(TeamView, ViaSent)
		case s.SenderSub != nil:
			add(PersonView(*s.SenderSub), ViaSent)
		default:
			add(TeamView, ViaUnowned)
		}
		return finish()
	}

	if f.Direction == DirectionSent {
		// 2. Outlook, from a club address.
		if owner, ok := ownerAt(l.Periods[f.From], f.ReceivedAt); ok {
			add(PersonView(owner), ViaFrom)
			return finish()
		}
		// 6. Outlook, as info@.
		if f.From == mailbox {
			add(TeamView, ViaInfo)
			return finish()
		}
		add(TeamView, ViaUnowned)
		if releasedAt(l.Periods[f.From], f.ReceivedAt) {
			r.Hint = HintReleasedAddress
		}
		return finish()
	}

	// 3. Active club addresses in To, then Cc, then the sent copy's Bcc.
	for _, list := range []struct {
		addresses []string
		via       string
	}{{f.To, ViaTo}, {f.Cc, ViaCc}, {l.SentBcc, ViaBcc}} {
		for _, a := range list.addresses {
			if owner, ok := ownerAt(l.Periods[a], f.ReceivedAt); ok {
				add(PersonView(owner), list.via)
			}
		}
	}
	if len(r.Access) > 0 {
		if toInfo {
			add(TeamView, ViaInfo)
		}
		return finish()
	}

	// 3, the sender: the mailbox's own send come back without reaching
	// anyone above (a Bcc, a released address). Only info@'s mailbox sends
	// as a club address, so it is its sender's.
	if !toInfo {
		if owner, ok := ownerAt(l.Periods[f.From], f.ReceivedAt); ok {
			add(PersonView(owner), ViaFrom)
			return finish()
		}
		if f.From == mailbox {
			add(TeamView, ViaInfo)
			return finish()
		}
	}

	// 4. The conversation of a known message.
	if l.Parent != nil {
		for _, view := range l.Parent.Views {
			if view == TeamView {
				add(TeamView, ViaThread)
				continue
			}
			sub := strings.TrimPrefix(view, "person:")
			if hadAddressAt(l.OwnerPeriods[sub], f.ReceivedAt) {
				add(view, ViaThread)
			}
		}
		if len(r.Access) > 0 {
			if toInfo {
				add(TeamView, ViaInfo)
			}
			return finish()
		}
	}

	// 5. An address nobody had then, that someone had before.
	for _, a := range recipients {
		if releasedAt(l.Periods[a], f.ReceivedAt) {
			add(TeamView, ViaUnowned)
			r.Hint = HintReleasedAddress
			return finish()
		}
	}

	// 6. info@.
	if toInfo {
		add(TeamView, ViaInfo)
		return finish()
	}

	// 7. Nobody's.
	add(TeamView, ViaUnowned)
	if f.P2Bcc {
		r.Hint = HintBcc
	}
	return finish()
}

// ClubAddress is a lower-case address as classification compares it: on
// the mailbox's domain, its local part up to the first '+' (plus
// addressing delivers kagan.kivanc+x@ to kagan.kivanc@'s mailbox); any
// other address as it is. What the index stores is not changed.
func ClubAddress(mailbox, address string) string {
	_, domain, _ := strings.Cut(mailbox, "@")
	at := strings.LastIndexByte(address, '@')
	if at < 0 || address[at+1:] != domain {
		return address
	}
	if local, _, tagged := strings.Cut(address[:at], "+"); tagged && local != "" {
		return local + address[at:]
	}
	return address
}

// ownerAt is who had the address at t, if anyone.
func ownerAt(periods []addresses.Period, t time.Time) (string, bool) {
	for _, p := range periods {
		if p.Covers(t) && p.OwnerSub != nil {
			return *p.OwnerSub, true
		}
	}
	return "", false
}

// releasedAt says the address was nobody's at t but had been someone's.
func releasedAt(periods []addresses.Period, t time.Time) bool {
	before := false
	for _, p := range periods {
		if p.Covers(t) {
			return false
		}
		if p.Until != nil && !p.Until.After(t) {
			before = true
		}
	}
	return before
}

// hadAddressAt says the person had an address at t.
func hadAddressAt(periods []addresses.Period, t time.Time) bool {
	for _, p := range periods {
		if p.Covers(t) {
			return true
		}
	}
	return false
}
