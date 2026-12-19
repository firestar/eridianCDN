package v1

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// Code is a stable, machine-readable error category. Clients branch on Code,
// never on Message.
type Code string

const (
	CodeInvalidArgument    Code = "invalid_argument"
	CodeUnauthenticated    Code = "unauthenticated"
	CodePermissionDenied   Code = "permission_denied"
	CodeNotFound           Code = "not_found"
	CodeAlreadyExists      Code = "already_exists"
	CodeConflict           Code = "conflict"
	CodeRevisionMismatch   Code = "revision_mismatch"
	CodeFailedPrecondition Code = "failed_precondition"
	CodeUnsupportedSchema  Code = "unsupported_schema"
	CodeResourceExhausted  Code = "resource_exhausted"
	CodeUnavailable        Code = "unavailable"
	CodeDeadlineExceeded   Code = "deadline_exceeded"
	CodeCanceled           Code = "canceled"
	CodeNotImplemented     Code = "not_implemented"
	CodeInternal           Code = "internal"
)

var codeStatus = map[Code]int{
	CodeInvalidArgument:    http.StatusBadRequest,
	CodeUnauthenticated:    http.StatusUnauthorized,
	CodePermissionDenied:   http.StatusForbidden,
	CodeNotFound:           http.StatusNotFound,
	CodeAlreadyExists:      http.StatusConflict,
	CodeConflict:           http.StatusConflict,
	CodeRevisionMismatch:   http.StatusPreconditionFailed,
	CodeFailedPrecondition: http.StatusUnprocessableEntity,
	CodeUnsupportedSchema:  http.StatusUnsupportedMediaType,
	CodeResourceExhausted:  http.StatusTooManyRequests,
	CodeUnavailable:        http.StatusServiceUnavailable,
	CodeDeadlineExceeded:   http.StatusGatewayTimeout,
	CodeCanceled:           499, // client closed request
	CodeNotImplemented:     http.StatusNotImplemented,
	CodeInternal:           http.StatusInternalServerError,
}

// Known reports whether c is a code defined by this API version.
func (c Code) Known() bool { _, ok := codeStatus[c]; return ok }

// HTTPStatus maps c to an HTTP status. Unknown codes map to 500.
func (c Code) HTTPStatus() int {
	if s, ok := codeStatus[c]; ok {
		return s
	}
	return http.StatusInternalServerError
}

// Retryable reports whether the same request may succeed if retried later
// without change.
func (c Code) Retryable() bool {
	switch c {
	case CodeUnavailable, CodeDeadlineExceeded, CodeResourceExhausted:
		return true
	}
	return false
}

// Error is the typed error used across roles and serialized on the wire as
// {"error": {...}}. It satisfies the error interface and supports errors.Is
// against a bare *Error carrying only a Code.
type Error struct {
	Code    Code              `json:"code"`
	Message string            `json:"message"`
	Field   string            `json:"field,omitempty"`   // offending input path, e.g. "entries[3].path"
	Details map[string]string `json:"details,omitempty"` // non-secret context only
	cause   error
}

// NewError returns an *Error with the given code and message.
func NewError(code Code, msg string) *Error { return &Error{Code: code, Message: msg} }

// Errorf returns an *Error with a formatted message.
func Errorf(code Code, format string, a ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, a...)}
}

// Wrap returns an *Error that unwraps to cause. The cause is never serialized.
func Wrap(code Code, cause error, msg string) *Error {
	return &Error{Code: code, Message: msg, cause: cause}
}

// WithField returns a copy of e naming the offending field.
func (e *Error) WithField(field string) *Error {
	c := *e
	c.Field = field
	return &c
}

// WithDetail returns a copy of e with an added detail entry.
func (e *Error) WithDetail(k, v string) *Error {
	c := *e
	c.Details = make(map[string]string, len(e.Details)+1)
	for dk, dv := range e.Details {
		c.Details[dk] = dv
	}
	c.Details[k] = v
	return &c
}

func (e *Error) Error() string {
	s := string(e.Code) + ": " + e.Message
	if e.Field != "" {
		s += " (field " + e.Field + ")"
	}
	if e.cause != nil {
		s += ": " + e.cause.Error()
	}
	return s
}

func (e *Error) Unwrap() error { return e.cause }

// Is matches another *Error with the same Code, so callers can write
// errors.Is(err, v1.ErrNotFound).
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

// Sentinels for errors.Is checks.
var (
	ErrInvalidArgument  = &Error{Code: CodeInvalidArgument}
	ErrNotFound         = &Error{Code: CodeNotFound}
	ErrConflict         = &Error{Code: CodeConflict}
	ErrRevisionMismatch = &Error{Code: CodeRevisionMismatch}
	ErrUnsupported      = &Error{Code: CodeUnsupportedSchema}
	ErrUnavailable      = &Error{Code: CodeUnavailable}
)

// CodeOf returns the Code of the first *Error in err's chain, CodeCanceled or
// CodeDeadlineExceeded for context errors, and CodeInternal otherwise.
func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	switch {
	case errors.Is(err, context.Canceled):
		return CodeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return CodeDeadlineExceeded
	}
	return CodeInternal
}

// ErrorEnvelope is the HTTP error body.
type ErrorEnvelope struct {
	Schema string `json:"schema"`
	Error  *Error `json:"error"`
}

// Envelope converts any error into a wire envelope. Non-*Error values become
// CodeInternal with a generic message so internal details never leak.
func Envelope(err error) ErrorEnvelope {
	var e *Error
	if !errors.As(err, &e) {
		code := CodeOf(err)
		e = &Error{Code: code, Message: "internal error"}
		if code != CodeInternal {
			e.Message = string(code)
		}
	}
	return ErrorEnvelope{Schema: SchemaError, Error: e}
}
