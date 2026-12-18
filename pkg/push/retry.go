// Package retry runs an operation with bounded immediate retries and
// exponential backoff. Non-retryable classified errors abort immediately.
// Overlap between scheduled invocations is prevented at the platform layer
// (single-concurrency functions), not here.
package push

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/perrors"
)

// Retrier executes operations with the configured retry policy.
type Retrier struct {
	maxAttempts int
	baseDelay   time.Duration
	log         *slog.Logger
}

// NewRetrier constructs a Retrier from config.
func NewRetrier(cfg *config.Config, log *slog.Logger) *Retrier {
	return &Retrier{
		maxAttempts: cfg.PushMaxAttempts,
		baseDelay:   cfg.RetryBaseDelay,
		log:         log.With(slog.String("component", "retry")),
	}
}

// Do runs fn until it succeeds, returns a non-retryable error, exhausts
// attempts, or the context is cancelled. Backoff doubles per attempt
// starting at the base delay.
func (r *Retrier) Do(ctx context.Context, op string, fn func(ctx context.Context) error) error {
	var lastErr error
	for attempt := 1; attempt <= r.maxAttempts; attempt++ {
		lastErr = fn(ctx)
		if lastErr == nil {
			return nil
		}
		retryable := perrors.IsRetryable(lastErr)
		r.log.WarnContext(ctx, "operation failed",
			slog.String("op", op),
			slog.Int("attempt", attempt),
			slog.Int("max_attempts", r.maxAttempts),
			slog.Bool("retryable", retryable),
			slog.String("error_kind", string(perrors.KindOf(lastErr))),
			slog.String("error", lastErr.Error()),
		)
		if !retryable || attempt == r.maxAttempts {
			break
		}
		delay := r.baseDelay << (attempt - 1)
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w (after %d attempts, ctx: %v)", op, lastErr, attempt, ctx.Err())
		case <-time.After(delay):
		}
	}
	return fmt.Errorf("%s: %w", op, lastErr)
}
