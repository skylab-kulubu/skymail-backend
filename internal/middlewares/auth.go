// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/middlewares/auth.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

// Package middlewares holds the HTTP checks every SkyMail route sits behind.
package middlewares

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
	"github.com/skylab-kulubu/skymail-backend/internal/oidc"
)

// SkyMail's roles on its Keycloak client (SPEC §4; ADR-0076, ADR-0077).
const (
	// RoleUse is YK's (with RoleManage). It opens nothing by itself since
	// the club e-mail decision (ticket 35): the caller's active club address
	// opens "Benim postalarım", with this role or without; /v1/me lists it.
	RoleUse = "skymail:use"
	// RoleManage is "info@ / Sahipsiz" and the address list: every YK member.
	RoleManage = "skymail:manage"
	// RoleRead is DK: reads everything, writes nothing.
	RoleRead = "skymail:read"
	// RoleAddresses is the club addresses alone (YK and ADMIN): give, take
	// back, release, the release question, the Exchange steps, the leavers'
	// mail to a successor. It reads no mail: no "info@ / Sahipsiz", nobody's
	// "Benim postalarım" (as Exchange's recipient administration and mailbox
	// access are separate roles).
	RoleAddresses = "skymail:addresses"
)

// Roles are SkyMail's roles, in the order /v1/me lists them.
var Roles = []string{RoleUse, RoleManage, RoleRead, RoleAddresses}

// AudienceMissingEvent is the event of the line Authenticate writes for a
// token whose aud does not name SkyMail's client: the caller's client (azp)
// and nothing else, never the token, a subject or an address.
const AudienceMissingEvent = "v1_token_audience_missing"

// ForeignClientEvent is the event of the line Authenticate writes for a token
// whose azp is not SkyMail's own client: the caller's client and nothing else.
const ForeignClientEvent = "v1_token_foreign_client"

// Caller is who a request on /v1 comes from, as Authenticate found it.
type Caller struct {
	Subject string   `json:"sub"`
	Name    string   `json:"name,omitempty"`
	Roles   []string `json:"roles"`
	// FullName is the token's name alone (its name claim, else given_name
	// and family_name), without Name's fallback to the username (which can
	// be an e-mail address): what a message's From shows (ticket 15).
	FullName string `json:"-"`
}

const callerKey = "skymail_caller"

// CallerOf is the request's Caller; ok is false on a route Authenticate did
// not run for.
func CallerOf(c fiber.Ctx) (Caller, bool) {
	caller, ok := c.Locals(callerKey).(Caller)
	return caller, ok
}

// Auth authenticates /v1: the bearer must be an access token of the realm,
// verified locally (internal/oidc: the signature against the realm's keys,
// iss, exp, typ Bearer; no call to Keycloak per request), its aud must name
// SkyMail's client (RFC 9068 §4: a resource server takes only tokens issued
// for it; SkyMail is new, so there is no log-only phase) and its azp must be
// that same client (the API is the BFF's alone: a member's token from
// another full-scope client carries the SkyMail roles and, through
// Keycloak's audience resolve, aud skymail too). A SkyMail role is not
// needed to get in (ticket 35: any Member may have a club address, and the
// address opens "Benim postalarım"); every other route asks for its role
// (RequireAnyRole). The name and the roles are the token's claims.
type Auth struct {
	clientID string
	tokens   *oidc.Verifier
	logger   zerolog.Logger
}

// NewAuth checks tokens of the realm at realmURL (their exact iss; its keys
// at realmURL/protocol/openid-connect/certs) and reads the roles on
// clientID.
func NewAuth(clientID, realmURL string) *Auth {
	logger := log.Logger.With().Str("component", "auth").Logger()
	return &Auth{
		clientID: clientID,
		tokens: oidc.NewVerifier(oidc.Config{
			Issuer: strings.TrimRight(realmURL, "/"),
			OnKeysError: func(err error) {
				// The keys held go on answering; a token with a key not
				// held gets 503 until the realm answers again.
				logger.Error().Err(err).Str("event", KeysUnavailableEvent).Msg("the realm's signing keys could not be read")
			},
		}),
		logger: logger,
	}
}

// KeysUnavailableEvent is the event of the line written when the realm's
// signing keys (JWKS) could not be read: at most once in ten seconds.
const KeysUnavailableEvent = "v1_token_keys_unavailable"

// Authenticate is the check: 401 for a missing, refused or foreign token
// (another aud or another azp), 503 when the token's key is not held and the
// realm cannot be asked for it. A token without a SkyMail role gets in with
// no roles.
func (a *Auth) Authenticate(c fiber.Ctx) error {
	header := c.Get(fiber.HeaderAuthorization)
	if !strings.HasPrefix(header, "Bearer ") || len(header) == len("Bearer ") {
		c.Set(fiber.HeaderWWWAuthenticate, "Bearer")
		return apperrors.ErrUnauthorized
	}
	claims, err := a.tokens.Verify(c.Context(), header[len("Bearer "):])
	if errors.Is(err, oidc.ErrKeysUnavailable) {
		// The caller's token may be good; we could not check it.
		return apperrors.ErrServiceUnavailable
	}
	if err != nil {
		c.Set(fiber.HeaderWWWAuthenticate, `Bearer error="invalid_token"`)
		return apperrors.ErrUnauthorized
	}
	if !claims.HasAudience(a.clientID) {
		a.logger.Warn().Ctx(c.Context()).Str("event", AudienceMissingEvent).Str("azp", orNone(claims.AuthorizedParty)).Msg("v1 token aud does not name SkyMail")
		c.Set(fiber.HeaderWWWAuthenticate, `Bearer error="invalid_token"`)
		return apperrors.ErrUnauthorized
	}
	if claims.AuthorizedParty != a.clientID {
		a.logger.Warn().Ctx(c.Context()).Str("event", ForeignClientEvent).Str("azp", orNone(claims.AuthorizedParty)).Msg("v1 token was not issued to SkyMail's client")
		c.Set(fiber.HeaderWWWAuthenticate, `Bearer error="invalid_token"`)
		return apperrors.ErrUnauthorized
	}
	fullName := claims.FullName()
	name := fullName
	if name == "" {
		name = strings.TrimSpace(claims.String("preferred_username"))
	}
	c.Locals(callerKey, Caller{
		Subject:  claims.Subject,
		Name:     name,
		Roles:    skymailRoles(claims.ClientRoles(a.clientID)),
		FullName: fullName,
	})
	return c.Next()
}

func orNone(azp string) string {
	if azp == "" {
		return "none"
	}
	return azp
}

// KeepRoles narrows the request's caller to the roles of keep they hold (the
// pilot gate's address managers: skymail:addresses alone for the request).
func KeepRoles(c fiber.Ctx, keep ...string) {
	caller, ok := CallerOf(c)
	if !ok {
		return
	}
	roles := []string{}
	for _, role := range caller.Roles {
		if slices.Contains(keep, role) {
			roles = append(roles, role)
		}
	}
	caller.Roles = roles
	c.Locals(callerKey, caller)
}

// RequireAnyRole lets through a caller with one of roles; 403 otherwise.
func RequireAnyRole(roles ...string) fiber.Handler {
	return func(c fiber.Ctx) error {
		caller, ok := CallerOf(c)
		if !ok {
			return apperrors.ErrForbidden
		}
		for _, role := range roles {
			if slices.Contains(caller.Roles, role) {
				return c.Next()
			}
		}
		return apperrors.ErrForbidden
	}
}

// skymailRoles keeps SkyMail's own roles, in Roles' order, each once.
func skymailRoles(granted []string) []string {
	roles := []string{}
	for _, role := range Roles {
		if slices.Contains(granted, role) {
			roles = append(roles, role)
		}
	}
	return roles
}

// IssuerMismatchEvent is the event of the error line written when the
// realm's discovery document names another issuer than KEYCLOAK_REALM_URL:
// every token would be refused, and the task is kept not ready.
const IssuerMismatchEvent = "v1_token_issuer_mismatch"

// IssuerUncheckedEvent is the event of the line written while the realm's
// discovery document cannot be read (the check is asked again, from a second
// up to a minute apart); the task stays ready meanwhile.
const IssuerUncheckedEvent = "v1_token_issuer_unchecked"

// StartIssuerCheck compares realmURL with the issuer the realm's discovery
// document names (OpenID Connect Discovery 1.0 §4.3), in the background until
// the realm answers or ctx ends, and returns readiness's gate: nil until a
// mismatch, the mismatch after (health.Options.Gate). A realm that is down at
// start blocks nothing.
func StartIssuerCheck(ctx context.Context, realmURL string) func() error {
	check := oidc.NewIssuerCheck(oidc.Config{Issuer: strings.TrimRight(realmURL, "/")})
	logger := log.Logger.With().Str("component", "auth").Logger()
	go check.Run(ctx, func(err error) {
		if errors.Is(err, oidc.ErrIssuerMismatch) {
			logger.Error().Err(err).Str("event", IssuerMismatchEvent).
				Msg("KEYCLOAK_REALM_URL is not the realm's issuer: every token would be refused; the task is not ready")
			return
		}
		logger.Warn().Err(err).Str("event", IssuerUncheckedEvent).Msg("the realm's discovery document could not be read; asked again")
	})
	return check.Err
}
