// Bu paket skymail-backend ve skynotify-backend'de aynı içerikle durur; ortak
// Go modülü kurulunca oraya taşınacak (iki kopya o gün silinir).

// Package oidc verifies a Keycloak access token locally, the way
// core-backend's authn does: the signature against the realm's published
// keys (JWKS, cached; KeySet), then the exact issuer, the expiry (and nbf
// when the token has one), Keycloak's token type Bearer and a canonical
// UUID subject. No call to Keycloak is made per request: its userinfo is not
// asked, so Keycloak being down stops no token signed with a key already
// held, for KeysMaxStale (an hour) after the keys were last read. A token
// stays good until its exp (Keycloak's access tokens live 300 seconds); a
// closed session's tokens are cut short by the products' access gates and
// back-channel logout, where they have them, not here. IssuerCheck compares
// the configured issuer with the realm's discovery document at start.
//
// The audience, the client (azp, client_id) and the roles are the caller's
// to judge, from Claims: each service has its own rules and log lines.
package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/skylab-kulubu/skymail-backend/internal/outbound"
)

var (
	// ErrInvalidToken: the token is not one this realm issued and that is
	// still good (401).
	ErrInvalidToken = errors.New("oidc: invalid token")
	// ErrKeysUnavailable: the realm's keys could not be read and none held
	// signs this token, so it cannot be judged now (503).
	ErrKeysUnavailable = errors.New("oidc: signing keys unavailable")
)

// The signature algorithms taken: Keycloak's RS256 (the realm's default) and
// ES256. An HMAC or unsigned token is never one of its access tokens.
var signingMethods = []string{"RS256", "ES256"}

// Config says whose tokens a Verifier takes.
type Config struct {
	// Issuer is the exact iss: <Keycloak>/realms/<realm>, the realm's
	// public address (KEYCLOAK_REALM_URL).
	Issuer string
	// JWKSURL is where the keys are read; Issuer +
	// /protocol/openid-connect/certs when empty.
	JWKSURL string
	// HTTPClient reads the keys; one with a 5-second timeout when nil.
	HTTPClient *http.Client
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// OnKeysError, when set, hears why a fetch of the keys failed (never a
	// token): at most once in KeysMinRefresh.
	OnKeysError func(error)
}

// Verifier checks access tokens of one realm.
type Verifier struct {
	issuer string
	keys   *KeySet
	parser *jwt.Parser
}

// NewVerifier verifies tokens as config says.
func NewVerifier(config Config) *Verifier {
	issuer := strings.TrimRight(strings.TrimSpace(config.Issuer), "/")
	url := config.JWKSURL
	if url == "" {
		url = issuer + "/protocol/openid-connect/certs"
	}
	client := config.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: keysFetchTimeout, Transport: outbound.Ours(nil)}
	}
	now := config.Now
	if now == nil {
		now = time.Now
	}
	return &Verifier{
		issuer: issuer,
		keys:   newKeySet(url, client, now, config.OnKeysError),
		// No leeway: Keycloak and the service read the same clock, and
		// Keycloak's own checks (its userinfo) allow none either.
		parser: jwt.NewParser(
			jwt.WithValidMethods(signingMethods),
			jwt.WithIssuer(issuer),
			jwt.WithExpirationRequired(),
			jwt.WithTimeFunc(now),
		),
	}
}

// Verify checks a bearer token (without the "Bearer " prefix) and returns
// its claims, or ErrInvalidToken or ErrKeysUnavailable.
func (v *Verifier) Verify(ctx context.Context, token string) (Claims, error) {
	if v == nil || v.issuer == "" || token == "" {
		return Claims{}, ErrInvalidToken
	}
	claims := jwt.MapClaims{}
	_, err := v.parser.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if kid == "" {
			return nil, ErrInvalidToken
		}
		key, err := v.keys.key(ctx, kid)
		if err != nil {
			return nil, err
		}
		if !fits(key, t.Method.Alg()) {
			return nil, ErrInvalidToken
		}
		return key.key, nil
	})
	if errors.Is(err, ErrKeysUnavailable) {
		return Claims{}, ErrKeysUnavailable
	}
	if err != nil {
		return Claims{}, ErrInvalidToken
	}
	// Keycloak's type of an access token, for every grant; an ID token
	// ("ID"), a refresh token or a DPoP-bound one is not taken (core's
	// rule).
	if typ, _ := claims["typ"].(string); !strings.EqualFold(typ, "Bearer") {
		return Claims{}, ErrInvalidToken
	}
	out := newClaims(claims)
	if !canonicalUUID(out.Subject) {
		return Claims{}, ErrInvalidToken
	}
	return out, nil
}

// fits says the key may check a signature of alg: an RSA key for RS256, a
// P-256 key for ES256, and the JWK's own alg, when it has one, the same.
func fits(key signingKey, alg string) bool {
	if key.alg != "" && key.alg != alg {
		return false
	}
	switch alg {
	case "RS256":
		_, ok := key.key.(*rsa.PublicKey)
		return ok
	case "ES256":
		k, ok := key.key.(*ecdsa.PublicKey)
		return ok && k.Curve == elliptic.P256()
	}
	return false
}

// canonicalUUID is a subject as Keycloak writes a user's id: the lower-case
// 8-4-4-4-12 form (core's rule).
func canonicalUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}
