package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	testSub   = "11111111-1111-4111-8111-111111111111"
	testRealm = "/realms/e-skylab"
)

var (
	rsaKey, otherRSA *rsa.PrivateKey
	weakRSA          *rsa.PrivateKey
	ecKey, ecKeyP384 *ecdsa.PrivateKey
	startOfTheTests  = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
)

func TestMain(m *testing.M) {
	var err error
	must := func() {
		if err != nil {
			panic(err)
		}
	}
	rsaKey, err = rsa.GenerateKey(rand.Reader, 2048)
	must()
	otherRSA, err = rsa.GenerateKey(rand.Reader, 2048)
	must()
	weakRSA, err = rsa.GenerateKey(rand.Reader, 1024)
	must()
	ecKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must()
	ecKeyP384, err = ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	must()
	os.Exit(m.Run())
}

func rsaJWK(kid string, key *rsa.PrivateKey) map[string]any {
	return map[string]any{
		"kid": kid, "kty": "RSA", "use": "sig", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}
}

func ecJWK(kid, crv string, key *ecdsa.PrivateKey) map[string]any {
	size := (key.Curve.Params().BitSize + 7) / 8
	x := make([]byte, size)
	y := make([]byte, size)
	key.X.FillBytes(x)
	key.Y.FillBytes(y)
	return map[string]any{
		"kid": kid, "kty": "EC", "use": "sig", "crv": crv,
		"x": base64.RawURLEncoding.EncodeToString(x),
		"y": base64.RawURLEncoding.EncodeToString(y),
	}
}

// realm is a stand-in Keycloak whose published keys, availability and
// fetch count a test sets and reads.
type realm struct {
	server *httptest.Server
	mu     sync.Mutex
	keys   []map[string]any
	status int    // 0: 200 with keys
	body   string // when set, answered instead of the keys
	hold   chan struct{}
	asked  int
}

func newRealm(t *testing.T, keys ...map[string]any) *realm {
	t.Helper()
	r := &realm{keys: keys}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != testRealm+"/protocol/openid-connect/certs" {
			http.NotFound(w, req)
			return
		}
		r.mu.Lock()
		r.asked++
		status, body, keys, hold := r.status, r.body, r.keys, r.hold
		r.mu.Unlock()
		if hold != nil {
			<-hold
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		if body != "" {
			_, _ = w.Write([]byte(body))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *realm) issuer() string { return r.server.URL + testRealm }

func (r *realm) set(f func(r *realm)) {
	r.mu.Lock()
	f(r)
	r.mu.Unlock()
}

func (r *realm) fetches() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.asked
}

// clock is a test's time, moved by hand.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func verifierFor(r *realm, c *clock) *Verifier {
	return NewVerifier(Config{Issuer: r.issuer(), Now: c.Now})
}

// claimsAt is a good token's claims for the realm at now.
func claimsAt(r *realm, now time.Time) jwt.MapClaims {
	return jwt.MapClaims{
		"iss": r.issuer(), "sub": testSub, "typ": "Bearer", "azp": "skymail", "aud": "skymail",
		"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
	}
}

func signRS(t *testing.T, kid string, key *rsa.PrivateKey, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	if kid != "" {
		token.Header["kid"] = kid
	}
	s, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func signES(t *testing.T, kid string, method jwt.SigningMethod, key *ecdsa.PrivateKey, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(method, claims)
	token.Header["kid"] = kid
	s, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// wait lets a background fetch the KeySet started end.
func wait(v *Verifier) {
	v.keys.mu.Lock()
	running := v.keys.running
	v.keys.mu.Unlock()
	if running != nil {
		<-running
	}
}

func TestVerifyAcceptsKeycloaksToken(t *testing.T) {
	r := newRealm(t, rsaJWK("k1", rsaKey))
	c := &clock{now: startOfTheTests}
	v := verifierFor(r, c)
	claims := claimsAt(r, c.Now())
	claims["aud"] = []any{"account", "skymail"}
	claims["client_id"] = "skymail"
	got, err := v.Verify(context.Background(), signRS(t, "k1", rsaKey, claims))
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject != testSub || got.Issuer != r.issuer() || got.AuthorizedParty != "skymail" || got.ClientID != "skymail" ||
		!got.HasAudience("skymail") || !got.HasAudience("account") || got.HasAudience("core") {
		t.Fatalf("claims %+v", got)
	}
}

func TestVerifyAcceptsES256(t *testing.T) {
	r := newRealm(t, ecJWK("ec1", "P-256", ecKey))
	c := &clock{now: startOfTheTests}
	v := verifierFor(r, c)
	if _, err := v.Verify(context.Background(), signES(t, "ec1", jwt.SigningMethodES256, ecKey, claimsAt(r, c.Now()))); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRefuses(t *testing.T) {
	r := newRealm(t, rsaJWK("k1", rsaKey), ecJWK("ec1", "P-256", ecKey), ecJWK("ec384", "P-384", ecKeyP384), rsaJWK("weak", weakRSA))
	c := &clock{now: startOfTheTests}
	now := c.Now()
	with := func(edit func(jwt.MapClaims)) jwt.MapClaims {
		claims := claimsAt(r, now)
		edit(claims)
		return claims
	}
	hmac := func(claims jwt.MapClaims) string {
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		token.Header["kid"] = "k1"
		// The public key's bytes as the HMAC secret: the classic algorithm
		// confusion.
		s, err := token.SignedString(rsaKey.N.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	none := func(claims jwt.MapClaims) string {
		token := jwt.NewWithClaims(jwt.SigningMethodNone, claims)
		token.Header["kid"] = "k1"
		s, err := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	cases := []struct {
		name  string
		token string
	}{
		{"expired", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { c["exp"] = now.Add(-time.Second).Unix() }))},
		{"expiring this very second", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { c["exp"] = now.Unix() }))},
		{"no exp", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { delete(c, "exp") }))},
		{"not yet valid", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { c["nbf"] = now.Add(time.Minute).Unix() }))},
		{"another issuer", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { c["iss"] = r.server.URL + "/realms/e-skylab-sandbox" }))},
		{"no issuer", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { delete(c, "iss") }))},
		{"an ID token", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { c["typ"] = "ID" }))},
		{"a refresh token", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { c["typ"] = "Refresh" }))},
		{"a DPoP-bound token", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { c["typ"] = "DPoP" }))},
		{"no type", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { delete(c, "typ") }))},
		{"no subject", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { delete(c, "sub") }))},
		{"a subject not a UUID", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { c["sub"] = "ayse" }))},
		{"an upper-case UUID", signRS(t, "k1", rsaKey, with(func(c jwt.MapClaims) { c["sub"] = "AAAAAAAA-1111-4111-8111-111111111111" }))},
		{"signed by another key", signRS(t, "k1", otherRSA, claimsAt(r, now))},
		{"no kid", signRS(t, "", rsaKey, claimsAt(r, now))},
		{"HS256 with the public key", hmac(claimsAt(r, now))},
		{"alg none", none(claimsAt(r, now))},
		{"ES384", signES(t, "ec384", jwt.SigningMethodES384, ecKeyP384, claimsAt(r, now))},
		{"ES256 under an RSA kid", signES(t, "k1", jwt.SigningMethodES256, ecKey, claimsAt(r, now))},
		{"RS256 under an EC kid", signRS(t, "ec1", rsaKey, claimsAt(r, now))},
		{"a key under 2048 bits", signRS(t, "weak", weakRSA, claimsAt(r, now))},
		{"not a JWT", "core-erasure"},
		{"empty", ""},
	}
	v := verifierFor(r, c)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := v.Verify(context.Background(), tc.token); !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("err %v, want ErrInvalidToken", err)
			}
		})
	}
	// The kids the realm does not publish (weak, ec384) cost no fetch beyond
	// the first: the clock did not move.
	if got := r.fetches(); got != 1 {
		t.Fatalf("%d fetches", got)
	}
}

func TestVerifyTakesLowerCaseBearer(t *testing.T) {
	r := newRealm(t, rsaJWK("k1", rsaKey))
	c := &clock{now: startOfTheTests}
	claims := claimsAt(r, c.Now())
	claims["typ"] = "bearer"
	if _, err := verifierFor(r, c).Verify(context.Background(), signRS(t, "k1", rsaKey, claims)); err != nil {
		t.Fatal(err)
	}
}

// Keycloak rotated its key in: the first token naming the new kid makes one
// fetch, which finds it.
func TestUnknownKidFetchesTheKeysOnce(t *testing.T) {
	r := newRealm(t, rsaJWK("k1", rsaKey))
	c := &clock{now: startOfTheTests}
	v := verifierFor(r, c)
	ctx := context.Background()
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); err != nil {
		t.Fatal(err)
	}
	if got := r.fetches(); got != 1 {
		t.Fatalf("%d fetches after the first token", got)
	}
	// Known keys are not fetched again within KeysMaxAge.
	c.add(KeysMinRefresh)
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); err != nil {
		t.Fatal(err)
	}
	if got := r.fetches(); got != 1 {
		t.Fatalf("%d fetches for a known key", got)
	}

	r.set(func(r *realm) { r.keys = append(r.keys, rsaJWK("k2", otherRSA)) })
	if _, err := v.Verify(ctx, signRS(t, "k2", otherRSA, claimsAt(r, c.Now()))); err != nil {
		t.Fatal(err)
	}
	if got := r.fetches(); got != 2 {
		t.Fatalf("%d fetches after the rotation", got)
	}
}

// A stream of made-up key ids fetches at most once in KeysMinRefresh.
func TestUnknownKidsAreRateLimited(t *testing.T) {
	r := newRealm(t, rsaJWK("k1", rsaKey))
	c := &clock{now: startOfTheTests}
	v := verifierFor(r, c)
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		_, err := v.Verify(ctx, signRS(t, "made-up", rsaKey, claimsAt(r, c.Now())))
		if !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("err %v, want ErrInvalidToken", err)
		}
	}
	if got := r.fetches(); got != 1 {
		t.Fatalf("%d fetches for 20 unknown kids", got)
	}
	// Even a real new key waits out the gap.
	r.set(func(r *realm) { r.keys = append(r.keys, rsaJWK("k2", otherRSA)) })
	if _, err := v.Verify(ctx, signRS(t, "k2", otherRSA, claimsAt(r, c.Now()))); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("err %v within the gap", err)
	}
	c.add(KeysMinRefresh)
	if _, err := v.Verify(ctx, signRS(t, "k2", otherRSA, claimsAt(r, c.Now()))); err != nil {
		t.Fatalf("after the gap: %v", err)
	}
	if got := r.fetches(); got != 2 {
		t.Fatalf("%d fetches", got)
	}
}

// Many requests naming a new kid at once share one fetch.
func TestConcurrentUnknownKidsShareOneFetch(t *testing.T) {
	r := newRealm(t, rsaJWK("k1", rsaKey))
	hold := make(chan struct{})
	r.set(func(r *realm) { r.hold = hold })
	c := &clock{now: startOfTheTests}
	v := verifierFor(r, c)
	token := signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := v.Verify(context.Background(), token)
			errs <- err
		}()
	}
	for r.fetches() == 0 {
		time.Sleep(time.Millisecond)
	}
	close(hold)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := r.fetches(); got != 1 {
		t.Fatalf("%d fetches", got)
	}
}

// Keycloak down before any key was read: no token can be judged (503), and
// it is not asked again within KeysMinRefresh.
func TestKeycloakDownWithNoKeys(t *testing.T) {
	r := newRealm(t, rsaJWK("k1", rsaKey))
	r.set(func(r *realm) { r.status = http.StatusBadGateway })
	c := &clock{now: startOfTheTests}
	var heard []error
	v := NewVerifier(Config{Issuer: r.issuer(), Now: c.Now, OnKeysError: func(err error) { heard = append(heard, err) }})
	ctx := context.Background()
	token := signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))
	for i := 0; i < 3; i++ {
		if _, err := v.Verify(ctx, token); !errors.Is(err, ErrKeysUnavailable) {
			t.Fatalf("err %v, want ErrKeysUnavailable", err)
		}
	}
	if got := r.fetches(); got != 1 || len(heard) != 1 {
		t.Fatalf("%d fetches, %d errors heard", got, len(heard))
	}
	// Back up: the next fetch, after the gap, reads the keys.
	r.set(func(r *realm) { r.status = 0 })
	c.add(KeysMinRefresh)
	if _, err := v.Verify(ctx, token); err != nil {
		t.Fatal(err)
	}
}

// Keycloak down (closed) after its keys were read: tokens signed with them
// still verify after KeysMaxAge, up to KeysMaxStale, and Keycloak is asked at
// most once in KeysMinRefresh meanwhile.
func TestKeycloakDownKeepsTheCachedKeys(t *testing.T) {
	r := newRealm(t, rsaJWK("k1", rsaKey))
	c := &clock{now: startOfTheTests}
	v := verifierFor(r, c)
	ctx := context.Background()
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); err != nil {
		t.Fatal(err)
	}
	r.server.Close()

	c.add(KeysMaxAge + time.Minute)
	for i := 0; i < 5; i++ {
		if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); err != nil {
			t.Fatalf("with Keycloak down: %v", err)
		}
		wait(v)
	}
	if got := r.fetches(); got != 1 {
		t.Fatalf("%d fetches reached the closed server", got)
	}
	v.keys.mu.Lock()
	failed := v.keys.failed
	v.keys.mu.Unlock()
	if !failed {
		t.Fatal("the fetch against the closed server did not fail")
	}
	// A kid not held cannot be judged while Keycloak is down: 503, not 401.
	c.add(KeysMinRefresh)
	if _, err := v.Verify(ctx, signRS(t, "k2", otherRSA, claimsAt(r, c.Now()))); !errors.Is(err, ErrKeysUnavailable) {
		t.Fatalf("unknown kid with Keycloak down: %v", err)
	}
	wait(v)
}

// The keys held answer for KeysMaxStale after their last read, no longer:
// then, with Keycloak still down, every token is 503 (and Keycloak is asked
// once in KeysMinRefresh); once it is back, the keys are read again.
func TestCachedKeysAnswerForAnHourAtMost(t *testing.T) {
	r := newRealm(t, rsaJWK("k1", rsaKey))
	c := &clock{now: startOfTheTests}
	v := verifierFor(r, c)
	ctx := context.Background()
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); err != nil {
		t.Fatal(err)
	}
	r.set(func(r *realm) { r.status = http.StatusServiceUnavailable })

	c.add(KeysMaxStale - time.Second)
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); err != nil {
		t.Fatalf("just under an hour: %v", err)
	}
	wait(v)
	c.add(time.Second)
	for i := 0; i < 3; i++ {
		if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); !errors.Is(err, ErrKeysUnavailable) {
			t.Fatalf("an hour on, Keycloak down: %v", err)
		}
	}
	// The first read and the background one; past the hour the gap after
	// the failed background read still holds.
	if got := r.fetches(); got != 2 {
		t.Fatalf("%d fetches", got)
	}
	// A day on, still down: the token waits for a read, which fails: 503.
	c.add(24 * time.Hour)
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); !errors.Is(err, ErrKeysUnavailable) {
		t.Fatalf("a day on, Keycloak down: %v", err)
	}
	if got := r.fetches(); got != 3 {
		t.Fatalf("%d fetches a day on", got)
	}
	// Keycloak back: the next read restores the keys.
	r.set(func(r *realm) { r.status = 0 })
	c.add(KeysMinRefresh)
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); err != nil {
		t.Fatalf("Keycloak back: %v", err)
	}
}

// Only signing keys count, and a JWK's alg, when it has one, must be the
// token's: an encryption key (use enc) is never one; an RSA key labelled
// RS384 checks no RS256 signature; a JWK without alg checks one of its type.
func TestPublishedKeysUseAndAlg(t *testing.T) {
	enc := rsaJWK("enc", otherRSA)
	enc["use"] = "enc"
	rs384 := rsaJWK("rs384", otherRSA)
	rs384["alg"] = "RS384"
	noAlg := rsaJWK("no-alg", rsaKey)
	delete(noAlg, "alg")
	noUse := rsaJWK("no-use", rsaKey)
	delete(noUse, "use")
	r := newRealm(t, enc, rs384, noAlg, noUse, ecJWK("ec-no-alg", "P-256", ecKey))
	c := &clock{now: startOfTheTests}
	v := verifierFor(r, c)
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		token string
		want  error
	}{
		{"an encryption key", signRS(t, "enc", otherRSA, claimsAt(r, c.Now())), ErrInvalidToken},
		{"an RS384 key for RS256", signRS(t, "rs384", otherRSA, claimsAt(r, c.Now())), ErrInvalidToken},
		{"an RSA key without alg", signRS(t, "no-alg", rsaKey, claimsAt(r, c.Now())), nil},
		{"an RSA key without use", signRS(t, "no-use", rsaKey, claimsAt(r, c.Now())), nil},
		{"an EC key without alg", signES(t, "ec-no-alg", jwt.SigningMethodES256, ecKey, claimsAt(r, c.Now())), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := v.Verify(ctx, tc.token)
			if tc.want == nil && err != nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err %v, want %v", err, tc.want)
			}
		})
	}
	if got := r.fetches(); got != 1 {
		t.Fatalf("%d fetches", got)
	}
}

// An answer that is not a JWKS (a proxy's error page) keeps the keys held.
func TestGarbageJWKSKeepsTheCachedKeys(t *testing.T) {
	r := newRealm(t, rsaJWK("k1", rsaKey))
	c := &clock{now: startOfTheTests}
	v := verifierFor(r, c)
	ctx := context.Background()
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); err != nil {
		t.Fatal(err)
	}
	r.set(func(r *realm) { r.body = "<html>bad gateway</html>" })
	c.add(KeysMaxAge)
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); err != nil {
		t.Fatal(err)
	}
	wait(v)
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); err != nil {
		t.Fatalf("after the bad answer: %v", err)
	}
	if got := r.fetches(); got != 2 {
		t.Fatalf("%d fetches", got)
	}
}

// Keys older than KeysMaxAge are read again: one Keycloak dropped stops
// being trusted once the new read ends.
func TestOldKeysAreReadAgain(t *testing.T) {
	r := newRealm(t, rsaJWK("k1", rsaKey), rsaJWK("k2", otherRSA))
	c := &clock{now: startOfTheTests}
	v := verifierFor(r, c)
	ctx := context.Background()
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); err != nil {
		t.Fatal(err)
	}
	r.set(func(r *realm) { r.keys = r.keys[1:] })
	c.add(KeysMaxAge)
	// The old keys answer while they are read again.
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); err != nil {
		t.Fatal(err)
	}
	wait(v)
	if got := r.fetches(); got != 2 {
		t.Fatalf("%d fetches", got)
	}
	if _, err := v.Verify(ctx, signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("a dropped key: %v", err)
	}
	if _, err := v.Verify(ctx, signRS(t, "k2", otherRSA, claimsAt(r, c.Now()))); err != nil {
		t.Fatal(err)
	}
}

// A request that stops waiting gets 503; the fetch goes on for the others.
func TestCancelledWaitIsUnavailable(t *testing.T) {
	r := newRealm(t, rsaJWK("k1", rsaKey))
	hold := make(chan struct{})
	r.set(func(r *realm) { r.hold = hold })
	c := &clock{now: startOfTheTests}
	v := verifierFor(r, c)
	ctx, cancel := context.WithCancel(context.Background())
	token := signRS(t, "k1", rsaKey, claimsAt(r, c.Now()))
	done := make(chan error)
	go func() {
		_, err := v.Verify(ctx, token)
		done <- err
	}()
	for r.fetches() == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, ErrKeysUnavailable) {
		t.Fatalf("err %v", err)
	}
	close(hold)
	wait(v)
	if _, err := v.Verify(context.Background(), token); err != nil {
		t.Fatalf("after the fetch: %v", err)
	}
}

func TestNoIssuerVerifiesNothing(t *testing.T) {
	if _, err := NewVerifier(Config{}).Verify(context.Background(), "x.y.z"); !errors.Is(err, ErrInvalidToken) {
		t.Fatal(err)
	}
	var v *Verifier
	if _, err := v.Verify(context.Background(), "x.y.z"); !errors.Is(err, ErrInvalidToken) {
		t.Fatal(err)
	}
}
