package xdb

import (
	"errors"
	"fmt"
)

// ErrorCode identifies a machine-readable error category shared by the Go SDK
// and CLI JSON error output.
type ErrorCode string

const (
	CodeNotFound             ErrorCode = "NOT_FOUND"
	CodeAlreadyExists        ErrorCode = "ALREADY_EXISTS"
	CodeConflict             ErrorCode = "CONFLICT"
	CodeUniqueViolation      ErrorCode = "UNIQUE_VIOLATION"
	CodeInvalidArgument      ErrorCode = "INVALID_ARGUMENT"
	CodeSchemaViolation      ErrorCode = "SCHEMA_VIOLATION"
	CodeCrossNamespaceTx     ErrorCode = "CROSS_NAMESPACE_TX"
	CodeDestructiveMigration ErrorCode = "DESTRUCTIVE_MIGRATION"
	CodeUnsupported          ErrorCode = "UNSUPPORTED"
	CodeNotImplemented       ErrorCode = "NOT_IMPLEMENTED"
)

// Sentinel errors matched with [errors.Is].
var (
	ErrNotFound             = errors.New("xdb: not found")
	ErrAlreadyExists        = errors.New("xdb: already exists")
	ErrConflict             = errors.New("xdb: version conflict")
	ErrUniqueViolation      = errors.New("xdb: unique constraint violation")
	ErrInvalidArgument      = errors.New("xdb: invalid argument")
	ErrSchemaViolation      = errors.New("xdb: schema violation")
	ErrInvalidURI           = errors.New("xdb: invalid URI")
	ErrInvalidFilter        = errors.New("xdb: invalid filter")
	ErrTypeMismatch         = errors.New("xdb: type mismatch")
	ErrCrossNamespaceTx     = errors.New("xdb: transaction cannot span multiple namespaces")
	ErrDestructiveMigration = errors.New("xdb: migration plan contains destructive changes")
	ErrUnsupported          = errors.New("xdb: operation not supported by driver")
	ErrNotImplemented       = errors.New("xdb: not implemented")
)

// Error is a structured error returned by Store operations and rendered as JSON
// by the CLI.
type Error struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
	URI     string    `json:"uri,omitempty"`
	Hint    string    `json:"hint,omitempty"`
	Err     error     `json:"-"`
}

// Error implements the error interface.
func (e *Error) Error() string {
	if e.URI != "" {
		return fmt.Sprintf("xdb [%s] %s: %s", e.Code, e.URI, e.Message)
	}
	return fmt.Sprintf("xdb [%s]: %s", e.Code, e.Message)
}

// Unwrap returns the underlying sentinel error for [errors.Is] and [errors.As].
func (e *Error) Unwrap() error {
	return e.Err
}

// invalidArg returns an [Error] with [CodeInvalidArgument] that wraps sentinel.
func invalidArg(sentinel error, uri, format string, args ...any) *Error {
	return &Error{
		Code:    CodeInvalidArgument,
		Message: fmt.Sprintf(format, args...),
		URI:     uri,
		Err:     sentinel,
	}
}
