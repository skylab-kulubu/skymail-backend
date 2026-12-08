package handlers

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/membership"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

// YKLister is core's list of everyone in YK (core.Client).
type YKLister interface {
	YK(ctx context.Context) ([]core.YKMember, error)
}

// WithYK lists YK with lister (core.Client; nil: the list is 503).
func (h *Addresses) WithYK(lister YKLister) *Addresses {
	h.yk = lister
	return h
}

// turkishOrder sorts names as Turkish does (Ç after C, İ after I).
var turkishOrder = collate.New(language.Turkish)

// YKWithoutAddress godoc
//
//	@Summary		YK members without an address
//	@Description	For "Adres ver" (SPEC §5: the addresses are YK's first): everyone core has in YK now (core GET /v1/members/yk, with SkyMail's service account; nothing is kept) who may be given a club address (core POST /v1/members/resolve: a Member whose account is open and who is not being erased) and holds no pending or active one. By family name, then given name (Turkish order); the same shape as GET /v1/members, in_yk true, school_email and address null. core not answering: 503 members.unavailable with Retry-After; it counts as one of the YK member's searches (429 members.rate_limited). Needs skymail:manage or skymail:addresses.
//	@Tags			Addresses
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{array}		handlers.Member
//	@Failure		401	{object}	apperrors.Problem
//	@Failure		403	{object}	apperrors.Problem
//	@Failure		429	{object}	apperrors.Problem	"members.rate_limited"
//	@Failure		503	{object}	apperrors.Problem	"members.unavailable"
//	@Router			/v1/members/yk [get]
func (h *Addresses) YKWithoutAddress(c fiber.Ctx) error {
	who, err := actor(c)
	if err != nil {
		return err
	}
	if wait := h.searches.take(who, h.now()); wait > 0 {
		return errMembersRateLimited.WithRetryAfter(wait)
	}
	if h.yk == nil || h.members == nil {
		return errMembersUnavailable.WithRetryAfter(defaultSearchRetry)
	}
	ctx, cancel := context.WithTimeout(c.Context(), searchTimeout)
	defer cancel()
	out, err := h.ykWithoutAddress(ctx)
	if err != nil {
		var refused *core.StatusError
		retry := defaultSearchRetry
		if errors.As(err, &refused) && refused.RetryAfter > 0 {
			retry = int(refused.RetryAfter / time.Second)
		}
		log.Warn().Ctx(c.Context()).Str("event", "members_yk_unavailable").Str("error", err.Error()).
			Msg("core could not list YK")
		if refused != nil && refused.Status == fiber.StatusTooManyRequests {
			return errMembersRateLimited.WithRetryAfter(retry)
		}
		return errMembersUnavailable.WithRetryAfter(retry)
	}
	noStore(c)
	return c.JSON(out)
}

func (h *Addresses) ykWithoutAddress(ctx context.Context) ([]Member, error) {
	yk, err := h.yk.YK(ctx)
	if err != nil {
		return nil, err
	}
	subs := make([]string, 0, len(yk))
	for _, m := range yk {
		if m.Enabled {
			subs = append(subs, m.Sub)
		}
	}
	held, err := h.store.Held(ctx, subs)
	if err != nil {
		return nil, err
	}
	subs = slices.DeleteFunc(subs, func(sub string) bool { _, ok := held[sub]; return ok })
	// Only who may be given one: a Member (YK at the top alone is not one),
	// open, not being erased; core says it now.
	eligible := map[string]core.Member{}
	for chunk := range slices.Chunk(subs, core.MaxResolve) {
		answers, err := h.members.Resolve(ctx, chunk)
		if err != nil {
			return nil, err
		}
		if len(answers) != len(chunk) {
			return nil, errors.New("members resolve: core did not answer about everyone asked about")
		}
		for i, a := range answers {
			if a.Sub != chunk[i] {
				return nil, errors.New("members resolve: an answer about someone else")
			}
			if membership.Of(a).Ineligible() == "" {
				eligible[a.Sub] = a
			}
		}
	}
	out := []Member{}
	for _, m := range yk {
		a, ok := eligible[m.Sub]
		if !ok {
			continue
		}
		// The names as core has them now (resolve), else as the YK list gave them.
		given, family := a.FirstName, a.LastName
		if strings.TrimSpace(given+family) == "" {
			given, family = m.FirstName, m.LastName
		}
		out = append(out, Member{
			Sub: m.Sub, GivenName: given, FamilyName: family, InYK: true,
			Name: strings.Join(strings.Fields(given+" "+family), " "),
		})
	}
	slices.SortStableFunc(out, func(a, b Member) int {
		if n := turkishOrder.CompareString(a.FamilyName, b.FamilyName); n != 0 {
			return n
		}
		if n := turkishOrder.CompareString(a.GivenName, b.GivenName); n != 0 {
			return n
		}
		return strings.Compare(a.Sub, b.Sub)
	})
	return out, nil
}
