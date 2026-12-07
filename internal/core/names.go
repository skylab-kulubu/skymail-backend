package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/outbound"
)

// DefaultServiceClientID is SkyMail's service account when
// KEYCLOAK_SERVICE_CLIENT_ID does not say.
const DefaultServiceClientID = "skymail-service"

const (
	// NamesTTL is how long a name, or core having none, is kept: a renamed
	// person shows their new name within it (ticket 39: short, personal
	// data kept the least).
	NamesTTL = 10 * time.Minute
	// askTimeout bounds what a list waits for core: past it the list comes
	// without names.
	askTimeout = 3 * time.Second
	// leaveAlone is how long core is not asked after a failure that gave
	// no Retry-After; maxLeaveAlone bounds a Retry-After.
	leaveAlone    = time.Minute
	maxLeaveAlone = 10 * time.Minute
	// maxKept bounds the names kept: far more than the club's addresses.
	maxKept = 5000
)

// Names are people's names from core, for DK's list of people (GET
// /v1/people). Make it with FromEnv.
type Names struct {
	client *Client
	now    func() time.Time
	logger zerolog.Logger

	// ask lets one question to core at a time: two lists opened together
	// do not ask twice, and core's budget (60 a minute) is spent once.
	ask sync.Mutex

	mu    sync.Mutex
	kept  map[string]kept
	until time.Time
}

type kept struct {
	name  string
	until time.Time
}

// Option changes Names.
type Option func(*Names)

// WithClock reads the time from now (tests).
func WithClock(now func() time.Time) Option { return func(n *Names) { n.now = now } }

// WithLogger writes the failures (a status and a code, never a person) to
// logger.
func WithLogger(logger zerolog.Logger) Option { return func(n *Names) { n.logger = logger } }

// FromEnv is Names asking core at CORE_URL (its Docker network address)
// with the token of KEYCLOAK_SERVICE_CLIENT_ID (skymail-service) from the
// realm at realmURL; nil without CORE_URL: lists come without names.
// value reads a setting (config.Value); the secret is read for every token.
func FromEnv(value func(string) string, realmURL string, opts ...Option) (*Names, error) {
	base := strings.TrimRight(strings.TrimSpace(value("CORE_URL")), "/")
	if base == "" {
		return nil, nil
	}
	if u, err := url.Parse(base); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("CORE_URL is not an http(s) address")
	}
	if strings.TrimSpace(value("KEYCLOAK_SERVICE_CLIENT_SECRET")) == "" {
		return nil, errors.New("CORE_URL needs KEYCLOAK_SERVICE_CLIENT_SECRET (skymail-service's secret)")
	}
	n := &Names{now: time.Now, logger: zerolog.Nop(), kept: map[string]kept{}}
	for _, opt := range opts {
		opt(n)
	}
	httpClient := NoRedirects(10 * time.Second)
	n.client = &Client{
		base:   base,
		http:   httpClient,
		tokens: ServiceTokens(value, realmURL, httpClient, n.now),
	}
	return n, nil
}

// NoRedirects is an HTTP client that answers within timeout and follows no
// redirect: the secret (token form) and the token go to the configured
// address only.
func NoRedirects(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     outbound.Ours(nil),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ServiceTokens is the token source of KEYCLOAK_SERVICE_CLIENT_ID
// (skymail-service) at the realm at realmURL; value reads a setting
// (config.Value), the secret for every token.
func ServiceTokens(value func(string) string, realmURL string, httpClient *http.Client, now func() time.Time) *Tokens {
	clientID := strings.TrimSpace(value("KEYCLOAK_SERVICE_CLIENT_ID"))
	if clientID == "" {
		clientID = DefaultServiceClientID
	}
	return &Tokens{
		TokenURL: strings.TrimRight(realmURL, "/") + "/protocol/openid-connect/token",
		ClientID: clientID,
		Secret:   func() string { return strings.TrimSpace(value("KEYCLOAK_SERVICE_CLIENT_SECRET")) },
		HTTP:     httpClient,
		Now:      now,
	}
}

// Client is the client Names asks core with: whether a person is a Member
// is asked with it too (an assignment, the nightly check), never from what
// Names keeps.
func (n *Names) Client() *Client { return n.client }

// Of are the names of subs core gives (a Member or YK it is not erasing),
// by subject. It never fails: when core cannot be asked, is being left
// alone (its Retry-After) or answers off the contract, the people it has
// no kept name for have none.
func (n *Names) Of(ctx context.Context, subs []string) map[string]string {
	out := map[string]string{}
	missing := n.lookup(subs, out)
	if len(missing) == 0 {
		return out
	}
	n.ask.Lock()
	defer n.ask.Unlock()
	// Another list may have asked while this one waited.
	missing = n.lookup(missing, out)
	if len(missing) == 0 || n.leftAlone() {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	for start := 0; start < len(missing); start += MaxResolve {
		batch := missing[start:min(start+MaxResolve, len(missing))]
		members, err := n.client.Resolve(ctx, batch)
		if err != nil {
			n.failed(err)
			return out
		}
		now := n.now()
		n.mu.Lock()
		if len(n.kept)+len(members) > maxKept {
			n.prune(now)
		}
		for _, m := range members {
			name := m.Name()
			n.kept[m.Sub] = kept{name: name, until: now.Add(NamesTTL)}
			if name != "" {
				out[m.Sub] = name
			}
		}
		n.mu.Unlock()
	}
	return out
}

// lookup puts the kept names of subs into out and answers the people it
// has nothing kept for, each once.
func (n *Names) lookup(subs []string, out map[string]string) []string {
	now := n.now()
	n.mu.Lock()
	defer n.mu.Unlock()
	// A name is kept NamesTTL and no longer, whether it is asked again or
	// not.
	n.dropExpired(now)
	var missing []string
	seen := map[string]bool{}
	for _, sub := range subs {
		if seen[sub] {
			continue
		}
		seen[sub] = true
		if id, err := uuid.Parse(sub); err != nil || id.String() != sub {
			// Not a subject as Keycloak writes it: core would refuse the
			// whole question for it.
			continue
		}
		k, ok := n.kept[sub]
		switch {
		case ok && now.Before(k.until):
			if k.name != "" {
				out[sub] = k.name
			}
		default:
			missing = append(missing, sub)
		}
	}
	return missing
}

func (n *Names) leftAlone() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.now().Before(n.until)
}

// failed leaves core alone for its Retry-After (a minute when it gave
// none, ten at most) and logs the failure without a person.
func (n *Names) failed(err error) {
	wait := leaveAlone
	var refused *StatusError
	if errors.As(err, &refused) && refused.RetryAfter > 0 {
		wait = min(refused.RetryAfter, maxLeaveAlone)
	}
	n.mu.Lock()
	n.until = n.now().Add(wait)
	n.mu.Unlock()
	n.logger.Warn().Str("error", err.Error()).Str("retry_in", fmt.Sprint(wait)).
		Msg("core: names not read; lists go without them")
}

// Forget drops what is kept of sub: their account is being erased (the
// Erasure command), so their name is not shown again from memory.
func (n *Names) Forget(sub string) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.kept, sub)
}

// dropExpired drops what has expired; n.mu is held.
func (n *Names) dropExpired(now time.Time) {
	for sub, k := range n.kept {
		if !now.Before(k.until) {
			delete(n.kept, sub)
		}
	}
}

// prune drops what has expired, and everything when that is not enough;
// n.mu is held.
func (n *Names) prune(now time.Time) {
	n.dropExpired(now)
	if len(n.kept) >= maxKept {
		n.kept = map[string]kept{}
	}
}
