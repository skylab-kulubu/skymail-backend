// Bu dosya skylab-kulubu/skynotify-backend@de5251439eeb internal/apperrors/apperror.go dosyasından kopyalanmıştır.
// Copyright (c) 2026 Enes Genç. MIT Lisansı; tam metin: THIRD_PARTY_NOTICES.md.

package apperrors

import (
	"errors"
	"fmt"

	"github.com/gofiber/fiber/v3"
)

type AppError struct {
	Code    string                 `json:"code"`
	Message string                 `json:"message"`
	Params  map[string]interface{} `json:"params,omitempty"`
	Status  int                    `json:"-"`
	// RetryAfter, when positive, is the Retry-After header's seconds: the
	// request may be tried again then.
	RetryAfter int `json:"-"`
}

func (e *AppError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func New(code string, message string, status int) *AppError {
	return &AppError{
		Code:    code,
		Message: message,
		Status:  status,
	}
}

func (e *AppError) WithParams(params map[string]interface{}) *AppError {
	newErr := *e
	newErr.Params = params
	return &newErr
}

// WithRetryAfter is e answered with a Retry-After of seconds.
func (e *AppError) WithRetryAfter(seconds int) *AppError {
	newErr := *e
	newErr.RetryAfter = seconds
	return &newErr
}

func (e *AppError) Is(target error) bool {
	var t *AppError
	ok := errors.As(target, &t)
	if !ok {
		return false
	}

	return e.Code == t.Code
}

func FromFiberError(f *fiber.Error) *AppError {
	var err AppError

	switch f.Code {
	case fiber.StatusNotFound:
		err = *ErrStatusNotFound
	case fiber.StatusMethodNotAllowed:
		err = *ErrStatusMethodNotAllowed
	case fiber.StatusUnprocessableEntity:
		err = *ErrValidation
	case fiber.StatusTooManyRequests:
		err = *ErrStatusTooManyRequests
	default:
		err = *ErrUnknownError
		// Keep the status Fiber chose (431 header too large, 413 body too
		// large, 400 malformed request): it is the client's error, not ours.
		if f.Code >= 400 && f.Code < 600 {
			err.Status = f.Code
		}
	}

	return err.WithParams(map[string]interface{}{
		"original_code":    f.Code,
		"original_message": f.Message,
	})
}
