// Bu paket skymail-backend ve skynotify-backend'de aynı içerikle durur; ortak
// Go modülü kurulunca oraya taşınacak (iki kopya o gün silinir).

package oidc

import (
	"strings"

	"github.com/golang-jwt/jwt/v5"
)

// Claims are a verified token's claims.
type Claims struct {
	Subject string
	Issuer  string
	// Audience is aud, read as a set: Keycloak writes a bare string or an
	// array.
	Audience []string
	// AuthorizedParty is azp: the client the token was issued to.
	AuthorizedParty string
	// ClientID is client_id, which Keycloak writes (the service_account
	// scope) into a client credentials token alone.
	ClientID string

	raw jwt.MapClaims
}

func newClaims(raw jwt.MapClaims) Claims {
	c := Claims{raw: raw}
	c.Subject, _ = raw["sub"].(string)
	c.Issuer, _ = raw["iss"].(string)
	c.Audience, _ = raw.GetAudience()
	c.AuthorizedParty, _ = raw["azp"].(string)
	c.ClientID, _ = raw["client_id"].(string)
	return c
}

// HasAudience says aud names client.
func (c Claims) HasAudience(client string) bool {
	for _, a := range c.Audience {
		if a == client {
			return true
		}
	}
	return false
}

// ServiceAccount says the token is a client's own (client credentials), not
// a person's: client_id is there and names the same client as azp (core's
// rule).
func (c Claims) ServiceAccount() bool {
	return c.ClientID != "" && c.ClientID == c.AuthorizedParty
}

// ClientRoles are the roles on client, resource_access.<client>.roles: never
// those on another client or the realm's. Each once, in the token's order;
// an empty name is skipped (core's rule).
func (c Claims) ClientRoles(client string) []string {
	access, _ := c.raw["resource_access"].(map[string]any)
	entry, _ := access[client].(map[string]any)
	raw, _ := entry["roles"].([]any)
	roles := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, item := range raw {
		s, ok := item.(string)
		if !ok || s == "" || seen[s] {
			continue
		}
		seen[s] = true
		roles = append(roles, s)
	}
	return roles
}

// GroupOverage says the token carries the Group overage marker (ADR-0059,
// Microsoft's distributed-claim form): _claim_names names groups. Only the
// marker's presence counts; the endpoint in it is never read.
func (c Claims) GroupOverage() bool {
	names, ok := c.raw["_claim_names"].(map[string]any)
	if !ok {
		return false
	}
	_, ok = names["groups"]
	return ok
}

// Groups are the person's Group paths (groups, or group). A token with the
// Group overage marker has none to read: a list next to the marker is not
// the whole list, so it is ignored (core's rule).
func (c Claims) Groups() []string {
	if c.GroupOverage() {
		return nil
	}
	raw, ok := c.raw["groups"]
	if !ok {
		raw = c.raw["group"]
	}
	switch v := raw.(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' })
	}
	return nil
}

// String is a string claim; "" when the token does not carry it as one.
func (c Claims) String(name string) string {
	s, _ := c.raw[name].(string)
	return s
}

// Bool is a boolean claim; ok is false when the token does not carry it as
// one.
func (c Claims) Bool(name string) (value, ok bool) {
	value, ok = c.raw[name].(bool)
	return value, ok
}

// FullName is the person's name: the name claim (Keycloak's profile scope,
// its full name mapper), else given_name and family_name, which that mapper
// joins. Trimmed; "" when the token carries none (a service account's).
func (c Claims) FullName() string {
	if name := strings.TrimSpace(c.String("name")); name != "" {
		return name
	}
	return strings.TrimSpace(strings.TrimSpace(c.String("given_name")) + " " + strings.TrimSpace(c.String("family_name")))
}
