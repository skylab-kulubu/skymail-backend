// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/bouncereader/graph.go dosyasından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package graph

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
)

// PageSize is how many messages one page of the reader's list asks for.
const PageSize = 50

// The bounds of one answer: a page of messages without their bodies, and one
// message's body (the reader keeps 100 KB of its text; a longer one is cut
// off, a body past MaxBody is not read and the message is indexed without
// it).
const (
	maxPage = 16 << 20
	MaxBody = 16 << 20
	maxMeta = 1 << 20
)

// requestTimeout bounds one Graph request.
const requestTimeout = time.Minute

// Retrying: a request Graph throttles (429) or that it cannot serve right now
// (502, 503, 504), or that does not reach it, is tried again up to
// maxAttempts times in all, after Graph's Retry-After or, without one, 1, 2,
// 4 s. A Retry-After longer than maxRetryWait is not waited for: the error
// goes back and the next poll tries again.
const (
	maxAttempts  = 4
	maxRetryWait = 2 * time.Minute
)

// TokenSource is the application's Graph token (msauth.TokenSource).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
	Invalidate(token string)
}

// StaticToken is a token that never changes: the fake Graph's.
type StaticToken string

// Token returns the token.
func (t StaticToken) Token(context.Context) (string, error) { return string(t), nil }

// Invalidate does nothing.
func (StaticToken) Invalidate(string) {}

// Client is the info@ mailbox through Graph. Every request asks for
// immutable ids (Prefer: IdType="ImmutableId"), so an item keeps its id when
// it is moved between folders.
type Client struct {
	base   string
	tokens TokenSource
	http   *http.Client
	sleep  func(ctx context.Context, d time.Duration) error
}

// Option changes a Client.
type Option func(*Client)

// WithSleep waits with sleep instead of the clock (tests).
func WithSleep(sleep func(ctx context.Context, d time.Duration) error) Option {
	return func(c *Client) { c.sleep = sleep }
}

// NewClient is Graph at base (DefaultURL, or the fake's) with tokens; client
// nil is a plain http.Client.
func NewClient(base string, tokens TokenSource, client *http.Client, opts ...Option) *Client {
	if client == nil {
		client = &http.Client{}
	}
	c := &Client{base: strings.TrimRight(base, "/"), tokens: tokens, http: client, sleep: sleepContext}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Error is Graph's refusal: its HTTP status and error code, never its
// message (it can quote an address).
type Error struct {
	Status int
	Code   string
	// RetryAfter is Graph's Retry-After, when it gave one.
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("graph: %d", e.Status)
	}
	return fmt.Sprintf("graph: %d %s", e.Status, e.Code)
}

// ErrGone says the item is no longer in the mailbox.
var ErrGone = errors.New("graph: the item is gone")

// ErrTooLarge says Graph's answer was larger than SkyMail reads.
var ErrTooLarge = errors.New("graph: the answer is larger than SkyMail reads")

// ErrForeignLink is a next link that does not point at Graph: the token
// never goes anywhere else.
var ErrForeignLink = errors.New("graph: a link that is not Graph's")

// errorCode keeps a Graph error code only if it looks like one.
var errorCode = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.]{0,63}$`)

// listSelect are the properties of a listed message the reader reads; the
// body is fetched alone, for a message not seen before.
var listSelect = strings.Join([]string{
	"id", "internetMessageId", "receivedDateTime", "isDraft", "parentFolderId", "subject",
	"from", "sender", "toRecipients", "ccRecipients", "bccRecipients", "bodyPreview",
	"hasAttachments", "importance", "internetMessageHeaders",
}, ",")

// expandProperties asks for the extended properties the reader reads.
func expandProperties() string {
	parts := make([]string, len(ReadProperties))
	for i, id := range ReadProperties {
		parts[i] = "id eq '" + id + "'"
	}
	return "singleValueExtendedProperties($filter=" + strings.Join(parts, " or ") + ")"
}

func (c *Client) user(mailbox string) string {
	return c.base + "/users/" + url.PathEscape(mailbox)
}

// MessagesSince is the link of the first page of the mailbox's messages
// received at or after since, oldest first: the whole mailbox, every folder
// (SPEC §6.1: no folder query, no delta, no $search).
func (c *Client) MessagesSince(mailbox string, since time.Time) string {
	q := url.Values{}
	q.Set("$filter", "receivedDateTime ge "+since.UTC().Format(time.RFC3339))
	q.Set("$orderby", "receivedDateTime asc")
	q.Set("$select", listSelect)
	q.Set("$expand", expandProperties())
	q.Set("$top", strconv.Itoa(PageSize))
	return c.user(mailbox) + "/messages?" + q.Encode()
}

// MessagePage is one page of a message list: its messages and the next
// page's link, "" on the last.
type MessagePage struct {
	Messages []Message `json:"value"`
	Next     string    `json:"@odata.nextLink"`
}

// Messages reads one page of a list: link is MessagesSince's or a page's
// Next.
func (c *Client) Messages(ctx context.Context, link string) (MessagePage, error) {
	if !strings.HasPrefix(link, c.base+"/") {
		return MessagePage{}, ErrForeignLink
	}
	body, err := c.get(ctx, link, maxPage, "")
	if err != nil {
		return MessagePage{}, err
	}
	var page MessagePage
	if err := json.Unmarshal(body, &page); err != nil {
		return MessagePage{}, errors.New("graph: a message page that is not JSON")
	}
	if page.Next != "" && !strings.HasPrefix(page.Next, c.base+"/") {
		return MessagePage{}, ErrForeignLink
	}
	return page, nil
}

// BodyText is a message's body as plain text: Graph converts an HTML body
// when asked (Prefer: outlook.body-content-type="text"); one that comes as
// HTML anyway is converted here. ErrGone when the message is no longer
// there, ErrTooLarge past MaxBody.
func (c *Client) BodyText(ctx context.Context, mailbox, id string) (string, error) {
	link := c.user(mailbox) + "/messages/" + url.PathEscape(id) + "?$select=body"
	raw, err := c.get(ctx, link, MaxBody, `outlook.body-content-type="text"`)
	if err != nil {
		return "", err
	}
	var m Message
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", errors.New("graph: a message that is not JSON")
	}
	if m.Body == nil {
		return "", nil
	}
	if strings.EqualFold(m.Body.ContentType, "html") {
		return HTMLText(m.Body.Content), nil
	}
	return m.Body.Content, nil
}

// FolderID is the id of one of the mailbox's well-known folders (FolderJunk,
// FolderSentItems …).
func (c *Client) FolderID(ctx context.Context, mailbox, wellKnown string) (string, error) {
	link := c.user(mailbox) + "/mailFolders/" + url.PathEscape(wellKnown) + "?$select=id"
	raw, err := c.get(ctx, link, maxMeta, "")
	if err != nil {
		return "", err
	}
	var folder struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &folder); err != nil || folder.ID == "" {
		return "", errors.New("graph: a folder without an id")
	}
	return folder.ID, nil
}

// get makes a GET with the application's token, retrying as the package
// comment says, and reads at most limit bytes of the answer. A 404 is
// ErrGone.
func (c *Client) get(ctx context.Context, link string, limit int64, prefer string) ([]byte, error) {
	body, err := c.do(ctx, http.MethodGet, link, nil, limit, prefer)
	var refused *Error
	if errors.As(err, &refused) && refused.Status == http.StatusNotFound {
		return nil, ErrGone
	}
	return body, err
}

// do sends one request, again when it may: after a throttle, an
// unavailable Graph or a failed connection (idempotent requests only, which
// is every request the reader makes), and once with a new token after a 401.
func (c *Client) do(ctx context.Context, method, link string, payload []byte, limit int64, prefer string) ([]byte, error) {
	renewed := false
	for attempt := 1; ; attempt++ {
		body, token, err := c.once(ctx, method, link, payload, limit, prefer)
		if err == nil {
			return body, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var refused *Error
		isGraph := errors.As(err, &refused)
		if isGraph && refused.Status == http.StatusUnauthorized && !renewed {
			// The token may have been revoked or expired early: a new one,
			// once.
			c.tokens.Invalidate(token)
			renewed = true
			attempt--
			continue
		}
		retry := !isGraph && !errors.Is(err, ErrTooLarge) && !errors.Is(err, ErrToken)
		wait := time.Duration(1<<(attempt-1)) * time.Second
		if isGraph {
			switch refused.Status {
			case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
				retry = true
				if refused.RetryAfter > 0 {
					wait = refused.RetryAfter
				}
			}
		}
		if !retry || attempt >= maxAttempts || wait > maxRetryWait {
			return nil, err
		}
		if err := c.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// ErrToken marks a failure to get a token (msauth already tried; its error
// names no secret).
var ErrToken = errors.New("graph token")

func (c *Client) once(ctx context.Context, method, link string, payload []byte, limit int64, prefer string) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrToken, err)
	}
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, link, reader)
	if err != nil {
		return nil, token, errors.New("graph: a link that is not a URL")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	// One Prefer header, its preferences separated by commas (RFC 7240).
	prefs := `IdType="ImmutableId"`
	if prefer != "" {
		prefs += ", " + prefer
	}
	req.Header.Set("Prefer", prefs)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Without the URL: only that Graph did not answer.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, token, fmt.Errorf("graph: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var parsed struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &parsed)
		refused := &Error{Status: resp.StatusCode, RetryAfter: retryAfter(resp.Header.Get("Retry-After"), time.Now())}
		if errorCode.MatchString(parsed.Error.Code) {
			refused.Code = parsed.Error.Code
		}
		return nil, token, refused
	}
	var body bytes.Buffer
	n, err := io.Copy(&body, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, token, fmt.Errorf("graph: read the answer: %w", err)
	}
	if n > limit {
		return nil, token, ErrTooLarge
	}
	return body.Bytes(), token, nil
}

// retryAfter reads a Retry-After header: seconds, or an HTTP date.
func retryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}
