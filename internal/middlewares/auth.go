// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/middlewares/auth.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

// Package middlewares holds the HTTP checks every SkyMail route sits behind.
package middlewares

import (
	"slices"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/client"
	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/apperrors"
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
)

// Roles are SkyMail's roles, in the order /v1/me lists them.
var Roles = []string{RoleUse, RoleManage, RoleRead}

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
	// FullName is the token's name claim alone, without Name's fallback to
	// the username (which can be an e-mail address): what a message's From
	// shows (ticket 15).
	FullName string `json:"-"`
}

const callerKey = "skymail_caller"

// CallerOf is the request's Caller; ok is false on a route Authenticate did
// not run for.
func CallerOf(c fiber.Ctx) (Caller, bool) {
	caller, ok := c.Locals(callerKey).(Caller)
	return caller, ok
}

// Auth authenticates /v1: Keycloak's userinfo must accept the bearer (it is
// live and the realm's), its aud must name SkyMail's client (RFC 9068 §4: a
// resource server takes only tokens issued for it; SkyMail is new, so there
// is no log-only phase) and its azp must be that same client (the API is the
// BFF's alone: a member's token from another full-scope client carries the
// SkyMail roles and, through Keycloak's audience resolve, aud skymail too).
// A SkyMail role is not needed to get in (ticket 35: any Member may have a
// club address, and the address opens "Benim postalarım"); every other
// route asks for its role (RequireAnyRole).
type Auth struct {
	clientID string
	realmURL string
	client   *client.Client
	logger   zerolog.Logger
}

// UserinfoTimeout bounds one userinfo call: a Keycloak that hangs answers the
// caller 503 instead of holding the request.
const UserinfoTimeout = 5 * time.Second

// NewAuth checks tokens against realmURL and reads the roles on clientID.
func NewAuth(clientID, realmURL string) *Auth {
	return &Auth{
		clientID: clientID,
		realmURL: strings.TrimRight(realmURL, "/"),
		client:   client.New().SetTimeout(UserinfoTimeout),
		logger:   log.Logger.With().Str("service", "auth").Logger(),
	}
}

type userInfo struct {
	Subject           string `json:"sub"`
	Name              string `json:"name"`
	PreferredUsername string `json:"preferred_username"`
}

// Authenticate is the check: 401 for a missing, refused or foreign token
// (another aud or another azp), 503 when Keycloak cannot be asked. A token
// without a SkyMail role gets in with no roles.
func (a *Auth) Authenticate(c fiber.Ctx) error {
	header := c.Get(fiber.HeaderAuthorization)
	if !strings.HasPrefix(header, "Bearer ") || len(header) == len("Bearer ") {
		c.Set(fiber.HeaderWWWAuthenticate, "Bearer")
		return apperrors.ErrUnauthorized
	}
	token := header[len("Bearer "):]
	info, err := a.userinfo(token)
	if err != nil {
		return err
	}
	claims := jwt.MapClaims{}
	// Keycloak's userinfo has just checked the signature, issuer and expiry;
	// the claims are read, not verified again.
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		c.Set(fiber.HeaderWWWAuthenticate, `Bearer error="invalid_token"`)
		return apperrors.ErrUnauthorized
	}
	if sub, _ := claims["sub"].(string); sub != info.Subject {
		c.Set(fiber.HeaderWWWAuthenticate, `Bearer error="invalid_token"`)
		return apperrors.ErrUnauthorized
	}
	if audience, err := claims.GetAudience(); err != nil || !slices.Contains(audience, a.clientID) {
		azp, _ := claims["azp"].(string)
		if azp == "" {
			azp = "none"
		}
		a.logger.Warn().Str("event", AudienceMissingEvent).Str("azp", azp).Msg("v1 token aud does not name SkyMail")
		c.Set(fiber.HeaderWWWAuthenticate, `Bearer error="invalid_token"`)
		return apperrors.ErrUnauthorized
	}
	if azp, _ := claims["azp"].(string); azp != a.clientID {
		if azp == "" {
			azp = "none"
		}
		a.logger.Warn().Str("event", ForeignClientEvent).Str("azp", azp).Msg("v1 token was not issued to SkyMail's client")
		c.Set(fiber.HeaderWWWAuthenticate, `Bearer error="invalid_token"`)
		return apperrors.ErrUnauthorized
	}
	roles := skymailRoles(clientRoles(claims, a.clientID))
	fullName := strings.TrimSpace(info.Name)
	name := fullName
	if name == "" {
		name = strings.TrimSpace(info.PreferredUsername)
	}
	c.Locals(callerKey, Caller{Subject: info.Subject, Name: name, Roles: roles, FullName: fullName})
	return c.Next()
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

// userinfo asks Keycloak whether the bearer is live and whose it is.
func (a *Auth) userinfo(token string) (userInfo, error) {
	req := a.client.R()
	req.AddHeader(fiber.HeaderAuthorization, "Bearer "+token)
	req.SetURL(a.realmURL + "/protocol/openid-connect/userinfo")
	req.SetMethod(fiber.MethodGet)
	resp, err := req.Send()
	if err != nil {
		// The caller's token may be good; we could not ask.
		a.logger.Error().Err(err).Msg("identity provider unreachable")
		return userInfo{}, apperrors.ErrServiceUnavailable
	}
	defer resp.Close()
	// Keycloak answers an expired or revoked token with 401 and an empty
	// body: read the status before the body.
	switch status := resp.StatusCode(); {
	case status == fiber.StatusUnauthorized, status == fiber.StatusForbidden:
		return userInfo{}, apperrors.ErrUnauthorized
	case status < 200 || status > 299:
		a.logger.Error().Int("status", status).Msg("unexpected userinfo status")
		return userInfo{}, apperrors.ErrServiceUnavailable
	}
	var info userInfo
	if err := resp.JSON(&info); err != nil {
		a.logger.Error().Err(err).Msg("userinfo body could not be read")
		return userInfo{}, apperrors.ErrStatusInternalServer
	}
	if info.Subject == "" {
		return userInfo{}, apperrors.ErrUnauthorized
	}
	return info, nil
}

func clientRoles(claims jwt.MapClaims, clientID string) []string {
	access, _ := claims["resource_access"].(map[string]any)
	ofClient, _ := access[clientID].(map[string]any)
	raw, _ := ofClient["roles"].([]any)
	roles := make([]string, 0, len(raw))
	for _, r := range raw {
		if s, ok := r.(string); ok {
			roles = append(roles, s)
		}
	}
	return roles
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
