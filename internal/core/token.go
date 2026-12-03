// Package core asks core-backend with SkyMail's service account
// (skymail-service, client credentials; core docs/club-members.md): who a
// person is. Nothing core answers is written anywhere; names are kept in
// memory for a short while.
package core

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
)

// tokenMargin is how long before its expiry a token is dropped, so none is
// sent at the end of its life (core's internal/erasure/token.go).
const tokenMargin = 30 * time.Second

// maxTokenAnswer bounds what is read of the token endpoint's answer.
const maxTokenAnswer = 64 << 10

// Tokens is the service account's access token from Keycloak's token
// endpoint, kept until 30 seconds before it expires. A failure keeps
// nothing; Invalidate forgets the token when core refuses it.
//
// It never holds the secret: every token request reads it from Secret. The
// environment comes at deploy, so after a rotation of skymail-service's
// secret (ADR-0050) SkyMail is deployed again.
type Tokens struct {
	TokenURL string
	ClientID string
	Secret   func() string
	HTTP     *http.Client
	Now      func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

// Token is a kept token, or a new one.
func (t *Tokens) Token(ctx context.Context) (string, error) {
	now := t.Now()
	t.mu.Lock()
	if t.token != "" && now.Before(t.expires) {
		token := t.token
		t.mu.Unlock()
		return token, nil
	}
	t.token, t.expires = "", time.Time{}
	t.mu.Unlock()

	token, lifetime, err := t.fetch(ctx)
	if err != nil {
		return "", err
	}
	if keep := lifetime - tokenMargin; keep > 0 {
		t.mu.Lock()
		t.token, t.expires = token, now.Add(keep)
		t.mu.Unlock()
	}
	return token, nil
}

// Invalidate forgets the kept token.
func (t *Tokens) Invalidate() {
	t.mu.Lock()
	t.token, t.expires = "", time.Time{}
	t.mu.Unlock()
}

func (t *Tokens) fetch(ctx context.Context) (string, time.Duration, error) {
	secret := t.Secret()
	if secret == "" {
		return "", 0, errors.New("service token: KEYCLOAK_SERVICE_CLIENT_SECRET is empty")
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {t.ClientID},
		"client_secret": {secret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, errors.New("service token: the request could not be built")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := t.HTTP.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("service token: Keycloak did not answer (%s)", transportKind(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxTokenAnswer))
		return "", 0, fmt.Errorf("service token: Keycloak answered %d", resp.StatusCode)
	}
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTokenAnswer)).Decode(&body); err != nil || body.AccessToken == "" {
		return "", 0, errors.New("service token: Keycloak answered without a token")
	}
	return body.AccessToken, time.Duration(body.ExpiresIn) * time.Second, nil
}

// transportKind is what a transport error may be logged as: never the URL
// it names.
func transportKind(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "network"
	}
}
