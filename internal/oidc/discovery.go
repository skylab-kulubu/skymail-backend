// Bu paket skymail-backend ve skynotify-backend'de aynı içerikle durur; ortak
// Go modülü kurulunca oraya taşınacak (iki kopya o gün silinir).

package oidc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/outbound"
)

// ErrIssuerMismatch: the realm's discovery document names an issuer other
// than the configured one (OpenID Connect Discovery 1.0 §4.3: the two must be
// identical). Every token of the realm carries the published one, so the
// Verifier would refuse them all: a configuration error.
var ErrIssuerMismatch = errors.New("oidc: the realm's discovery document names another issuer")

const (
	// issuerRetryFirst and issuerRetryMax bound the wait between the
	// discovery attempts while the realm does not answer.
	issuerRetryFirst = time.Second
	issuerRetryMax   = time.Minute
	discoveryMaxBody = 1 << 20
)

// IssuerCheck compares the configured issuer with the one the realm's
// discovery document (<issuer>/.well-known/openid-configuration) names. Run
// asks until the realm answers; a realm that is down at start blocks nothing
// and is asked again. Err is ErrIssuerMismatch once the realm named another
// issuer, nil before an answer and after a matching one.
type IssuerCheck struct {
	issuer string
	url    string
	client *http.Client
	wait   func(attempt int) time.Duration

	mu  sync.Mutex
	err error
}

// NewIssuerCheck checks config.Issuer (its HTTPClient asks; one with a
// 5-second timeout when nil).
func NewIssuerCheck(config Config) *IssuerCheck {
	issuer := strings.TrimRight(strings.TrimSpace(config.Issuer), "/")
	client := config.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: keysFetchTimeout, Transport: outbound.Ours(nil)}
	}
	return &IssuerCheck{
		issuer: issuer,
		url:    issuer + "/.well-known/openid-configuration",
		client: client,
		wait:   issuerBackoff,
	}
}

// issuerBackoff doubles from issuerRetryFirst up to issuerRetryMax.
func issuerBackoff(attempt int) time.Duration {
	wait := issuerRetryFirst
	for i := 0; i < attempt && wait < issuerRetryMax; i++ {
		wait *= 2
	}
	return min(wait, issuerRetryMax)
}

// Run asks the realm until it answers or ctx ends. report, when set, hears
// every failed attempt (the realm unreachable, an unreadable answer) and the
// mismatch, never a matching answer.
func (c *IssuerCheck) Run(ctx context.Context, report func(error)) {
	for attempt := 0; ; attempt++ {
		err := c.Check(ctx)
		if err == nil || errors.Is(err, ErrIssuerMismatch) {
			if err != nil && report != nil {
				report(err)
			}
			return
		}
		if report != nil {
			report(err)
		}
		timer := time.NewTimer(c.wait(attempt))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// Check asks the realm once: nil when it names the configured issuer, an
// error wrapping ErrIssuerMismatch when it names another (kept for Err), any
// other error when it could not be read.
func (c *IssuerCheck) Check(ctx context.Context) error {
	published, err := c.published(ctx)
	if err != nil {
		return err
	}
	if published != c.issuer {
		err := fmt.Errorf("%w: configured %q, published %q", ErrIssuerMismatch, c.issuer, published)
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		return err
	}
	c.mu.Lock()
	c.err = nil
	c.mu.Unlock()
	return nil
}

// Err is the mismatch the realm's last answer showed; nil before any answer
// and after a matching one. A readiness check that turns red on it.
func (c *IssuerCheck) Err() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *IssuerCheck) published(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, keysFetchTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return "", err
	}
	response, err := c.client.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("oidc: discovery answered %d", response.StatusCode)
	}
	var document struct {
		Issuer string `json:"issuer"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, discoveryMaxBody)).Decode(&document); err != nil {
		return "", fmt.Errorf("oidc: discovery could not be read: %w", err)
	}
	if document.Issuer == "" {
		return "", errors.New("oidc: discovery names no issuer")
	}
	return document.Issuer, nil
}
