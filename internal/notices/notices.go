// Package notices tells a person, through SkyNotify, that their club
// address was added to their account (it became active) or taken off it
// (released): ticket 35, Yusuf's decision of 2026-12-03. The transition
// queues the notice in its own transaction (address_notices); the worker
// sends it with skymail-service's token as a Notification (skynotify-backend
// docs/notifications.md: POST /v1/notifications, skynotify:notifications:send)
// to the person's Primary e-mail, which SkyNotify reads from Keycloak. The
// notice carries the address and nothing of the mail. A notice that fails
// is tried again; its Idempotency-Key (the address, the transition and its
// version) keeps SkyNotify from sending it twice. The address stays as it
// is whatever happens to its notice.
//
// The new mail notices (ticket 19, package mailnotify) go through the same
// queue, worker and client: the person's daily digest, their instant notice
// and YK's daily count of info@ / Sahipsiz, each with its variables (counts,
// senders and subjects: never a body or an attachment).
package notices

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/core"
)

// The Notification types (SkyNotify's Template seed, skynotify-frontend
// emails/skymail-club-address-*.tsx): required, e-mail only, the system
// lane. Their one variable is ClubAddress.
const (
	TypeAdded   = "skymail.club-address-added"
	TypeRemoved = "skymail.club-address-removed"
)

// The new mail notices' kinds (address_notices.kind) and Notification types
// (ticket 19; SkyNotify's Template seed, skynotify-frontend
// emails/skymail-*.tsx): optional, e-mail only, the system lane. SkyMail
// keeps the person's choice (mailnotify): a notice queued is one the person
// asked for, sent with allowed_channels ["email"].
const (
	KindDigest     = "mail_digest"
	KindNew        = "mail_new"
	KindTeamDigest = "team_digest"

	TypeDigest     = "skymail.digest"
	TypeNew        = "skymail.new"
	TypeTeamDigest = "skymail.team-digest"
)

// YK's warning that info@ is getting full (ticket 20, SPEC §10; package
// mailboxsize): to every YK member with an active address, whatever their
// choice of new mail notices; e-mail only. Its variables are the size, the
// quota and the percent.
const (
	KindMailboxSize = "mailbox_size"
	TypeMailboxSize = "skymail.mailbox-size"
)

// TypeOf is the Notification type of a notice of kind (addresses.Notice…,
// Kind…).
func TypeOf(kind string) string {
	switch kind {
	case KindMailboxSize:
		return TypeMailboxSize
	case addresses.NoticeReleased:
		return TypeRemoved
	case KindDigest:
		return TypeDigest
	case KindNew:
		return TypeNew
	case KindTeamDigest:
		return TypeTeamDigest
	}
	return TypeAdded
}

// isMail says kind is a new mail notice (ticket 19), not an address one.
func isMail(kind string) bool {
	return kind == KindDigest || kind == KindNew || kind == KindTeamDigest
}

// NotifyPath is SkyNotify's route for a service's Notification.
const NotifyPath = "/v1/notifications"

const (
	// maxAnswer bounds what is read of SkyNotify's answer.
	maxAnswer = 64 << 10
	// sendTimeout bounds one notice's request.
	sendTimeout = 15 * time.Second
)

var codePattern = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,79}$`)

// Error is SkyNotify not taking a notice: its status and problem code (never
// a person), and whether trying again may help.
type Error struct {
	Status    int
	Code      string
	Permanent bool
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("SkyNotify answered %d %s", e.Status, e.Code)
	}
	return fmt.Sprintf("SkyNotify answered %d", e.Status)
}

// Client sends Notifications to SkyNotify at its Docker network address
// with the service account's token.
type Client struct {
	base   string
	tokens *core.Tokens
	http   *http.Client
}

// NewClient sends to SkyNotify at base with tokens.
func NewClient(base string, tokens *core.Tokens, httpClient *http.Client) *Client {
	return &Client{base: strings.TrimRight(base, "/"), tokens: tokens, http: httpClient}
}

// FromEnv is the client of SKYNOTIFY_URL (SkyNotify's Docker network
// address) with KEYCLOAK_SERVICE_CLIENT_ID's token from the realm at
// realmURL; nil without SKYNOTIFY_URL: notices are queued and wait.
func FromEnv(value func(string) string, realmURL string) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(value("SKYNOTIFY_URL")), "/")
	if base == "" {
		return nil, nil
	}
	if u, err := url.Parse(base); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("SKYNOTIFY_URL is not an http(s) address")
	}
	if strings.TrimSpace(value("KEYCLOAK_SERVICE_CLIENT_SECRET")) == "" {
		return nil, errors.New("SKYNOTIFY_URL needs KEYCLOAK_SERVICE_CLIENT_SECRET (skymail-service's secret)")
	}
	httpClient := core.NoRedirects(sendTimeout)
	return NewClient(base, core.ServiceTokens(value, realmURL, httpClient, time.Now), httpClient), nil
}

// Notice is one queued notice. Address is an address notice's; Variables a
// mail notice's (ticket 19).
type Notice struct {
	ID        int64
	Key       string
	Kind      string
	Address   string
	Owner     string
	Variables map[string]any
	CreatedAt time.Time
	Attempts  int
	// Wire is what SkyNotify keeps of the notice: a random id of its own
	// (address_notices.wire_key), the Idempotency-Key and the source's ref
	// SkyMail sends. Key names the person or the address and stays in
	// SkyMail (its own dedup, deleted with the person's account): SkyNotify
	// keeps a notification's key and source for good, and its account
	// erasure does not reach them (ticket 20).
	Wire string
}

// WireKey is what SkyNotify is given for n: "skymail:<random id>".
func (n Notice) WireKey() string { return "skymail:" + n.Wire }

// body is the Notification of n (docs/notifications.md): an address notice
// is a required type with the address alone; a mail notice an optional type
// the person asked for, its variables as queued.
func body(n Notice) map[string]any {
	if isMail(n.Kind) || n.Kind == KindMailboxSize {
		variables := n.Variables
		if variables == nil {
			variables = map[string]any{}
		}
		return map[string]any{
			"type":       TypeOf(n.Kind),
			"recipients": []map[string]any{{"sub": n.Owner, "allowed_channels": []string{"email"}}},
			"variables":  variables,
			"source":     map[string]string{"kind": TypeOf(n.Kind), "ref": n.WireKey()},
		}
	}
	return map[string]any{
		"type":       TypeOf(n.Kind),
		"recipients": []map[string]string{{"sub": n.Owner}},
		"variables":  map[string]string{"ClubAddress": n.Address},
		"source":     map[string]string{"kind": "skymail.club-address", "ref": n.WireKey()},
	}
}

// Send asks SkyNotify to send n: nil once it took it (or took it before:
// the same key answers again). An *Error says whether to try again.
func (c *Client) Send(ctx context.Context, n Notice) error {
	if n.Wire == "" {
		// Never sent with Key instead: it names the person.
		return &Error{Code: "no_wire_key", Permanent: true}
	}
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(body(n))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+NotifyPath, bytes.NewReader(raw))
	if err != nil {
		return errors.New("notice: the request could not be built")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Idempotency-Key", n.WireKey())
	resp, err := c.http.Do(req)
	if err != nil {
		kind := "network"
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			kind = "timeout"
		case errors.Is(err, context.Canceled):
			kind = "canceled"
		}
		return fmt.Errorf("notice: SkyNotify did not answer (%s)", kind)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswer))
		return nil
	}
	refused := &Error{Status: resp.StatusCode}
	var problem struct {
		Code string `json:"code"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&problem) == nil && codePattern.MatchString(problem.Code) {
		refused.Code = problem.Code
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		// The token expired early or the secret rotated.
		c.tokens.Invalidate()
	case resp.StatusCode == http.StatusUnprocessableEntity && refused.Code == "notification.idempotency_key_reused",
		resp.StatusCode == http.StatusBadRequest:
		// The notice itself is wrong: sending it again changes nothing.
		refused.Permanent = true
	}
	// Anything else may pass: the type not seeded yet (422
	// notification.type_unknown, 409 notification.email_variant_missing),
	// the role not given yet (403), Keycloak or SkyNotify down (503, 5xx),
	// the client's budget (429).
	return refused
}

// The worker's pace.
const (
	// Interval is how often due notices are looked for.
	Interval = 30 * time.Second
	// GiveUpAfter: a notice not sent this long after its transition is not
	// sent (an old "added" or "removed" misleads more than it tells).
	GiveUpAfter = 72 * time.Hour
	// MailGiveUpAfter: a new mail notice not sent this long after it was
	// queued is not sent (yesterday's digest tells less than today's).
	MailGiveUpAfter = 12 * time.Hour
	// lease is how long a claimed notice is the claiming task's: it is not
	// claimed again before, by any task.
	lease = 5 * time.Minute
	// batch is the most notices claimed at once.
	batch = 20
	// firstBackoff doubles after each failure, up to maxBackoff.
	firstBackoff = time.Minute
	maxBackoff   = time.Hour
)

// Sender sends one notice (Client).
type Sender interface {
	Send(ctx context.Context, n Notice) error
}

// Worker sends the queued notices.
type Worker struct {
	db      *pgxpool.Pool
	sender  Sender
	now     func() time.Time
	logger  zerolog.Logger
	metrics *Metrics
}

// NewWorker sends db's notices with sender; now is the clock.
func NewWorker(db *pgxpool.Pool, sender Sender, now func() time.Time, logger zerolog.Logger) *Worker {
	return &Worker{db: db, sender: sender, now: now, logger: logger}
}

// WithMetrics counts the notices w gives up on m (nil: none).
func (w *Worker) WithMetrics(m *Metrics) *Worker {
	w.metrics = m
	return w
}

// Run sends due notices now and every interval until ctx ends.
func (w *Worker) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		result, err := w.Process(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			w.logger.Error().Str("event", "address_notices_failed").Err(err).Msg("the notices (address and new mail) could not be read or written")
		} else if result.Sent+result.Failed+result.GivenUp+result.Dropped > 0 {
			w.logger.Info().Str("event", "address_notices").Int("sent", result.Sent).Int("failed", result.Failed).
				Int("given_up", result.GivenUp).Int("dropped", result.Dropped).Msg("notices (address and new mail) sent to SkyNotify")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Result counts what one pass did; it names nobody. Dropped: deleted while
// it was claimed (the person's account erasure).
type Result struct {
	Sent, Failed, GivenUp, Dropped int
}

// Process sends the notices due now, a person's in the order queued (one
// waits while an earlier one of the same person is unsent): each claimed
// for lease, then sent, then marked sent, given up or due again.
func (w *Worker) Process(ctx context.Context) (Result, error) {
	var result Result
	now := w.now()
	rows, err := w.db.Query(ctx, `
		UPDATE address_notices n SET next_attempt_at = $2, attempts = attempts + 1
		WHERE id IN (
			SELECT id FROM address_notices d
			WHERE d.sent_at IS NULL AND d.given_up_at IS NULL AND d.next_attempt_at <= $1
				AND NOT EXISTS (SELECT 1 FROM address_notices e
					WHERE e.owner_sub = d.owner_sub AND e.id < d.id AND e.sent_at IS NULL AND e.given_up_at IS NULL)
			ORDER BY id LIMIT $3
			FOR UPDATE SKIP LOCKED)
		RETURNING id, idempotency_key, kind, coalesce(address, ''), owner_sub, variables, created_at, attempts, wire_key::text`,
		now, now.Add(lease), batch)
	if err != nil {
		return result, err
	}
	notices, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Notice, error) {
		var n Notice
		var variables []byte
		if err := row.Scan(&n.ID, &n.Key, &n.Kind, &n.Address, &n.Owner, &variables, &n.CreatedAt, &n.Attempts, &n.Wire); err != nil {
			return n, err
		}
		if variables != nil {
			if err := json.Unmarshal(variables, &n.Variables); err != nil {
				return n, err
			}
		}
		return n, nil
	})
	if err != nil {
		return result, err
	}
	// UPDATE … RETURNING keeps no order: the oldest queued goes first.
	slices.SortFunc(notices, func(a, b Notice) int { return cmp.Compare(a.ID, b.ID) })
	for _, n := range notices {
		giveUpAfter := GiveUpAfter
		if isMail(n.Kind) {
			giveUpAfter = MailGiveUpAfter
		}
		if now.Sub(n.CreatedAt) > giveUpAfter {
			result.GivenUp++
			if err := w.giveUp(ctx, n, ReasonExpired, now); err != nil {
				return result, err
			}
			w.metrics.gaveUp(n.Kind, ReasonExpired)
			w.logger.Error().Str("event", "address_notice_given_up").Str("kind", n.Kind).Str("reason", ReasonExpired).
				Msg("a notice was not sent in time; it is given up")
			continue
		}
		// The person's account erasure deletes their notices, and may have
		// since this one was claimed: read it again just before it goes.
		var live bool
		if err := w.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM address_notices
			WHERE id = $1 AND sent_at IS NULL AND given_up_at IS NULL)`, n.ID).Scan(&live); err != nil {
			return result, err
		}
		if !live {
			result.Dropped++
			continue
		}
		sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
		err := w.sender.Send(sendCtx, n)
		cancel()
		var refused *Error
		switch {
		case err == nil:
			result.Sent++
			// Sent: a newer notice that gave it up while it went is wrong
			// about it. Its variables are not kept.
			if _, err := w.db.Exec(ctx, `UPDATE address_notices SET sent_at = $2, given_up_at = NULL, last_error = NULL, variables = NULL
				WHERE id = $1`, n.ID, w.now()); err != nil {
				return result, err
			}
		case errors.As(err, &refused) && refused.Permanent:
			result.GivenUp++
			w.logger.Error().Str("event", "address_notice_refused").Str("kind", n.Kind).Str("error", err.Error()).
				Msg("SkyNotify refused a notice; it is not sent")
			if err := w.giveUp(ctx, n, err.Error(), w.now()); err != nil {
				return result, err
			}
			w.metrics.gaveUp(n.Kind, ReasonRefused)
		default:
			result.Failed++
			wait := firstBackoff << min(n.Attempts-1, 6)
			if wait > maxBackoff {
				wait = maxBackoff
			}
			w.logger.Warn().Str("event", "address_notice_failed").Str("kind", n.Kind).Str("error", err.Error()).
				Str("retry_in", wait.String()).Msg("a notice was not sent; it is tried again")
			if _, err2 := w.db.Exec(ctx, `UPDATE address_notices SET next_attempt_at = $2, last_error = $3 WHERE id = $1`,
				n.ID, w.now().Add(wait), err.Error()); err2 != nil {
				return result, err2
			}
		}
	}
	return result, nil
}

func (w *Worker) giveUp(ctx context.Context, n Notice, why string, now time.Time) error {
	_, err := w.db.Exec(ctx, `UPDATE address_notices SET given_up_at = $2, last_error = $3, variables = NULL WHERE id = $1`, n.ID, now, why)
	return err
}
