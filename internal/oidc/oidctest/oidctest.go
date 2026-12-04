// Bu paket skymail-backend ve skynotify-backend'de aynı içerikle durur; ortak
// Go modülü kurulunca oraya taşınacak (iki kopya o gün silinir).

// Package oidctest stands in for a Keycloak realm in tests: it publishes its
// signing key at /realms/<name>/protocol/openid-connect/certs and its
// discovery document at /realms/<name>/.well-known/openid-configuration, as
// Keycloak does, and signs access tokens with it (RS256).
package oidctest

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Omit, as a claim's value in Token, leaves out a claim Token would
// otherwise add (exp, iat, iss, typ).
const Omit = "\x00omit"

// Realm is a stand-in Keycloak realm.
type Realm struct {
	// URL is the realm's address and its tokens' iss:
	// <server>/realms/<name>.
	URL    string
	server *httptest.Server

	mu        sync.Mutex
	key       int
	down      bool
	fetches   int
	published string
}

// NewRealm starts a realm that t's end stops.
func NewRealm(t testing.TB, name string) *Realm {
	t.Helper()
	r := StartRealm(name)
	t.Cleanup(r.Close)
	return r
}

// StartRealm starts a realm that runs until Close: for a realm a whole test
// binary shares.
func StartRealm(name string) *Realm {
	r := &Realm{}
	certs := "/realms/" + name + "/protocol/openid-connect/certs"
	discovery := "/realms/" + name + "/.well-known/openid-configuration"
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == discovery {
			r.mu.Lock()
			down, issuer := r.down, r.published
			r.mu.Unlock()
			if down {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if issuer == "" {
				issuer = r.URL
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "jwks_uri": r.URL + "/protocol/openid-connect/certs"})
			return
		}
		if req.URL.Path != certs {
			http.NotFound(w, req)
			return
		}
		r.mu.Lock()
		r.fetches++
		down, key := r.down, r.key
		r.mu.Unlock()
		if down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{
			publicJWK(key),
			// Keycloak also publishes its encryption key; it signs nothing.
			map[string]any{"kid": "enc", "kty": "RSA", "use": "enc", "alg": "RSA-OAEP", "n": "AQAB", "e": "AQAB"},
		}})
	}))
	r.URL = r.server.URL + "/realms/" + name
	return r
}

// Close stops the realm's server.
func (r *Realm) Close() { r.server.Close() }

// PublishIssuer makes the discovery document name issuer instead of the
// realm's URL ("" for the URL again): a realm reached under another name.
func (r *Realm) PublishIssuer(issuer string) {
	r.mu.Lock()
	r.published = issuer
	r.mu.Unlock()
}

// SetDown makes the realm's JWKS and discovery answer 503 (down) or again.
func (r *Realm) SetDown(down bool) {
	r.mu.Lock()
	r.down = down
	r.mu.Unlock()
}

// Fetches is how many times the JWKS was asked for.
func (r *Realm) Fetches() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fetches
}

// Rotate makes the realm sign with a new key and publish it alone, as
// Keycloak does once a rotated-out key is removed.
func (r *Realm) Rotate() {
	r.mu.Lock()
	r.key++
	r.mu.Unlock()
}

// Token is an access token the realm signed with its current key: claims,
// with iss (the realm's URL), typ Bearer, iat now and exp five minutes on
// added unless claims says (Omit leaves one out).
func (r *Realm) Token(t testing.TB, claims map[string]any) string {
	t.Helper()
	r.mu.Lock()
	key := r.key
	r.mu.Unlock()
	return sign(t, key, kid(key), r.complete(claims))
}

// Forged is Token signed with a key the realm never published, under the
// kid of its current one: what a token not from Keycloak looks like.
func (r *Realm) Forged(t testing.TB, claims map[string]any) string {
	t.Helper()
	r.mu.Lock()
	key := r.key
	r.mu.Unlock()
	return sign(t, forgedKey, kid(key), r.complete(claims))
}

func (r *Realm) complete(claims map[string]any) jwt.MapClaims {
	now := time.Now()
	all := jwt.MapClaims{"iss": r.URL, "typ": "Bearer", "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix()}
	for name, value := range claims {
		all[name] = value
	}
	for name, value := range all {
		if s, ok := value.(string); ok && s == Omit {
			delete(all, name)
		}
	}
	return all
}

// The keys: the realm's are 0, 1, …; forgedKey is never published.
const forgedKey = -1

var (
	keysMu sync.Mutex
	keys   = map[int]*rsa.PrivateKey{}
)

func privateKey(t testing.TB, i int) *rsa.PrivateKey {
	keysMu.Lock()
	defer keysMu.Unlock()
	if key, ok := keys[i]; ok {
		return key
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		if t != nil {
			t.Fatal(err)
		}
		panic(err)
	}
	keys[i] = key
	return key
}

func kid(i int) string { return "test-key-" + strconv.Itoa(i+1) }

func publicJWK(i int) map[string]any {
	key := privateKey(nil, i)
	return map[string]any{
		"kid": kid(i),
		"kty": "RSA",
		"use": "sig",
		"alg": "RS256",
		"n":   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}
}

func sign(t testing.TB, key int, keyID string, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = keyID
	signed, err := token.SignedString(privateKey(t, key))
	if err != nil {
		t.Fatal(err)
	}
	return signed
}
