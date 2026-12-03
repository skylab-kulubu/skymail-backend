// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/apperrors/problem.go dosyasından kopyalanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package apperrors

import (
	"encoding/json"
	"net/http"

	"github.com/gofiber/fiber/v3"
)

// ProblemContentType is the media type of an error's body (RFC 9457 §3).
const ProblemContentType = "application/problem+json"

// Problem is an error's body: an RFC 9457 problem details object (ADR-0010,
// as core-backend and SkyNotify write it) with the extension members (§3.2)
// code, message and params, so a client reads code as it does from them.
//
// The members are written code and message first: a caller that prints only
// the head of a refusal still finds them. RFC 9457 gives the order no meaning.
type Problem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// Type is about:blank: the problem is what the status says (§4.2.1);
	// what SkyMail means is code.
	Type string `json:"type"`
	// Title is the status's reason phrase (§4.2.1).
	Title  string `json:"title"`
	Status int    `json:"status"`
	// Detail is the message, for a person.
	Detail string `json:"detail"`
	// Instance is the request's path, without its query.
	Instance string                 `json:"instance,omitempty"`
	Params   map[string]interface{} `json:"params,omitempty"`
}

// ProblemOf is e answered with status at instance.
func ProblemOf(e *AppError, status int, instance string) Problem {
	return Problem{
		Type:     "about:blank",
		Title:    http.StatusText(status),
		Status:   status,
		Detail:   e.Message,
		Instance: instance,
		Code:     e.Code,
		Message:  e.Message,
		Params:   e.Params,
	}
}

// WriteProblem answers e with status as application/problem+json.
func WriteProblem(c fiber.Ctx, status int, e *AppError) error {
	raw, err := json.Marshal(ProblemOf(e, status, c.Path()))
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderContentType, ProblemContentType)
	return c.Status(status).Send(raw)
}
