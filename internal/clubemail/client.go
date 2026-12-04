// Package clubemail keeps the club address on its owner's Keycloak account
// as their Club e-mail (clubEmail) while it is active (ticket 32; the club
// e-mail design K6, K11, §5; ADR-0100's 2026-12-03 addendum). SkyMail is the
// source: a transition writes what it wants in club_email_sync, in its own
// transaction (internal/addresses); the worker writes it to Keycloak's
// sky-club-email API (e-skylab-keycloak docs/sky-club-email-api.md) with
// skymail-service's token and its club-email:write permission; every night
// the reconciliation compares Keycloak's list with the active addresses.
// SKYMAIL_CLUB_EMAIL_SYNC turns it off, makes it count only (dry-run) or on.
// No log line, metric or audit line names an address.
package clubemail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/core"
)

// APIPath is the sky-club-email API under a realm (/realms/{realm}).
const APIPath = "/sky-club-email/v1"

// MaxPage is the most accounts Keycloak's list answers at once.
const MaxPage = 500

const (
	// requestTimeout bounds one request (the ownership lock waits 5 s).
	requestTimeout = 15 * time.Second
	// maxProblem bounds what is read of a refusal for its code.
	maxProblem = 4 << 10
	// maxList bounds one page of the list: 500 accounts, an address of at
	// most 320 characters each, and the values an account carries by hand.
	maxList = 8 << 20
)

// The classes of a failure that is not one of Keycloak's problem codes.
const (
	ClassNetwork    = "network"
	ClassTimeout    = "timeout"
	ClassToken      = "token"
	ClassServer     = "server_error"
	ClassUnexpected = "unexpected_answer"
)

// The problem codes of the API SkyMail acts on (the rest are classes too).
const (
	CodeRateLimited          = "rate_limited"
	CodeOwnershipUnavailable = "ownership_unavailable"
	CodeInvalidToken         = "invalid_token"
)

// classPattern is the shape of a class: Keycloak's problem codes are kept
// only when they are one, never free text.
var classPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Error is a request Keycloak did not take: its status (0 when it gave no
// answer), the class of the failure and how long it asked to be left alone.
// It never names a person or an address.
type Error struct {
	Status     int
	Class      string
	RetryAfter time.Duration
	why        string
}

func (e *Error) Error() string {
	if e.why != "" {
		return "club e-mail: " + e.why
	}
	if e.Status == 0 {
		return "club e-mail: Keycloak did not answer (" + e.Class + ")"
	}
	return fmt.Sprintf("club e-mail: Keycloak answered %d %s", e.Status, e.Class)
}

// ClassOf is the class of err: an *Error's, else unexpected_answer.
func ClassOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Class
	}
	return ClassUnexpected
}

// Entry is one value of Keycloak's list: an account and a Club e-mail it
// carries.
type Entry struct {
	Sub     string `json:"sub"`
	Address string `json:"address"`
}

// Client calls the sky-club-email API with the service account's token.
type Client struct {
	base   string
	tokens *core.Tokens
	http   *http.Client
}

// NewClient calls the API under realmURL (<keycloak>/realms/<realm>) with
// tokens.
func NewClient(realmURL string, tokens *core.Tokens, httpClient *http.Client) *Client {
	return &Client{base: strings.TrimRight(realmURL, "/") + APIPath, tokens: tokens, http: httpClient}
}

// FromEnv is the client SKYMAIL_CLUB_EMAIL_SYNC (dry-run, on) needs:
// Keycloak at KEYCLOAK_INTERNAL_URL (required: its base inside the Docker
// network, the call does not go through the edge; ADR-0016), in the realm
// realmURL names, with KEYCLOAK_SERVICE_CLIENT_ID's token from the same
// Keycloak. Its errors name the variables, never a value.
func FromEnv(value func(string) string, realmURL string) (*Client, error) {
	_, realm, ok := strings.Cut(strings.TrimRight(realmURL, "/"), "/realms/")
	if !ok || realm == "" || strings.Contains(realm, "/") {
		return nil, errors.New("KEYCLOAK_REALM_URL is not <keycloak>/realms/<realm>")
	}
	base, err := ParseInternalURL(value("KEYCLOAK_INTERNAL_URL"))
	if err != nil {
		return nil, err
	}
	if base == "" {
		return nil, errors.New("SKYMAIL_CLUB_EMAIL_SYNC needs KEYCLOAK_INTERNAL_URL (Keycloak inside the Docker network, http://<keycloak service>:8080)")
	}
	if strings.TrimSpace(value("KEYCLOAK_SERVICE_CLIENT_SECRET")) == "" {
		return nil, errors.New("SKYMAIL_CLUB_EMAIL_SYNC needs KEYCLOAK_SERVICE_CLIENT_SECRET (skymail-service's secret)")
	}
	at := base + "/realms/" + realm
	httpClient := core.NoRedirects(requestTimeout)
	return NewClient(at, core.ServiceTokens(value, at, httpClient, time.Now), httpClient), nil
}

// ParseInternalURL checks KEYCLOAK_INTERNAL_URL: "" when it is unset,
// otherwise Keycloak's base, an absolute http(s) URL without credentials,
// query, /realms or /admin, e.g. http://keycloak:8080.
func ParseInternalURL(raw string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return "", nil
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" {
		return "", errors.New("KEYCLOAK_INTERNAL_URL must be an absolute http or https URL, e.g. http://<keycloak service>:8080")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("KEYCLOAK_INTERNAL_URL must not carry credentials, a query or a fragment")
	}
	for _, segment := range strings.Split(u.Path, "/") {
		if segment == "realms" || segment == "admin" {
			return "", errors.New("KEYCLOAK_INTERNAL_URL is Keycloak's base URL; SkyMail adds /realms/<realm> itself")
		}
	}
	return base, nil
}

// Put writes address as sub's Club e-mail; check only checks it may
// (nothing is written: the dry run). nil: written, already so, or (check)
// it may be.
func (c *Client) Put(ctx context.Context, sub, address string, check bool) error {
	body, err := json.Marshal(map[string]string{"address": address})
	if err != nil {
		return err
	}
	target := c.base + "/users/" + url.PathEscape(sub)
	if check {
		target += "?check=true"
	}
	resp, err := c.do(ctx, http.MethodPut, target, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return c.refused(resp)
}

// Delete takes address off sub's account when it is still its Club e-mail
// there. nil: gone, never there, or sub is nobody.
func (c *Client) Delete(ctx context.Context, sub, address string) error {
	target := c.base + "/users/" + url.PathEscape(sub) + "?address=" + url.QueryEscape(address)
	resp, err := c.do(ctx, http.MethodDelete, target, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return c.refused(resp)
}

// List is the page of accounts with a Club e-mail after the account after
// ("": the first page), at most max accounts, each with all of its values:
// an empty page is the end.
func (c *Client) List(ctx context.Context, after string, max int) ([]Entry, error) {
	query := url.Values{"max": {strconv.Itoa(max)}}
	if after != "" {
		query.Set("after", after)
	}
	resp, err := c.do(ctx, http.MethodGet, c.base+"/users?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, c.refused(resp)
	}
	var page []Entry
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxList)).Decode(&page); err != nil {
		return nil, &Error{Status: resp.StatusCode, Class: ClassUnexpected, why: "Keycloak's list is not the contract's JSON"}
	}
	for _, e := range page {
		if e.Sub == "" || e.Address == "" {
			return nil, &Error{Status: resp.StatusCode, Class: ClassUnexpected, why: "Keycloak's list has an entry without sub or address"}
		}
	}
	return page, nil
}

func (c *Client) do(ctx context.Context, method, target string, body []byte) (*http.Response, error) {
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return nil, &Error{Class: ClassToken, why: err.Error()}
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, &Error{Class: ClassUnexpected, why: "the request could not be built"}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		class := ClassNetwork
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			class = ClassTimeout
		}
		var timeout interface{ Timeout() bool }
		if errors.As(err, &timeout) && timeout.Timeout() {
			class = ClassTimeout
		}
		return nil, &Error{Class: class}
	}
	return resp, nil
}

// refused is resp's refusal: its problem code as the class (server_error
// or http_<status> without one) and its Retry-After.
func (c *Client) refused(resp *http.Response) error {
	e := &Error{Status: resp.StatusCode, RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	var problem struct {
		Code string `json:"code"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, maxProblem)).Decode(&problem) == nil && classPattern.MatchString(problem.Code) {
		e.Class = problem.Code
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxProblem))
	if e.Class == "" {
		if resp.StatusCode >= 500 {
			e.Class = ClassServer
		} else {
			e.Class = fmt.Sprintf("http_%d", resp.StatusCode)
		}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		// The token expired early, was revoked, or the secret rotated.
		c.tokens.Invalidate()
	}
	return e
}

// retryAfter is a Retry-After in seconds; 0 when there is none or it is a
// date.
func retryAfter(raw string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}
