package handlers

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
)

// The member search's bounds, core's (docs/club-members.md, "Which Members
// a name finds"): a word of at least minMemberQuery letters or digits, at
// most maxMemberQuery characters in all, 1 to core.MaxSearch people.
const (
	minMemberQuery       = 2
	maxMemberQuery       = 64
	defaultMemberResults = 10
	// searchTimeout bounds what a YK member waits for core.
	searchTimeout = 5 * time.Second
	// defaultSearchRetry is the Retry-After of a search core did not
	// answer and gave none of its own.
	defaultSearchRetry = 30
	// SearchesPerMinute is each YK member's searches a minute, in each
	// task: core's budget (60 a minute for all of SkyMail's questions)
	// stays for the assignments and the hourly check.
	SearchesPerMinute = 20
)

// searchBudget counts each person's searches in the minute they started:
// a fixed window per person, in memory.
type searchBudget struct {
	mu      sync.Mutex
	windows map[string]searchWindow
}

type searchWindow struct {
	start time.Time
	count int
}

// take spends one of sub's searches at now: 0 when there was one left,
// else the seconds until the window ends (the Retry-After).
func (b *searchBudget) take(sub string, now time.Time) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.windows == nil {
		b.windows = map[string]searchWindow{}
	}
	for who, w := range b.windows {
		if now.Sub(w.start) >= time.Minute {
			delete(b.windows, who)
		}
	}
	w, ok := b.windows[sub]
	if !ok {
		w = searchWindow{start: now}
	}
	if w.count >= SearchesPerMinute {
		wait := time.Minute - now.Sub(w.start)
		return max(1, int((wait+time.Second-1)/time.Second))
	}
	w.count++
	b.windows[sub] = w
	return 0
}

var (
	errBadMemberSearch = apperrors.New("members.bad_query",
		"q is at most 64 characters with a word of at least 2 letters or digits; limit is 1 to 20.", fiber.StatusBadRequest)
	errMembersUnavailable = apperrors.New("members.unavailable",
		"The Members could not be searched in core. Try again later.", fiber.StatusServiceUnavailable)
	errMembersRateLimited = apperrors.New("members.rate_limited",
		"Too many searches for now. Try again after Retry-After.", fiber.StatusTooManyRequests)
)

// MemberSearcher is core's search of the Members by name (core.Client).
type MemberSearcher interface {
	Search(ctx context.Context, q string, limit int) ([]core.Found, error)
}

// WithSearch searches the Members with searcher (core.Client; nil: the
// search is 503).
func (h *Addresses) WithSearch(searcher MemberSearcher) *Addresses {
	h.search = searcher
	return h
}

// WithNames puts the owners' names on the address list from names
// (core.Names); without it the list comes without them.
func (h *Addresses) WithNames(names NameSource) *Addresses {
	h.names = names
	return h
}

// Member is a Member a search found: whom YK may give an address.
type Member struct {
	Sub string `json:"sub" example:"6f1c2b0e-8a52-4a3e-9d0e-1f2a3b4c5d6e"`
	// The names as core has them: POST /v1/addresses/suggestions takes them
	// as they are.
	GivenName  string `json:"given_name" example:"Kağan"`
	FamilyName string `json:"family_name" example:"Kıvanç"`
	// "Ad Soyad".
	Name string `json:"name" example:"Kağan Kıvanç"`
	// Whether core says they are in YK now.
	InYK bool `json:"in_yk"`
	// Their school e-mail masked by core (the first letter and the domain),
	// to tell two people of the same name apart; null when core holds none.
	SchoolEmail *string `json:"school_email" example:"k***@std.yildiz.edu.tr"`
	// Their pending or active club address, if they have one (a second is
	// refused: 409 address.owner_has_address); null otherwise.
	Address      *string `json:"address" example:"kagan.kivanc@yildizskylab.com"`
	AddressState *string `json:"address_state" enums:"pending,active"`
}

// memberQueryOK reports whether q is a search core takes: at most
// maxMemberQuery characters, a word (letters and digits) of at least
// minMemberQuery.
func memberQueryOK(q string) bool {
	if utf8.RuneCountInString(q) > maxMemberQuery {
		return false
	}
	for _, word := range strings.FieldsFunc(q, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if utf8.RuneCountInString(word) >= minMemberQuery {
			return true
		}
	}
	return false
}

// Members godoc
//
//	@Summary		Search the Members by name
//	@Description	For choosing whom to give a club address (ticket 25): the enabled Members (anyone in UYELER whose account is open, in YK or not) whose given and family names hold every word of q, asked of core now with SkyMail's service account (core GET /v1/members, permission members:read; nothing is kept). By family name, then given name; at most limit (1–20, default 10). Only the names are searched, with or without the Turkish letters ("kivanc" finds "Kıvanç"; a person core has no row for yet only as written). Each says whether core has them in YK, their school e-mail masked by core (k***@std.yildiz.edu.tr, to tell two people of the same name apart; null when core holds none) and their pending or active club address, if any. q: at most 64 characters with a word of at least 2 letters or digits (400 members.bad_query). core not answering: 503 members.unavailable with Retry-After; too many searches: 429 members.rate_limited with Retry-After (each caller, YK or ADMIN, 20 a minute, so core's budget stays for the assignments; core's own 429 too). Wait at least 300 ms after the last key and 2 characters before searching. The search is not logged, only how many were found. Needs skymail:manage or skymail:addresses.
//	@Tags			Addresses
//	@Produce		json
//	@Security		BearerAuth
//	@Param			q		query		string	true	"Part of the name"	example(Kağan)
//	@Param			limit	query		int		false	"1 to 20"			default(10)
//	@Success		200		{array}		handlers.Member
//	@Failure		400		{object}	apperrors.Problem	"members.bad_query"
//	@Failure		401		{object}	apperrors.Problem
//	@Failure		403		{object}	apperrors.Problem
//	@Failure		429		{object}	apperrors.Problem	"members.rate_limited"
//	@Failure		503		{object}	apperrors.Problem	"members.unavailable"
//	@Router			/v1/members [get]
func (h *Addresses) Members(c fiber.Ctx) error {
	q := strings.TrimSpace(c.Query("q"))
	limit := defaultMemberResults
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || strconv.Itoa(n) != raw || n < 1 || n > core.MaxSearch {
			return errBadMemberSearch
		}
		limit = n
	}
	if !memberQueryOK(q) {
		return errBadMemberSearch
	}
	who, err := actor(c)
	if err != nil {
		return err
	}
	if wait := h.searches.take(who, h.now()); wait > 0 {
		return errMembersRateLimited.WithRetryAfter(wait)
	}
	if h.search == nil {
		return errMembersUnavailable.WithRetryAfter(defaultSearchRetry)
	}
	ctx, cancel := context.WithTimeout(c.Context(), searchTimeout)
	defer cancel()
	found, err := h.search.Search(ctx, q, limit)
	if err != nil {
		var refused *core.StatusError
		retry := defaultSearchRetry
		if errors.As(err, &refused) && refused.RetryAfter > 0 {
			retry = int(refused.RetryAfter / time.Second)
		}
		// The line names nobody and not the search: core's errors carry
		// a status and a code.
		log.Warn().Ctx(c.Context()).Str("event", "members_search_unavailable").Str("error", err.Error()).
			Msg("core could not search the Members")
		switch {
		case refused != nil && refused.Status == fiber.StatusTooManyRequests:
			return errMembersRateLimited.WithRetryAfter(retry)
		case refused != nil && refused.Status == fiber.StatusBadRequest:
			return errBadMemberSearch
		}
		return errMembersUnavailable.WithRetryAfter(retry)
	}
	out := make([]Member, 0, len(found))
	subs := make([]string, 0, len(found))
	for _, f := range found {
		m := Member{
			Sub: f.Sub, GivenName: f.FirstName, FamilyName: f.LastName, InYK: f.YK,
			Name: strings.Join(strings.Fields(f.FirstName+" "+f.LastName), " "),
		}
		if f.SchoolEmail != "" {
			school := f.SchoolEmail
			m.SchoolEmail = &school
		}
		out = append(out, m)
		subs = append(subs, f.Sub)
	}
	held, err := h.store.Held(c.Context(), subs)
	if err != nil {
		return err
	}
	for i := range out {
		if a, ok := held[out[i].Sub]; ok {
			address, state := a.Address, a.State
			out[i].Address, out[i].AddressState = &address, &state
		}
	}
	noStore(c)
	return c.JSON(out)
}

// ownerNames puts on list the names of the owners core gives (a Member or
// YK it is not erasing): never an error, an owner core gives none, or
// every owner while core does not answer, comes without one.
func (h *Addresses) ownerNames(ctx context.Context, list []addresses.Address) {
	if h.names == nil {
		return
	}
	var subs []string
	for _, a := range list {
		if a.OwnerSub != nil && *a.OwnerSub != addresses.ErasedOwner {
			subs = append(subs, *a.OwnerSub)
		}
	}
	if len(subs) == 0 {
		return
	}
	names := h.names.Of(ctx, subs)
	for i := range list {
		if list[i].OwnerSub != nil {
			list[i].OwnerName = names[*list[i].OwnerSub]
		}
	}
}
