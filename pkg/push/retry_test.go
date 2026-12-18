package push

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/perrors"
)

func newRetrier(attempts int) *Retrier {
	return &Retrier{
		maxAttempts: attempts,
		baseDelay:   time.Millisecond,
		log:         slog.Default(),
	}
}

func TestDoSucceedsAfterRetry(t *testing.T) {
	calls := 0
	err := newRetrier(3).Do(context.Background(), "op", func(context.Context) error {
		calls++
		if calls < 3 {
			return perrors.Newf(perrors.KindRPC, true, "transient")
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 3, calls)
}

func TestDoStopsOnNonRetryable(t *testing.T) {
	calls := 0
	err := newRetrier(5).Do(context.Background(), "op", func(context.Context) error {
		calls++
		return perrors.Newf(perrors.KindCircuitBreaker, false, "blocked")
	})
	require.Error(t, err)
	assert.Equal(t, 1, calls, "non-retryable must not be retried")
	assert.Equal(t, perrors.KindCircuitBreaker, perrors.KindOf(err))
}

func TestDoExhaustsAttempts(t *testing.T) {
	calls := 0
	err := newRetrier(3).Do(context.Background(), "op", func(context.Context) error {
		calls++
		return errors.New("unclassified errors are retryable")
	})
	require.Error(t, err)
	assert.Equal(t, 3, calls)
}

func TestDoRespectsContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Retrier{maxAttempts: 10, baseDelay: time.Hour, log: slog.Default()}
	calls := 0
	go cancel()
	err := r.Do(ctx, "op", func(context.Context) error {
		calls++
		return errors.New("fail")
	})
	require.Error(t, err)
	assert.LessOrEqual(t, calls, 2)
}
