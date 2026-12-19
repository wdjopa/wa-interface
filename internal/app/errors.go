// Package app holds the business rules shared by the REST API and the MCP endpoint.
package app

import (
	"errors"
	"fmt"
	"net/http"

	"wa-interface/internal/db"
	"wa-interface/internal/wa"
)

// Error is an error with an HTTP status and a stable machine-readable code.
type Error struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

func newErr(status int, code, format string, a ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, a...)}
}

func BadRequest(format string, a ...any) *Error { return newErr(400, "invalid_request", format, a...) }
func NotFound(what string) *Error               { return newErr(404, "not_found", "%s not found", what) }
func Forbidden(format string, a ...any) *Error  { return newErr(403, "forbidden", format, a...) }
func Unauthorized(msg string) *Error            { return newErr(401, "unauthorized", "%s", msg) }

// AsError converts any error into an *Error suitable for an API response.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	var ie *wa.InputError
	switch {
	case errors.As(err, &ie):
		return BadRequest("%s", ie.Msg)
	case errors.Is(err, db.ErrNotFound):
		return NotFound("resource")
	case errors.Is(err, wa.ErrNotConnected):
		return newErr(409, "number_not_connected", "%s. Check GET /v1/numbers/{id}: pair it (POST /v1/numbers/{id}/pair) if status is pending or logged_out", err)
	case errors.Is(err, wa.ErrAlreadyConnected):
		return newErr(409, "already_connected", "%s", err)
	case errors.Is(err, wa.ErrNotPairing):
		return newErr(409, "not_pairing", "%s (POST /v1/numbers/{id}/pair)", err)
	case errors.Is(err, wa.ErrNotOnWhatsApp):
		return newErr(422, "not_on_whatsapp", "%s", err)
	case errors.Is(err, wa.ErrRateLimited):
		return newErr(429, "rate_limited", "%s", err)
	case errors.Is(err, wa.ErrNoMedia):
		return newErr(404, "no_media", "%s", err)
	}
	return &Error{Status: http.StatusBadGateway, Code: "upstream_error", Message: err.Error()}
}
