// Bu dosya skylab-kulubu/skynotify-backend@dffbfcf87ea9 internal/handlers/account_erasure.go ve service_budget.go dosyalarından uyarlanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/addresses"
	"github.com/skylab-kulubu/skymail-backend/internal/erasure"
	"github.com/skylab-kulubu/skymail-backend/internal/erasuretoken"
)

// Eraser carries out an Erasure command (erasure.Service).
type Eraser interface {
	Erase(ctx context.Context, c erasure.Command) (erasure.Receipt, error)
}

// ErasureTokenVerifier proves the route's bearer is core-erasure's service
// account's, for SkyMail, with skymail:account:erase (erasuretoken).
type ErasureTokenVerifier interface {
	Verify(ctx context.Context, authorization string) (erasuretoken.Caller, error)
}

// AccountErasure serves PUT /v1/account-erasures/{request_id}: core's
// Erasure command for SkyMail (ticket 20; ADR-0051; core
// docs/account-erasure-command.md). An application permission (ADR 0101):
// core-erasure's service account token with skymail:account:erase, never a
// person's. Idempotent on the request id: a repeat answers the stored 200.
type AccountErasure struct {
	eraser Eraser
	tokens ErasureTokenVerifier
	budget *callerBudget
}

// NewAccountErasure serves the command with eraser, its bearer checked by
// tokens.
func NewAccountErasure(eraser Eraser, tokens ErasureTokenVerifier) *AccountErasure {
	return &AccountErasure{eraser: eraser, tokens: tokens, budget: newCallerBudget(ErasureCallsPerMinute)}
}

// SetClock makes the route's budget read now (tests).
func (h *AccountErasure) SetClock(now func() time.Time) {
	h.budget.mu.Lock()
	defer h.budget.mu.Unlock()
	h.budget.now = now
}

// The route's fixed codes (the contract's, as SkyNotify answers them). None
// carries a value from the request.
const (
	erasureInvalidCommand         = "invalid_erasure_command"
	erasureUnauthorized           = "erasure_unauthorized"
	erasureForbidden              = "erasure_forbidden"
	erasureSubjectNotBlocked      = "subject_not_blocked"
	erasureSubjectBlockUnverified = "subject_block_unverifiable"
	erasureTokenKeysUnavailable   = "token_keys_unavailable"
	erasureMailboxUnavailable     = "mailbox_unavailable"
	erasureStoreUnavailable       = "erasure_store_unavailable"
	erasureRateLimited            = "erasure_rate_limited"
)

const (
	erasureMaxBodyBytes   = 4096
	erasureMaxEmails      = 3
	erasureMaxEmailLength = 254
	// Core clamps Retry-After to 30 s .. 15 min.
	erasureRetryAfter = 30
	// Without CORE_URL nothing can be erased until SkyMail is configured.
	erasureCoreOffRetryAfter = 300
	// ErasureCallsPerMinute is each calling client's budget: core sends one
	// command per person and retries later, so this only bounds a stolen
	// client secret used from the internet.
	ErasureCallsPerMinute = 60
	erasureBudgetRetry    = 60
)

// AccountErasureCommand is the command's body, for the API document:
// parseErasureCommand reads it strictly.
type AccountErasureCommand struct {
	// The command's id: the same as the path's.
	RequestID string `json:"request_id" format:"uuid"`
	// The person's Keycloak subject, a lower-case UUID.
	SubjectID string `json:"subject_id" format:"uuid"`
	// 0 to 3 of the person's addresses (school, personal, primary): taken
	// and not used (SkyMail keeps nothing by them).
	Emails []string `json:"emails"`
}

// AccountErasureReceipt is the 200 answer: the first one and every repeat.
type AccountErasureReceipt struct {
	RequestID   string           `json:"request_id"`
	Status      string           `json:"status" example:"completed"`
	CompletedAt time.Time        `json:"completed_at"`
	Counts      map[string]int64 `json:"counts"`
}

// Erase godoc
//
//	@Summary		Erase a person's data (core's account erasure command)
//	@Description	Application permission (ADR 0101): only core-erasure's service account token (client credentials; client_id = azp = core-erasure) issued for skymail with SkyMail's role skymail:account:erase may call it; a person's token is refused with 403 whatever roles it holds. core must be erasing the person (POST /v1/members/resolve answers erasing, or no longer knows them), or nothing is erased (409). It releases the person's club addresses (nobody told; the Club e-mail is wanted off their account), deletes their drafts from info@ for good (Graph permanentDelete; a draft whose send may have gone out is the sent copy and stays), their view of the mail and its state, signature, assignments and reassignments; the stretches their addresses were theirs name nobody; a message no person sees any more goes to the team (info@ / Sahipsiz, unowned, archived); their sends' records stay without them; every row naming them as who did something (the audit log included) names Silinmiş kullanıcı. No message is deleted. The addresses in emails are not used. Idempotent on request_id: a repeat answers the stored 200; 202 with Retry-After while drafts are left to delete from info@. Each caller has 60 calls a minute (429). Errors are RFC 7807 problems with a fixed code and never echo the body.
//	@Tags			Service
//	@Accept			json
//	@Produce		json
//	@Param			request_id	path		string					true	"The command's id (UUID)"
//	@Param			command		body		AccountErasureCommand	true	"The command"
//	@Success		200			{object}	AccountErasureReceipt
//	@Success		202			{object}	AccountErasureReceipt	"status in_progress: drafts left to delete from info@; try again after Retry-After"
//	@Failure		400			{object}	apperrors.Problem		"invalid_erasure_command"
//	@Failure		401			{object}	apperrors.Problem		"erasure_unauthorized: no token, or one not proven"
//	@Failure		403			{object}	apperrors.Problem		"erasure_forbidden: not core-erasure's service account, not for skymail, or without skymail:account:erase (a person's token included)"
//	@Failure		409			{object}	apperrors.Problem		"subject_not_blocked"
//	@Failure		429			{object}	apperrors.Problem		"erasure_rate_limited"
//	@Failure		503			{object}	apperrors.Problem		"token_keys_unavailable, subject_block_unverifiable, mailbox_unavailable, erasure_store_unavailable (with Retry-After)"
//	@Security		OAuth2Application[skymail:account:erase]
//	@Router			/v1/account-erasures/{request_id} [put]
//
// Erase runs the command. Logs carry the request id and a fixed code only:
// never the body, the subject, an address or a name.
func (h *AccountErasure) Erase(c fiber.Ctx) error {
	// The answer is due RequestBudget from now, the token's check included.
	deadline := time.Now().Add(erasure.RequestBudget)
	c.Set(fiber.HeaderCacheControl, "no-store")
	requestID, validPath := parseCanonicalishUUID(c.Params("request_id"))
	logID := ""
	if validPath {
		logID = requestID.String()
	}

	caller, err := h.tokens.Verify(c.Context(), c.Get(fiber.HeaderAuthorization))
	switch {
	case errors.Is(err, erasuretoken.ErrKeysUnavailable):
		return erasureUnavailable(c, logID, erasureTokenKeysUnavailable, erasureRetryAfter)
	case errors.Is(err, erasuretoken.ErrForbidden):
		return erasureProblem(c, logID, fiber.StatusForbidden, erasureForbidden, "Silme komutu bu çağırana kapalı.")
	case err != nil:
		c.Set(fiber.HeaderWWWAuthenticate, `Bearer error="invalid_token"`)
		return erasureProblem(c, logID, fiber.StatusUnauthorized, erasureUnauthorized, "Silme komutunun token'ı doğrulanamadı.")
	}
	if !h.budget.allow(caller.ClientID) {
		c.Set(fiber.HeaderRetryAfter, strconv.Itoa(erasureBudgetRetry))
		return erasureProblem(c, logID, fiber.StatusTooManyRequests, erasureRateLimited, "Çok fazla silme komutu.")
	}

	command, ok := parseErasureCommand(c.Get(fiber.HeaderContentType), c.Body())
	if !validPath || !ok || command.RequestID != requestID {
		return erasureProblem(c, logID, fiber.StatusBadRequest, erasureInvalidCommand, "Geçersiz silme komutu.")
	}

	command.Deadline = deadline
	receipt, err := h.eraser.Erase(c.Context(), command)
	switch {
	case errors.Is(err, erasure.ErrInProgress):
		log.Info().Ctx(c.Context()).Str("erasure_request_id", logID).Msg("account erasure goes on: drafts left in info@")
		c.Set(fiber.HeaderRetryAfter, strconv.Itoa(erasureRetryAfter))
		return erasureJSON(c, fiber.StatusAccepted, struct {
			RequestID string `json:"request_id"`
			Status    string `json:"status"`
		}{requestID.String(), "in_progress"})
	case errors.Is(err, erasure.ErrSubjectNotBlocked):
		return erasureProblem(c, logID, fiber.StatusConflict, erasureSubjectNotBlocked, "core bu kişiyi silmiyor.")
	case errors.Is(err, erasure.ErrSubjectUnverifiable):
		retry := erasureRetryAfter
		if errors.Is(err, erasure.ErrCoreNotConfigured) {
			retry = erasureCoreOffRetryAfter
		}
		return erasureUnavailable(c, logID, erasureSubjectBlockUnverified, retry)
	case errors.Is(err, erasure.ErrMailboxUnavailable):
		return erasureUnavailable(c, logID, erasureMailboxUnavailable, erasureRetryAfter)
	case err != nil:
		return erasureStoreFailed(c, logID, err)
	}
	log.Info().Ctx(c.Context()).Str("erasure_request_id", logID).Interface("counts", receipt.Counts).Msg("account erasure completed")
	return erasureJSON(c, fiber.StatusOK, AccountErasureReceipt{receipt.RequestID.String(), "completed", receipt.CompletedAt.UTC(), receipt.Counts})
}

// parseErasureCommand reads the command body: exactly request_id,
// subject_id and emails, each once, in a JSON object of at most 4 KB.
// subject_id is a canonical lower-case UUID and never Silinmiş kullanıcı;
// emails holds 0..3 plain addresses (taken, not used).
func parseErasureCommand(contentType string, body []byte) (erasure.Command, bool) {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != fiber.MIMEApplicationJSON || len(body) > erasureMaxBodyBytes {
		return erasure.Command{}, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return erasure.Command{}, false
	}
	fields := map[string]json.RawMessage{}
	for decoder.More() {
		token, err := decoder.Token()
		name, isName := token.(string)
		if err != nil || !isName {
			return erasure.Command{}, false
		}
		if _, seen := fields[name]; seen {
			return erasure.Command{}, false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return erasure.Command{}, false
		}
		fields[name] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return erasure.Command{}, false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return erasure.Command{}, false
	}
	if len(fields) != 3 {
		return erasure.Command{}, false
	}

	var command erasure.Command
	raw, ok := jsonString(fields["request_id"])
	if !ok {
		return erasure.Command{}, false
	}
	if command.RequestID, ok = parseCanonicalishUUID(raw); !ok {
		return erasure.Command{}, false
	}
	// Keycloak subjects are lower-case hyphenated UUIDs, and SkyMail keeps
	// them as they come: another spelling would match no row.
	subject, ok := jsonString(fields["subject_id"])
	parsed, err := uuid.Parse(subject)
	if !ok || err != nil || parsed.String() != subject || subject == addresses.ErasedOwner {
		return erasure.Command{}, false
	}
	command.Subject = subject

	list := bytes.TrimSpace(fields["emails"])
	if len(list) == 0 || list[0] != '[' {
		return erasure.Command{}, false
	}
	var emails []json.RawMessage
	if err := json.Unmarshal(list, &emails); err != nil || len(emails) > erasureMaxEmails {
		return erasure.Command{}, false
	}
	for _, item := range emails {
		email, ok := jsonString(item)
		if !ok || !plainAddress(email) {
			return erasure.Command{}, false
		}
	}
	return command, true
}

// jsonString is a JSON string value; null and every other type are not.
func jsonString(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// plainAddress is an address as core sends one: no spaces or control
// characters, a local part and a domain around the last @, at most 254
// characters.
func plainAddress(email string) bool {
	if email == "" || utf8.RuneCountInString(email) > erasureMaxEmailLength {
		return false
	}
	for _, r := range email {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	at := strings.LastIndex(email, "@")
	return at > 0 && at < len(email)-1
}

// parseCanonicalishUUID takes a UUID in its 36-character hyphenated form, in
// either case: not the braced, URN or bare forms uuid.Parse also accepts.
func parseCanonicalishUUID(s string) (uuid.UUID, bool) {
	if len(s) != 36 {
		return uuid.UUID{}, false
	}
	id, err := uuid.Parse(s)
	return id, err == nil
}

// erasureJSON writes with encoding/json, which orders map keys: the first
// answer and every repeat are the same bytes.
func erasureJSON(c fiber.Ctx, status int, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	return c.Status(status).Send(raw)
}

// erasureProblem answers a problem (RFC 7807) with code and message, as
// SkyMail's other problems look: nothing from the request in it.
func erasureProblem(c fiber.Ctx, requestID string, status int, code, message string) error {
	log.Warn().Ctx(c.Context()).Str("erasure_request_id", requestID).Str("code", code).Msg("account erasure not done")
	raw, err := json.Marshal(struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Type    string `json:"type"`
		Title   string `json:"title"`
		Status  int    `json:"status"`
		Detail  string `json:"detail"`
	}{code, message, "about:blank", http.StatusText(status), status, message})
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderContentType, "application/problem+json")
	return c.Status(status).Send(raw)
}

func erasureUnavailable(c fiber.Ctx, requestID, code string, retryAfter int) error {
	c.Set(fiber.HeaderRetryAfter, strconv.Itoa(retryAfter))
	return erasureProblem(c, requestID, fiber.StatusServiceUnavailable, code, "Silme şu an yapılamıyor; biraz sonra yeniden dene.")
}

// erasureStoreFailed logs a Postgres failure by its SQLSTATE alone: a
// message can quote a value.
func erasureStoreFailed(c fiber.Ctx, requestID string, err error) error {
	state := "none"
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		state = pgErr.Code
	}
	log.Error().Ctx(c.Context()).Str("erasure_request_id", requestID).Str("sqlstate", state).Msg("account erasure store failed")
	return erasureUnavailable(c, requestID, erasureStoreUnavailable, erasureRetryAfter)
}

// callerBudget counts each calling client's requests in the current minute,
// in memory only. Only a caller whose token was proven is counted, so the
// map holds one key or two.
type callerBudget struct {
	limit int

	mu     sync.Mutex
	now    func() time.Time
	minute time.Time
	counts map[string]int
}

func newCallerBudget(limit int) *callerBudget {
	return &callerBudget{limit: limit, now: time.Now, counts: make(map[string]int)}
}

// allow counts one request of client and says whether it is within the
// minute's budget.
func (b *callerBudget) allow(client string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if minute := b.now().Truncate(time.Minute); !minute.Equal(b.minute) {
		b.minute = minute
		clear(b.counts)
	}
	if b.counts[client] >= b.limit {
		return false
	}
	b.counts[client]++
	return true
}
