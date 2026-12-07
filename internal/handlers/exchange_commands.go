package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/zerolog/log"
	"github.com/skylab-kulubu/skymail-backend/internal/erasuretoken"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangesync"
)

// ExchangeClaims are the Exchange commands' records (exchangesync.Claims).
type ExchangeClaims interface {
	Claim(ctx context.Context, id uuid.UUID) (exchangecmd.Claim, time.Time, error)
}

// ExchangeCommands serves GET /v1/exchange-commands/{id}: the claim check's
// other half (hub ticket 10, e-skylab ADR 0104). The command on RabbitMQ
// carries its id alone; the Exchange worker reads here which address to add
// to info@ or take off. An application permission (ADR 0101): the token of
// skymail-exchange-worker's service account with skymail:exchange, never a
// person's.
type ExchangeCommands struct {
	claims ExchangeClaims
	tokens ErasureTokenVerifier
	budget *callerBudget
}

// ExchangeCommandCallsPerMinute is the worker's budget: it reads one record
// per command it handles (prefetch 1), so this only bounds a stolen client
// secret used from the internet.
const ExchangeCommandCallsPerMinute = 600

// NewExchangeCommands serves the records of claims, the bearer checked by
// tokens (erasuretoken's verifier with skymail-exchange-worker and
// skymail:exchange).
func NewExchangeCommands(claims ExchangeClaims, tokens ErasureTokenVerifier) *ExchangeCommands {
	return &ExchangeCommands{claims: claims, tokens: tokens, budget: newCallerBudget(ExchangeCommandCallsPerMinute)}
}

// SetClock makes the route's budget read now (tests).
func (h *ExchangeCommands) SetClock(now func() time.Time) {
	h.budget.mu.Lock()
	defer h.budget.mu.Unlock()
	h.budget.now = now
}

// The route's fixed codes. None carries a value from the request.
const (
	exchangeCommandUnauthorized = "exchange_command_unauthorized"
	exchangeCommandForbidden    = "exchange_command_forbidden"
	exchangeCommandNotFound     = "exchange_command_not_found"
	exchangeCommandGone         = "exchange_command_gone"
	exchangeCommandRateLimited  = "exchange_command_rate_limited"
	exchangeCommandUnavailable  = "exchange_command_unavailable"
	exchangeCommandKeys         = "token_keys_unavailable"
	exchangeCommandRetryAfter   = 30
)

// ExchangeCommandRecord is the 200 answer.
type ExchangeCommandRecord struct {
	// The command's id: its CloudEvents id on RabbitMQ.
	ID string `json:"id" format:"uuid"`
	// add or remove.
	Operation string `json:"operation" enums:"add,remove"`
	// The club address to add to info@ as an alias or to take off.
	Address string `json:"address" example:"ad.soyad@yildizskylab.com"`
	// The address's command sequence; the result carries it back.
	Version int64 `json:"version" example:"3"`
	// After this the worker does not apply it.
	ExpiresAt time.Time `json:"expires_at"`
}

// Get godoc
//
//	@Summary		Read an Exchange command's record (the Exchange worker)
//	@Description	Application permission (ADR 0101, e-skylab ADR 0104): only skymail-exchange-worker's service account token (client credentials; client_id = azp = skymail-exchange-worker) issued for skymail with SkyMail's role skymail:exchange may call it; a person's token is refused with 403 whatever roles it holds. The claim check: an Exchange command on RabbitMQ carries its id, version and expiry alone, and the worker reads here the address it is about. Only a live command answers (pending or published, its expires_at not passed); an answered, taken back or out of date one is 410, so the worker applies nothing and sends no result. Each caller has 600 calls a minute (429). Errors are RFC 7807 problems with a fixed code; the logs carry the id and the code, never the address.
//	@Tags			Service
//	@Produce		json
//	@Param			id	path		string	true	"The command's id (UUID): its cloudEvents_id"
//	@Success		200	{object}	ExchangeCommandRecord
//	@Failure		401	{object}	apperrors.Problem	"exchange_command_unauthorized: no token, or one not proven"
//	@Failure		403	{object}	apperrors.Problem	"exchange_command_forbidden: not skymail-exchange-worker's service account, not for skymail, or without skymail:exchange (a person's token included)"
//	@Failure		404	{object}	apperrors.Problem	"exchange_command_not_found: no such command (or the id is no UUID)"
//	@Failure		410	{object}	apperrors.Problem	"exchange_command_gone: answered, taken back or out of date"
//	@Failure		429	{object}	apperrors.Problem	"exchange_command_rate_limited"
//	@Failure		503	{object}	apperrors.Problem	"token_keys_unavailable, exchange_command_unavailable (with Retry-After)"
//	@Security		OAuth2Application[skymail:exchange]
//	@Router			/v1/exchange-commands/{id} [get]
func (h *ExchangeCommands) Get(c fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	id, validPath := parseCanonicalishUUID(c.Params("id"))
	logID := ""
	if validPath {
		logID = id.String()
	}
	caller, err := h.tokens.Verify(c.Context(), c.Get(fiber.HeaderAuthorization))
	switch {
	case errors.Is(err, erasuretoken.ErrKeysUnavailable):
		c.Set(fiber.HeaderRetryAfter, strconv.Itoa(exchangeCommandRetryAfter))
		return exchangeCommandProblem(c, logID, fiber.StatusServiceUnavailable, exchangeCommandKeys, "Token şu an doğrulanamıyor; biraz sonra yeniden dene.")
	case errors.Is(err, erasuretoken.ErrForbidden):
		return exchangeCommandProblem(c, logID, fiber.StatusForbidden, exchangeCommandForbidden, "Exchange komutları bu çağırana kapalı.")
	case err != nil:
		c.Set(fiber.HeaderWWWAuthenticate, `Bearer error="invalid_token"`)
		return exchangeCommandProblem(c, logID, fiber.StatusUnauthorized, exchangeCommandUnauthorized, "Token doğrulanamadı.")
	}
	if !h.budget.allow(caller.ClientID) {
		c.Set(fiber.HeaderRetryAfter, "60")
		return exchangeCommandProblem(c, logID, fiber.StatusTooManyRequests, exchangeCommandRateLimited, "Çok fazla istek.")
	}
	if !validPath {
		return exchangeCommandProblem(c, logID, fiber.StatusNotFound, exchangeCommandNotFound, "Böyle bir Exchange komutu yok.")
	}
	claim, expires, err := h.claims.Claim(c.Context(), id)
	switch {
	case errors.Is(err, exchangesync.ErrCommandUnknown):
		return exchangeCommandProblem(c, logID, fiber.StatusNotFound, exchangeCommandNotFound, "Böyle bir Exchange komutu yok.")
	case errors.Is(err, exchangesync.ErrCommandGone):
		return exchangeCommandProblem(c, logID, fiber.StatusGone, exchangeCommandGone, "Exchange komutu artık geçerli değil.")
	case err != nil:
		state := "none"
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			state = pgErr.Code
		}
		log.Error().Ctx(c.Context()).Str("id", logID).Str("sqlstate", state).Msg("exchange command record unreadable")
		c.Set(fiber.HeaderRetryAfter, strconv.Itoa(exchangeCommandRetryAfter))
		return exchangeCommandProblem(c, logID, fiber.StatusServiceUnavailable, exchangeCommandUnavailable, "Exchange komutu şu an okunamıyor; biraz sonra yeniden dene.")
	}
	log.Info().Ctx(c.Context()).Str("id", logID).Str("type", string(claim.Operation)).Int64("version", claim.Version).Msg("exchange command record read")
	return erasureJSON(c, fiber.StatusOK, ExchangeCommandRecord{
		ID: claim.ID.String(), Operation: string(claim.Operation), Address: claim.Address, Version: claim.Version, ExpiresAt: expires,
	})
}

// exchangeCommandProblem answers a problem (RFC 7807) with code and message:
// nothing from the request in it.
func exchangeCommandProblem(c fiber.Ctx, id string, status int, code, message string) error {
	log.Warn().Ctx(c.Context()).Str("id", id).Str("code", code).Msg("exchange command record not served")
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
