// Package perrors defines the error taxonomy for poppie. Every error that
// crosses a package boundary is classified with a Kind and a Retryable flag
// so the retry layer and structured logs can act on it uniformly.
package perrors

import (
	"errors"
	"fmt"
)

// Kind identifies the category of a failure. It is emitted in structured
// logs as `error_kind`.
type Kind string

const (
	KindConfig            Kind = "config"
	KindHermes            Kind = "hermes"
	KindRPC               Kind = "rpc"
	KindMultiplier        Kind = "multiplier"
	KindPricing           Kind = "pricing"
	KindCircuitBreaker    Kind = "circuit_breaker"
	KindNotConfigured     Kind = "not_configured"
	KindSigner            Kind = "signer"
	KindNonce             Kind = "nonce"
	KindInsufficientFunds Kind = "insufficient_funds"
	KindTxRevert          Kind = "tx_revert"
	KindTxOutOfGas        Kind = "tx_out_of_gas"
	KindTxTimeout         Kind = "tx_timeout"
	KindHalted            Kind = "halted"
	KindOverlap           Kind = "run_overlap"
)

// Error is the classified error type. It wraps an underlying error with a
// Kind and a Retryable flag.
type Error struct {
	Kind      Kind
	Retryable bool
	Err       error
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %v", e.Kind, e.Err)
}

func (e *Error) Unwrap() error {
	return e.Err
}

// New constructs a classified error wrapping err.
func New(kind Kind, retryable bool, err error) *Error {
	return &Error{Kind: kind, Retryable: retryable, Err: err}
}

// Newf constructs a classified error from a format string.
func Newf(kind Kind, retryable bool, format string, args ...any) *Error {
	return &Error{Kind: kind, Retryable: retryable, Err: fmt.Errorf(format, args...)}
}

// IsRetryable reports whether the error should be retried. Unclassified
// errors are treated as retryable (transient by default); the retry layer
// bounds total attempts regardless.
func IsRetryable(err error) bool {
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Retryable
	}
	return true
}

// KindOf returns the Kind of a classified error, or empty string.
func KindOf(err error) Kind {
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Kind
	}
	return ""
}
