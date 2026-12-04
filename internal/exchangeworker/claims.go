package exchangeworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
)

// Claims reads a command's record from SkyMail (the claim check, e-skylab
// ADR 0104): the address a command is about never travels on RabbitMQ.
type Claims interface {
	// Claim is command id's record while the command is live;
	// ErrClaimGone when it is not any more, ErrClaimUnknown when SkyMail
	// has no such command, an *OpError (transient) otherwise.
	Claim(ctx context.Context, id uuid.UUID) (exchangecmd.Claim, error)
}

var (
	// ErrClaimGone: SkyMail answered 410: the command was taken back, its
	// expiry passed or it was answered. The worker applies nothing and
	// publishes nothing; the delivery is acked.
	ErrClaimGone = errors.New("exchange command no longer live")
	// ErrClaimUnknown: SkyMail answered 404: no such command (another
	// environment's, or a database restored from before it). To the DLQ,
	// without a result.
	ErrClaimUnknown = errors.New("exchange command unknown to SkyMail")
)

// The transient classes of reading a claim.
const (
	// ClassAPIUnavailable: SkyMail or Keycloak did not answer, or answered
	// 429 or 5xx.
	ClassAPIUnavailable = "api_unavailable"
	// ClassAPIUnauthorized: SkyMail refused the token (401), or Keycloak
	// gave none: the token is dropped and asked again.
	ClassAPIUnauthorized = "api_unauthorized"
	// ClassAPIForbidden: SkyMail answered 403: the worker's client lacks
	// skymail:exchange (Keycloak's set-up). Tried again, then the DLQ.
	ClassAPIForbidden = "api_forbidden"
)

// maxClaimAnswer bounds what is read of SkyMail's answer.
const maxClaimAnswer = 16 << 10

// APIClaims reads the claims from SkyMail's API (GET
// /v1/exchange-commands/{id}) with the worker's own service account
// (client credentials; ADR 0101's application permission skymail:exchange).
type APIClaims struct {
	base   string
	tokens *core.Tokens
	http   *http.Client
}

// NewAPIClaims asks SkyMail at api.URL with tokens of api's client.
func NewAPIClaims(api API, now func() time.Time) *APIClaims {
	client := core.NoRedirects(10 * time.Second)
	secret := api.secret
	return &APIClaims{
		base: strings.TrimRight(api.URL, "/"),
		tokens: &core.Tokens{
			TokenURL: api.TokenURL, ClientID: api.ClientID,
			Secret: func() string { return secret }, HTTP: client, Now: now,
		},
		http: client,
	}
}

// Claim asks SkyMail for id's record.
func (a *APIClaims) Claim(ctx context.Context, id uuid.UUID) (exchangecmd.Claim, error) {
	token, err := a.tokens.Token(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return exchangecmd.Claim{}, ctx.Err()
		}
		return exchangecmd.Claim{}, transient(ClassAPIUnauthorized)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+exchangecmd.ClaimPath(id), nil)
	if err != nil {
		return exchangecmd.Claim{}, transient(ClassProtocol)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return exchangecmd.Claim{}, ctx.Err()
		}
		return exchangecmd.Claim{}, transient(ClassAPIUnavailable)
	}
	defer resp.Body.Close()
	body := io.LimitReader(resp.Body, maxClaimAnswer)
	switch {
	case resp.StatusCode == http.StatusOK:
		var claim exchangecmd.Claim
		if err := json.NewDecoder(body).Decode(&claim); err != nil || claim.ID != id || !claim.Operation.Valid() || claim.Version < 1 {
			return exchangecmd.Claim{}, transient(ClassProtocol)
		}
		return claim, nil
	case resp.StatusCode == http.StatusGone:
		return exchangecmd.Claim{}, ErrClaimGone
	case resp.StatusCode == http.StatusNotFound:
		return exchangecmd.Claim{}, ErrClaimUnknown
	case resp.StatusCode == http.StatusUnauthorized:
		a.tokens.Invalidate()
		return exchangecmd.Claim{}, transient(ClassAPIUnauthorized)
	case resp.StatusCode == http.StatusForbidden:
		return exchangecmd.Claim{}, transient(ClassAPIForbidden)
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return exchangecmd.Claim{}, transient(ClassAPIUnavailable)
	}
	return exchangecmd.Claim{}, transient(ClassProtocol)
}

// FakeClaims are claims in memory (tests): what Put was given, live until
// Gone.
type FakeClaims struct {
	mu     sync.Mutex
	claims map[uuid.UUID]exchangecmd.Claim
	gone   map[uuid.UUID]bool
	// Fail, when set, is every Claim's answer.
	Fail error
	// Calls counts the Claim calls.
	Calls int
}

// NewFakeClaims is an empty set of claims.
func NewFakeClaims() *FakeClaims {
	return &FakeClaims{claims: map[uuid.UUID]exchangecmd.Claim{}, gone: map[uuid.UUID]bool{}}
}

// Put makes c a live claim.
func (f *FakeClaims) Put(c exchangecmd.Claim) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims[c.ID] = c
	delete(f.gone, c.ID)
}

// Gone makes id's claim no longer live (410).
func (f *FakeClaims) Gone(id uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gone[id] = true
}

// Claim is id's claim.
func (f *FakeClaims) Claim(_ context.Context, id uuid.UUID) (exchangecmd.Claim, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls++
	if f.Fail != nil {
		return exchangecmd.Claim{}, f.Fail
	}
	if f.gone[id] {
		return exchangecmd.Claim{}, ErrClaimGone
	}
	c, ok := f.claims[id]
	if !ok {
		return exchangecmd.Claim{}, ErrClaimUnknown
	}
	return c, nil
}

// API is where and as whom the worker reads the claims.
type API struct {
	// URL is SkyMail backend's base inside the Docker network
	// (http://<skymail-backend service>:3000).
	URL string
	// TokenURL is Keycloak's token endpoint of the realm
	// (KEYCLOAK_REALM_URL + /protocol/openid-connect/token); ClientID the
	// worker's client (skymail-exchange-worker).
	TokenURL string
	ClientID string
	secret   string
}

// String keeps the secret out of a log line.
func (a API) String() string { return "exchangeworker.API{client " + a.ClientID + "}" }

// GoString keeps %#v from printing the secret.
func (a API) GoString() string { return a.String() }

// The API's variables.
const (
	APIURLEnv       = "SKYMAIL_API_URL"
	RealmURLEnv     = "KEYCLOAK_REALM_URL"
	ClientIDEnv     = "KEYCLOAK_CLIENT_ID"
	ClientSecretEnv = "KEYCLOAK_CLIENT_SECRET"
)

// APIFromEnv reads SKYMAIL_API_URL, KEYCLOAK_REALM_URL, KEYCLOAK_CLIENT_ID
// (skymail-exchange-worker unset) and KEYCLOAK_CLIENT_SECRET. The error
// names the variable, never its value.
func APIFromEnv(getenv func(string) string) (API, error) {
	base, err := baseURL(getenv(APIURLEnv))
	if err != nil {
		return API{}, fmt.Errorf("%s (SkyMail inside the Docker network, http://<skymail-backend service>:3000): %w", APIURLEnv, err)
	}
	realm, err := baseURL(getenv(RealmURLEnv))
	if err != nil || !strings.Contains(realm, "/realms/") {
		return API{}, fmt.Errorf("%s must be the realm's URL (https://<keycloak>/realms/<realm>)", RealmURLEnv)
	}
	a := API{
		URL:      base,
		TokenURL: realm + "/protocol/openid-connect/token",
		ClientID: strings.TrimSpace(getenv(ClientIDEnv)),
		secret:   strings.TrimSpace(getenv(ClientSecretEnv)),
	}
	if a.ClientID == "" {
		a.ClientID = exchangecmd.WorkerClientID
	}
	if a.secret == "" {
		return API{}, fmt.Errorf("%s is required: the secret of %s", ClientSecretEnv, a.ClientID)
	}
	return a, nil
}

// baseURL checks an absolute http or https URL without credentials, query
// or fragment, and answers it without a trailing slash.
func baseURL(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("unset")
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("not an absolute http or https URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("must not carry credentials, a query or a fragment")
	}
	return strings.TrimRight(value, "/"), nil
}
