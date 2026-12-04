// Package addresses keeps who uses which club address: ad.soyad@yildizskylab.com,
// an alias of the info@ mailbox in Exchange (SPEC §5, ADR-0100 decision 3).
package addresses

import (
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/gofiber/fiber/v3"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"golang.org/x/text/unicode/norm"
)

// Domain is the club's mail domain; every club address is on it.
const Domain = "yildizskylab.com"

// Mailbox is the one Exchange mailbox every club address is an alias of.
const Mailbox = "info@" + Domain

// The states of an address (SPEC §5).
const (
	// StatePending: YK assigned it; it is not yet an alias in Exchange.
	StatePending = "pending"
	// StateActive: an alias in Exchange, a YK member confirmed it.
	StateActive = "active"
	// StateReleased: YK let it go, its owner left UYELER or their account
	// is gone. The alias stays in Exchange, mail to it is unowned, and only
	// the same person may take it until the quarantine ends. Leaving YK does
	// not release it: YK is asked (ReleaseQuestion).
	StateReleased = "released"
	// StateAvailable: the quarantine is over; anyone may be given it.
	StateAvailable = "available"
	// StateRemoved: YK had the alias taken off Exchange; mail to it bounces.
	StateRemoved = "removed"
)

// States are every state, in the order they usually come.
var States = []string{StatePending, StateActive, StateReleased, StateAvailable, StateRemoved}

// ErasedOwner is core's Silinmiş kullanıcı placeholder subject (core
// user.DeletedSubject): the owner of a row whose person's account was
// erased. It is nobody, so nobody takes back the address it holds in
// quarantine, and core answers found: false for it.
const ErasedOwner = "00000000-0000-4000-8000-000000000000"

// QuarantineEnd is when the quarantine of an address released at t ends: 12
// months on, nobody else may be given it before.
func QuarantineEnd(t time.Time) time.Time {
	return t.AddDate(1, 0, 0)
}

// maxLocalPart is RFC 5321's limit on the part before the @.
const maxLocalPart = 64

// Reserved are the club's function names, and the mailboxes the tenant has
// (bildirim, kvkk): never a person's address (SPEC §5, ADR-0100 decision 2).
var Reserved = []string{
	"info", "admin", "administrator", "postmaster", "abuse", "hostmaster", "webmaster",
	"noreply", "no-reply", "security", "hesap", "bilgi", "skylab", "duyuru", "yk", "dk",
	"iletisim", "destek", "privacy", "mail", "bildirim", "kvkk",
}

var localPart = regexp.MustCompile(`^[a-z0-9]+([.-][a-z0-9]+)*$`)

var (
	// ErrInvalid is an address SkyMail does not give: not lower-case
	// letters, digits, dots and hyphens on the club's domain.
	ErrInvalid = apperrors.New("address.invalid",
		"A club address is lower-case letters, digits, dots and hyphens (no dot or hyphen at either end or twice in a row), at most 64 before the @, on yildizskylab.com.", fiber.StatusBadRequest)
	// ErrReserved is one of the club's function names.
	ErrReserved = apperrors.New("address.reserved",
		"The address is one of the club's function addresses and is not given to a person.", fiber.StatusBadRequest)
	// ErrNotFound: SkyMail has no such address.
	ErrNotFound = apperrors.New("address.not_found", "SkyMail has no such address.", fiber.StatusNotFound)
	// ErrNotAssigned: the caller has no pending or active address.
	ErrNotAssigned = apperrors.New("address.not_assigned", "Adresin henüz atanmadı.", fiber.StatusNotFound)
	// ErrTaken: the address is someone's (pending or active).
	ErrTaken = apperrors.New("address.taken", "The address is already assigned.", fiber.StatusConflict)
	// ErrQuarantined: the address was released less than 12 months ago and
	// is kept for the person who had it.
	ErrQuarantined = apperrors.New("address.quarantined",
		"The address was released less than 12 months ago; only the person who had it may take it back until quarantine_until.", fiber.StatusConflict)
	// ErrOwnerHasAddress: the person already has a pending or active address.
	ErrOwnerHasAddress = apperrors.New("address.owner_has_address",
		"The person already has a pending or active address; release or cancel it first.", fiber.StatusConflict)
	// ErrWrongState: the step does not apply to the address's state.
	ErrWrongState = apperrors.New("address.wrong_state",
		"The step does not apply to the address in its current state.", fiber.StatusConflict)
	// ErrNotAMember: the person is not a Member with an open account (core):
	// params.reason says why.
	ErrNotAMember = apperrors.New("address.not_a_member",
		"A club address is given to a Member (in UYELER) whose account is open.", fiber.StatusUnprocessableEntity)
	// ErrMembershipUnavailable: core could not say whether the person is a
	// Member; nothing was assigned.
	ErrMembershipUnavailable = apperrors.New("address.membership_unavailable",
		"Whether the person is a Member could not be read from core; nothing was assigned. Try again later.", fiber.StatusServiceUnavailable)
	// ErrNoReleaseQuestion: the address has no open question to answer.
	ErrNoReleaseQuestion = apperrors.New("address.no_release_question",
		"The address has no open question.", fiber.StatusConflict)
)

// Membership is what core says of a person (core docs/club-members.md,
// POST /v1/members/resolve).
type Membership struct {
	// Found false: the account is gone (erased, unknown, a service account).
	Found bool
	// Erasing: core is erasing the person; Member, YK and Enabled are false.
	Erasing bool
	// Member: in UYELER's tree. YK: in a YK root's tree.
	Member, YK bool
	// Enabled: the account may sign in.
	Enabled bool
}

// Why a person may not be given an address (ErrNotAMember's
// params.reason).
const (
	ReasonAccountGone = "account_gone"
	ReasonErasing     = "erasing"
	ReasonNotAMember  = "not_a_member"
	ReasonDisabled    = "disabled"
)

// Ineligible is why m may not be given a club address (ticket 35: a Member
// whose account is open and who is not being erased), "" when they may.
func (m Membership) Ineligible() string {
	switch {
	case !m.Found:
		return ReasonAccountGone
	case m.Erasing:
		return ReasonErasing
	case !m.Member:
		return ReasonNotAMember
	case !m.Enabled:
		return ReasonDisabled
	}
	return ""
}

// Normalize is raw as SkyMail stores it: trimmed and lower-case. It is valid
// when Validate accepts it.
func Normalize(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// Validate says whether address (normalized) may be a person's club address.
func Validate(address string) error {
	local, domain, ok := strings.Cut(address, "@")
	if !ok || domain != Domain || len(local) > maxLocalPart || !localPart.MatchString(local) {
		return ErrInvalid
	}
	if slices.Contains(Reserved, local) {
		return ErrReserved
	}
	return nil
}

// Address is one row of the mapping as the API serves it.
type Address struct {
	Address string `json:"address" example:"kagan.kivanc@yildizskylab.com"`
	// The Keycloak subject of the person it is (or last was) assigned to;
	// ErasedOwner (Silinmiş kullanıcı) after that person's account erasure.
	OwnerSub *string `json:"owner_sub" example:"6f1c2b0e-8a52-4a3e-9d0e-1f2a3b4c5d6e"`
	// The owner's name ("Ad Soyad") as core gives it now, on GET
	// /v1/addresses only: never stored, left out when core gives none (a
	// person being erased, erased or no longer a Member, or core not
	// answering).
	OwnerName string `json:"owner_name,omitempty" example:"Kağan Kıvanç"`
	State     string `json:"state" enums:"pending,active,released,available,removed"`
	// The YK member who assigned it last, and when.
	AssignedBy string    `json:"assigned_by"`
	AssignedAt time.Time `json:"assigned_at"`
	// When a YK member said the alias was added in Exchange.
	ExchangeConfirmedAt *time.Time `json:"exchange_confirmed_at"`
	// When it was released, and until when nobody else may be given it.
	ReleasedAt      *time.Time `json:"released_at"`
	QuarantineUntil *time.Time `json:"quarantine_until"`
	// When and by whom YK asked for the alias to be taken off Exchange;
	// the exchange plan lists it until confirm-removed.
	RemovalRequestedAt *time.Time `json:"removal_requested_at"`
	RemovalRequestedBy *string    `json:"removal_requested_by"`
	// When a YK member said the alias was taken off Exchange.
	RemovedAt *time.Time `json:"removed_at"`
	// Pending or active: whether core last said the owner is in YK (the
	// Adresler list's "YK'da değil" is false); null when core was not asked
	// yet, and for the other states.
	InYK *bool `json:"in_yk"`
	// Pending or active: core is erasing the owner. The address is kept
	// until the account deletion releases it.
	OwnerErasing bool `json:"owner_erasing"`
	// When core last said what in_yk and owner_erasing say.
	OwnerCheckedAt *time.Time `json:"owner_checked_at"`
	// The open "X YK'dan çıktı, kulüp adresi bırakılsın mı?" question; null
	// when there is none.
	ReleaseQuestion *ReleaseQuestion `json:"release_question"`
	// Active: how far it is written to the owner's account as their Club
	// e-mail (the Adresler screen's "Hesaba yazılıyor", "Hesaba yazılamadı:
	// adres başka bir hesapta"); null for the other states, and while the
	// sync does not write (SKYMAIL_CLUB_EMAIL_SYNC off or dry-run).
	AccountSync *AccountSync `json:"account_sync"`
	// The address's last Exchange command (EXCHANGE_ALIAS_MODE=auto; null
	// in manual mode, and when it has none): on its way, done, failed for
	// good with its reason ("Exchange'e eklenemedi: …"; POST
	// …/exchange-retry), or expired.
	Exchange *Exchange `json:"exchange"`
}

// ReleaseQuestion is YK's open question about an active address whose
// owner left YK: release it or keep it (POST
// /v1/addresses/{address}/release-question).
type ReleaseQuestion struct {
	ID       int64     `json:"id"`
	OpenedAt time.Time `json:"opened_at"`
}

// assignment is what giving the address in row to owner at now makes of it:
// the state it takes, or the reason it cannot be given. row is nil for an
// address SkyMail has never had.
//
//   - none, or removed: pending (the alias must be added in Exchange).
//   - released or available: active, since the alias is still in Exchange;
//     pending when YK asked for it to be taken off (it may be gone).
//   - pending or active: taken.
//   - released or removed with a quarantine still running: only the person
//     who had it.
func assignment(row *Address, owner string, now time.Time) (string, error) {
	if row == nil {
		return StatePending, nil
	}
	switch row.State {
	case StatePending, StateActive:
		return "", ErrTaken
	case StateReleased, StateRemoved:
		sameOwner := row.OwnerSub != nil && *row.OwnerSub == owner
		if row.QuarantineUntil != nil && now.Before(*row.QuarantineUntil) && !sameOwner {
			return "", ErrQuarantined.WithParams(map[string]any{"quarantine_until": row.QuarantineUntil.UTC()})
		}
	}
	if row.State == StateRemoved || row.RemovalRequestedAt != nil {
		return StatePending, nil
	}
	return StateActive, nil
}

// Suggestions are the addresses a person called given and family is usually
// given, best first: every name joined by dots (SPEC §5, "parçalar arasında
// nokta"), the first given name with the last family name, and the given and
// family names each run together. Turkish letters fold to ASCII (ç→c, ğ→g,
// ı→i, İ→i, ö→o, ş→s, ü→u), other accents are dropped, and so is anything
// that is not a letter or a digit. A name that folds to nothing gives none;
// an invalid or reserved address is left out. Whether one is free is the
// store's question.
func Suggestions(given, family string) []string {
	g, f := nameParts(given), nameParts(family)
	if len(g) == 0 || len(f) == 0 {
		return nil
	}
	locals := []string{
		strings.Join(append(slices.Clone(g), f...), "."),
		g[0] + "." + f[len(f)-1],
		strings.Join(g, "") + "." + strings.Join(f, ""),
	}
	var out []string
	for _, local := range locals {
		address := local + "@" + Domain
		if Validate(address) == nil && !slices.Contains(out, address) {
			out = append(out, address)
		}
	}
	return out
}

var turkishFold = strings.NewReplacer(
	"ç", "c", "Ç", "c", "ğ", "g", "Ğ", "g", "ı", "i", "I", "i", "İ", "i",
	"ö", "o", "Ö", "o", "ş", "s", "Ş", "s", "ü", "u", "Ü", "u",
)

// nameParts is a name folded to ASCII and cut into its words: spaces and
// hyphens part words, other punctuation (an apostrophe) is dropped.
func nameParts(name string) []string {
	folded := norm.NFD.String(turkishFold.Replace(name))
	var parts []string
	var word strings.Builder
	flush := func() {
		if word.Len() > 0 {
			parts = append(parts, word.String())
			word.Reset()
		}
	}
	for _, r := range folded {
		switch {
		case unicode.Is(unicode.Mn, r):
		case r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			word.WriteRune(unicode.ToLower(r))
		case unicode.IsSpace(r) || r == '-':
			flush()
		}
	}
	flush()
	return parts
}
