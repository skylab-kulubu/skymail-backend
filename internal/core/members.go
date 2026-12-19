package core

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
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/skylab-kulubu/skymail-backend/internal/strictjson"
)

// ResolvePath is core's "who a person is" (docs/club-members.md); its
// permission is core's members:read, given to skymail-service alone.
const ResolvePath = "/v1/members/resolve"

// MaxResolve is the most people core takes in one question.
const MaxResolve = 100

// SearchPath is core's "which Members a name finds" (docs/club-members.md),
// the same permission (members:read).
const SearchPath = "/v1/members"

// MaxSearch is the most Members core answers for one search.
const MaxSearch = 20

const (
	// maxAnswer bounds what is read of an answer: a hundred people with
	// their names fit many times over.
	maxAnswer = 1 << 20
	// maxProblem bounds what is read of a refusal for its code.
	maxProblem = 4 << 10
)

// codePattern is the shape of core's problem codes: a refusal's code is
// kept only when it is one, never free text.
var codePattern = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,79}$`)

// Member is core's answer about one person.
type Member struct {
	Sub string `json:"sub"`
	// Found false: core does not answer for them (erased, unknown, a
	// service account). Erasing: core is erasing them; no names.
	Found     bool   `json:"found"`
	Erasing   bool   `json:"erasing"`
	Member    bool   `json:"member"`
	YK        bool   `json:"yk"`
	Enabled   bool   `json:"enabled"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
}

// Name is "Ad Soyad": only for a Member or YK core is not erasing, as core
// gives names; "" for anyone else.
func (m Member) Name() string {
	if !m.Found || m.Erasing || (!m.Member && !m.YK) {
		return ""
	}
	return strings.TrimSpace(strings.Join(strings.Fields(m.FirstName+" "+m.LastName), " "))
}

// StatusError is core answering something other than 200: its status, its
// problem code and how long it asked to be left alone. Never a person.
type StatusError struct {
	Status     int
	Code       string
	RetryAfter time.Duration
}

func (e *StatusError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("core answered %d %s", e.Status, e.Code)
	}
	return fmt.Sprintf("core answered %d", e.Status)
}

// Client asks core with the service account's token.
type Client struct {
	base   string
	tokens *Tokens
	http   *http.Client
}

// Resolve asks core about 1 to MaxResolve people (lower-case subjects, each
// once): one answer each, in the order asked. Any error is no answer for
// anyone, and names nobody.
func (c *Client) Resolve(ctx context.Context, subs []string) ([]Member, error) {
	if len(subs) == 0 || len(subs) > MaxResolve {
		return nil, fmt.Errorf("members resolve: %d people, want 1 to %d", len(subs), MaxResolve)
	}
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(map[string][]string{"subs": subs})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+ResolvePath, bytes.NewReader(raw))
	if err != nil {
		return nil, errors.New("members resolve: the request could not be built")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("members resolve: core did not answer (%s)", transportKind(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("members resolve: %w", c.refused(resp))
	}
	return readResolved(resp.Body, subs)
}

// Only an explicit found:false is evidence of an unknown account. A missing
// or null flag must never authorize erasure through a bool's zero value. A
// field core adds later is left alone: it must not stop the hourly check, the
// names or an erasure.
func readResolved(body io.Reader, subs []string) ([]Member, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxAnswer+1))
	if err != nil || len(raw) > maxAnswer {
		return nil, errors.New("members resolve: incomplete answer")
	}
	root, ok := strictjson.Open(raw, []string{"results"})
	var rows []json.RawMessage
	if !ok || json.Unmarshal(root["results"], &rows) != nil || len(rows) != len(subs) {
		return nil, errors.New("members resolve: core did not answer about everyone asked about")
	}
	results := make([]Member, len(subs))
	for i, row := range rows {
		fields, ok := strictjson.Open(row, []string{"sub", "found"})
		var m Member
		if !ok || string(fields["found"]) == "null" || json.Unmarshal(row, &m) != nil || m.Sub != subs[i] {
			return nil, errors.New("members resolve: core did not confirm account status")
		}
		// Go matches a key of another case; only the contract's own spelling
		// may decide.
		for _, key := range []string{"sub", "found", "member", "yk", "enabled", "erasing", "firstName", "lastName"} {
			for name, value := range fields {
				if strings.EqualFold(name, key) && (name != key || string(value) == "null") {
					return nil, errors.New("members resolve: unreadable status field")
				}
			}
		}
		if (!m.Found && m.Erasing) || ((!m.Found || m.Erasing) && (m.Enabled || m.Member || m.YK || m.FirstName != "" || m.LastName != "")) {
			return nil, errors.New("members resolve: inconsistent account status")
		}
		results[i] = m
	}
	return results, nil
}

// refused is core's answer other than 200: its status, problem code and
// Retry-After. A 401 drops the token: it expired early or the secret
// rotated, and the next question asks for a new one.
func (c *Client) refused(resp *http.Response) *StatusError {
	refused := &StatusError{Status: resp.StatusCode, RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	var problem struct {
		Code string `json:"code"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, maxProblem)).Decode(&problem) == nil && codePattern.MatchString(problem.Code) {
		refused.Code = problem.Code
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswer))
	if resp.StatusCode == http.StatusUnauthorized {
		c.tokens.Invalidate()
	}
	return refused
}

// Found is a Member core's search answered: enabled, not being erased.
type Found struct {
	Sub       string `json:"sub"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
	YK        bool   `json:"yk"`
	// SchoolEmail is the school e-mail as core masks it
	// (a***@std.yildiz.edu.tr); "" when core holds none.
	SchoolEmail string `json:"schoolEmail"`
}

// Search asks core for the enabled Members whose names hold every word of
// q, at most limit (1 to MaxSearch), in core's order (family name, given
// name). Nothing is kept. Any error is no answer, and carries neither the
// search nor a person.
func (c *Client) Search(ctx context.Context, q string, limit int) ([]Found, error) {
	if limit < 1 || limit > MaxSearch {
		return nil, fmt.Errorf("members search: limit %d, want 1 to %d", limit, MaxSearch)
	}
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return nil, err
	}
	query := url.Values{"q": {q}, "limit": {strconv.Itoa(limit)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+SearchPath+"?"+query.Encode(), nil)
	if err != nil {
		return nil, errors.New("members search: the request could not be built")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("members search: core did not answer (%s)", transportKind(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("members search: %w", c.refused(resp))
	}
	var answer struct {
		Members *[]Found `json:"members"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&answer); err != nil || answer.Members == nil {
		return nil, errors.New("members search: core's answer is not the contract's JSON")
	}
	members := *answer.Members
	if len(members) > limit {
		return nil, errors.New("members search: core answered more than asked")
	}
	for _, m := range members {
		if !subject(m.Sub) {
			return nil, errors.New("members search: core answered someone who is not a subject")
		}
		if !masked(m.SchoolEmail) {
			// Never pass on an address in full: core masks it.
			return nil, errors.New("members search: core answered a school e-mail that is not masked")
		}
	}
	return members, nil
}

// masked reports whether a school e-mail is empty or masked as core masks
// it: one character, "***", the domain.
func masked(s string) bool {
	if s == "" {
		return true
	}
	at := strings.LastIndex(s, "@")
	if at < 1 || !strings.HasSuffix(s[:at], "***") {
		return false
	}
	return utf8.RuneCountInString(s[:at]) == 4
}

// subject reports whether s is a subject as Keycloak writes it.
func subject(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id.String() == s && id != uuid.Nil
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

// YKPath is core's "who is in YK" (docs/club-members.md), the same
// permission (members:read).
const YKPath = "/v1/members/yk"

const (
	// ykPage is how many people one page of YKPath asks for (core: 1–200).
	ykPage = 200
	// maxYKPages bounds the pages read: far more than YK ever is.
	maxYKPages = 10
)

// YKMember is one person core has in YK: everyone in a YK root's tree, each
// once, a disabled account with Enabled false; nobody core is erasing.
type YKMember struct {
	Sub       string `json:"sub"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
	Enabled   bool   `json:"enabled"`
}

// YK asks core for everyone in YK, every page (ordered by subject). Nothing
// is kept. Any error is no answer for anyone, and names nobody.
func (c *Client) YK(ctx context.Context) ([]YKMember, error) {
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return nil, err
	}
	out := []YKMember{}
	after := ""
	for range maxYKPages {
		query := url.Values{"limit": {strconv.Itoa(ykPage)}}
		if after != "" {
			query.Set("after", after)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+YKPath+"?"+query.Encode(), nil)
		if err != nil {
			return nil, errors.New("members yk: the request could not be built")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, fmt.Errorf("members yk: core did not answer (%s)", transportKind(err))
		}
		if resp.StatusCode != http.StatusOK {
			refused := c.refused(resp)
			resp.Body.Close()
			return nil, fmt.Errorf("members yk: %w", refused)
		}
		var answer struct {
			Members *[]YKMember `json:"members"`
			Next    *string     `json:"next"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&answer)
		resp.Body.Close()
		if err != nil || answer.Members == nil {
			return nil, errors.New("members yk: core's answer is not the contract's JSON")
		}
		if len(*answer.Members) > ykPage {
			return nil, errors.New("members yk: core answered more than asked")
		}
		for _, m := range *answer.Members {
			if !subject(m.Sub) || m.Sub <= after {
				return nil, errors.New("members yk: core answered someone who is not a subject, or out of order")
			}
			after = m.Sub
			out = append(out, m)
		}
		if answer.Next == nil {
			return out, nil
		}
		if !subject(*answer.Next) || *answer.Next < after {
			return nil, errors.New("members yk: core's next page is not after its last person")
		}
		after = *answer.Next
	}
	return nil, errors.New("members yk: more pages than YK ever has")
}
