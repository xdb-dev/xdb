package xdb

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

func TestErrorMessage(t *testing.T) {
	tests := []struct {
		name string
		err  *Error
		want string
	}{
		{
			name: "with uri",
			err: &Error{
				Code:    CodeNotFound,
				Message: "record not found",
				URI:     "xdb:///posts/p-1",
				Err:     ErrNotFound,
			},
			want: "xdb [NOT_FOUND] xdb:///posts/p-1: record not found",
		},
		{
			name: "without uri",
			err: &Error{
				Code:    CodeCrossNamespaceTx,
				Message: "tx touched billing and main",
				Err:     ErrCrossNamespaceTx,
			},
			want: "xdb [CROSS_NAMESPACE_TX]: tx touched billing and main",
		},
		{
			name: "without wrapped error",
			err: &Error{
				Code:    CodeUnsupported,
				Message: "watch is not supported",
			},
			want: "xdb [UNSUPPORTED]: watch is not supported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Error(); got != tt.want {
				t.Errorf("Error() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestErrorUnwrap(t *testing.T) {
	sentinels := []error{
		ErrNotFound,
		ErrAlreadyExists,
		ErrConflict,
		ErrUniqueViolation,
		ErrInvalidArgument,
		ErrSchemaViolation,
		ErrInvalidURI,
		ErrInvalidFilter,
		ErrTypeMismatch,
		ErrCrossNamespaceTx,
		ErrDestructiveMigration,
		ErrUnsupported,
		ErrNotImplemented,
	}

	for _, sentinel := range sentinels {
		t.Run(sentinel.Error(), func(t *testing.T) {
			err := &Error{
				Code:    CodeInvalidArgument,
				Message: "m",
				Err:     sentinel,
			}

			if got := err.Unwrap(); got != sentinel {
				t.Errorf("Unwrap() = %v, want %v", got, sentinel)
			}
			if !errors.Is(err, sentinel) {
				t.Errorf("errors.Is(err, %v) = false", sentinel)
			}

			wrapped := fmt.Errorf("put posts/p-1: %w", err)
			if !errors.Is(wrapped, sentinel) {
				t.Errorf("errors.Is(wrapped, %v) = false", sentinel)
			}

			for _, other := range sentinels {
				if other == sentinel {
					continue
				}
				if errors.Is(err, other) {
					t.Errorf("errors.Is(err, %v) = true, want false", other)
				}
			}
		})
	}
}

func TestErrorUnwrapNil(t *testing.T) {
	err := &Error{
		Code:    CodeConflict,
		Message: "m",
	}

	if got := err.Unwrap(); got != nil {
		t.Errorf("Unwrap() = %v, want nil", got)
	}
	if errors.Is(err, ErrConflict) {
		t.Error("errors.Is(err, ErrConflict) = true without a wrapped error")
	}
}

func TestErrorAs(t *testing.T) {
	inner := &Error{
		Code:    CodeConflict,
		Message: "version 3 is stale",
		URI:     "xdb:///posts/p-1",
		Hint:    "re-read the record and retry",
		Err:     ErrConflict,
	}
	wrapped := fmt.Errorf("patch: %w", fmt.Errorf("tx: %w", inner))

	var got *Error
	if !errors.As(wrapped, &got) {
		t.Fatal("errors.As(wrapped, *Error) = false")
	}
	if got != inner {
		t.Errorf("errors.As() = %p, want %p", got, inner)
	}
	if got.Code != CodeConflict || got.Hint != "re-read the record and retry" {
		t.Errorf("errors.As() = %+v", got)
	}

	var none *Error
	if errors.As(ErrNotFound, &none) {
		t.Error("errors.As(sentinel, *Error) = true")
	}
}

func TestErrorJSON(t *testing.T) {
	tests := []struct {
		name string
		err  *Error
		want string
	}{
		{
			name: "all fields",
			err: &Error{
				Code:    CodeNotFound,
				Message: "record not found",
				URI:     "xdb:///posts/p-1",
				Hint:    "check the id",
				Err:     ErrNotFound,
			},
			want: `{"code":"NOT_FOUND","message":"record not found","uri":"xdb:///posts/p-1","hint":"check the id"}`,
		},
		{
			name: "omits empty uri and hint",
			err: &Error{
				Code:    CodeUnsupported,
				Message: "no watch",
				Err:     ErrUnsupported,
			},
			want: `{"code":"UNSUPPORTED","message":"no watch"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(tt.err)
			if err != nil {
				t.Fatalf("json.Marshal() error = %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("json.Marshal() = %s, want %s", got, tt.want)
			}
		})
	}
}
