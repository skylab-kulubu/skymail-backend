// Bu paket skymail-backend ve skynotify-backend'de aynı içerikle durur; ortak
// Go modülü kurulunca oraya taşınacak (iki kopya o gün silinir).
// jsonWebKey.publicKey, skylab-kulubu/skynotify-backend@dffbfcf87ea9
// internal/erasuretoken/verifier.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı (skymail-backend'de tam metin:
// THIRD_PARTY_NOTICES.md).

package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sync"
	"time"
)

const (
	// KeysMaxAge is how long fetched keys are taken as current: older keys
	// are read again, so a key Keycloak dropped stops being trusted. Until
	// the new read ends the old keys still answer, and if it fails they go
	// on answering: a Keycloak that cannot be reached does not stop tokens
	// signed with a key already held, for KeysMaxStale.
	KeysMaxAge = 10 * time.Minute
	// KeysMaxStale bounds that trust: keys last read longer ago than this
	// answer only once read again. While the realm cannot be reached past
	// it, every token gets ErrKeysUnavailable (503). An hour, as Microsoft
	// Entra's last-known-good keys.
	KeysMaxStale = time.Hour
	// KeysMinRefresh bounds the fetches: at most one in this long, whatever
	// the tokens name. A key Keycloak just rotated in is found on the first
	// fetch after it; a stream of made-up key ids, or a Keycloak that is
	// down, fetches nothing more (core-backend's bound).
	KeysMinRefresh = 10 * time.Second
	// keysFetchTimeout bounds one fetch, whoever waits for it.
	keysFetchTimeout = 5 * time.Second
	// keysMaxBody bounds what is read of Keycloak's answer.
	keysMaxBody = 1 << 20
	// rsaMinBits is RFC 7518 §3.3's floor for an RS256 key.
	rsaMinBits = 2048
)

// signingKey is one published key and the alg it says it signs with ("" when
// the JWK does not say).
type signingKey struct {
	key any
	alg string
}

// KeySet is a realm's signing keys (its JWKS), read on first use, when a
// token names a key it does not hold, and when they are older than
// KeysMaxAge; at most once in KeysMinRefresh. One fetch runs at a time and
// every caller that needs it waits for that one.
type KeySet struct {
	url     string
	client  *http.Client
	now     func() time.Time
	onError func(error)

	mu        sync.Mutex
	keys      map[string]signingKey
	fetchedAt time.Time // the end of the last fetch that succeeded
	triedAt   time.Time // the end of the last fetch, whatever its result
	failed    bool      // the last fetch failed
	running   chan struct{}
}

func newKeySet(url string, client *http.Client, now func() time.Time, onError func(error)) *KeySet {
	return &KeySet{url: url, client: client, now: now, onError: onError}
}

// key is the key kid names. ErrKeysUnavailable when the keys could not be
// read and none is held for kid (or the one held is past KeysMaxStale);
// ErrInvalidToken when they were read and kid is not among them.
func (s *KeySet) key(ctx context.Context, kid string) (signingKey, error) {
	s.mu.Lock()
	now := s.now()
	if key, ok := s.keys[kid]; ok {
		age := now.Sub(s.fetchedAt)
		if age < KeysMaxStale {
			if age >= KeysMaxAge {
				// Old keys answer while they are read again in the
				// background.
				s.startLocked(now)
			}
			s.mu.Unlock()
			return key, nil
		}
		// Past KeysMaxStale the key answers only once read again: wait for
		// the read, as for a kid not held.
	}
	done := s.startLocked(now)
	if done == nil {
		err := s.missingLocked()
		s.mu.Unlock()
		return signingKey{}, err
	}
	s.mu.Unlock()

	select {
	case <-done:
	case <-ctx.Done():
		return signingKey{}, ErrKeysUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if key, ok := s.keys[kid]; ok && s.now().Sub(s.fetchedAt) < KeysMaxStale {
		return key, nil
	}
	return signingKey{}, s.missingLocked()
}

// missingLocked is why a kid is not held: the keys could not be read, or
// they were and it is not one of them.
func (s *KeySet) missingLocked() error {
	if s.failed {
		return ErrKeysUnavailable
	}
	return ErrInvalidToken
}

// startLocked starts a fetch unless one runs (whose end it returns) or the
// last one ended less than KeysMinRefresh ago (nil).
func (s *KeySet) startLocked(now time.Time) chan struct{} {
	if s.running != nil {
		return s.running
	}
	if !s.triedAt.IsZero() && now.Sub(s.triedAt) < KeysMinRefresh {
		return nil
	}
	done := make(chan struct{})
	s.running = done
	go s.refresh(done)
	return done
}

// refresh reads the keys, on a context of its own: a caller that stops
// waiting does not cut the fetch short for the others.
func (s *KeySet) refresh(done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), keysFetchTimeout)
	keys, err := s.fetch(ctx)
	cancel()
	// Heard before the waiters go on, outside the lock.
	if err != nil && s.onError != nil {
		s.onError(err)
	}

	s.mu.Lock()
	// The gap counts from the end of the fetch: a Keycloak that hangs until
	// the timeout is not asked again at once.
	s.triedAt = s.now()
	if err == nil {
		s.keys, s.fetchedAt, s.failed = keys, s.triedAt, false
	} else {
		// The keys held stay: they still answer.
		s.failed = true
	}
	s.running = nil
	close(done)
	s.mu.Unlock()
}

type jsonWebKey struct {
	Kid string `json:"kid"`
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func (s *KeySet) fetch(ctx context.Context) (map[string]signingKey, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return nil, err
	}
	response, err := s.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidc: JWKS answered %d", response.StatusCode)
	}
	var set struct {
		Keys []jsonWebKey `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, keysMaxBody)).Decode(&set); err != nil {
		return nil, fmt.Errorf("oidc: JWKS could not be read: %w", err)
	}
	keys := map[string]signingKey{}
	for _, k := range set.Keys {
		// Keycloak also publishes its encryption key; it never signs.
		if k.Kid == "" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		if key, err := k.publicKey(); err == nil {
			keys[k.Kid] = signingKey{key: key, alg: k.Alg}
		}
	}
	return keys, nil
}

func (k jsonWebKey) publicKey() (any, error) {
	switch k.Kty {
	case "RSA":
		n, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			return nil, err
		}
		e, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil || len(e) == 0 || len(e) > 4 {
			return nil, errors.New("bad RSA exponent")
		}
		key := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if key.N.BitLen() < rsaMinBits || key.E < 3 || key.E%2 == 0 {
			return nil, errors.New("weak RSA key")
		}
		return key, nil
	case "EC":
		// ES256 alone: P-256.
		if k.Crv != "P-256" {
			return nil, errors.New("unsupported curve")
		}
		const size = 32
		x, errX := base64.RawURLEncoding.DecodeString(k.X)
		y, errY := base64.RawURLEncoding.DecodeString(k.Y)
		if errX != nil || errY != nil || len(x) > size || len(y) > size {
			return nil, errors.New("bad EC point")
		}
		point := make([]byte, 1+2*size)
		point[0] = 4
		copy(point[1+size-len(x):1+size], x)
		copy(point[1+2*size-len(y):], y)
		return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
	default:
		return nil, errors.New("unsupported key type")
	}
}
