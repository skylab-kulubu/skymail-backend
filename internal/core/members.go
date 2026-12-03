package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ResolvePath is core's "who a person is" (docs/club-members.md); its
// permission is core's members:read, given to skymail-service alone.
const ResolvePath = "/v1/members/resolve"

// MaxResolve is the most people core takes in one question.
const MaxResolve = 100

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
		refused := &StatusError{Status: resp.StatusCode, RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
		var problem struct {
			Code string `json:"code"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, maxProblem)).Decode(&problem) == nil && codePattern.MatchString(problem.Code) {
			refused.Code = problem.Code
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswer))
		if resp.StatusCode == http.StatusUnauthorized {
			// The token expired early or the secret rotated: the next
			// question asks for a new one.
			c.tokens.Invalidate()
		}
		return nil, fmt.Errorf("members resolve: %w", refused)
	}
	var answer struct {
		Results *[]Member `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&answer); err != nil || answer.Results == nil {
		return nil, errors.New("members resolve: core's answer is not the contract's JSON")
	}
	results := *answer.Results
	if len(results) != len(subs) {
		return nil, errors.New("members resolve: core did not answer about everyone asked about")
	}
	for i, m := range results {
		if m.Sub != subs[i] {
			return nil, errors.New("members resolve: core answered about someone else")
		}
	}
	return results, nil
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
