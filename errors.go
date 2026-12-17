package oxly

import (
	"errors"
	"fmt"
)

// Error is every error returned by the SDK itself. Code is stable and safe to compare: an API code
// ("rate_limited"), a contract error name ("InvalidPricePrecision", "TooManyOrders") or an SDK code
// ("network_error", "timeout", "invalid_argument").
type Error struct {
	Code    string
	Message string
	Status  int    // HTTP status, 0 when there was no response
	TxHash  string // set when the error is about a transaction that was sent
	Err     error
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }
func (e *Error) Unwrap() error { return e.Err }

// Errorf builds an Error.
func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Code returns the code of an SDK error, or "" for any other error.
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func invalid(format string, args ...any) *Error { return Errorf("invalid_argument", format, args...) }
