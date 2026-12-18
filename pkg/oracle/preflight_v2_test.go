package oracle

import (
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
)

// CheckGuardsAt models the contract's anchor rotation: once the anchor is
// older than anchorWindow, the new price becomes the anchor before the
// cumulative check, so only the per-push breaker applies.
func TestCheckGuardsAtAnchorRotation(t *testing.T) {
	e18 := uint256.NewInt(1e18)
	p := func(n uint64) *uint256.Int { return new(uint256.Int).Mul(uint256.NewInt(n), e18) }
	st := AssetState{
		Configured: true, CircuitBreakerThreshold: 2000, CumulativeDeviationCap: 3000,
		LastPrice: p(120), LastPriceTimestamp: 90_000,
		AnchorPrice: p(100), AnchorTimestamp: 1_000,
	}
	newPrice := p(140) // +16.7% per push, +40% vs the anchor

	require.False(t, CheckGuards(st, newPrice).OK, "without rotation the cumulative cap rejects")
	require.False(t, CheckGuardsAt(st, newPrice, 86_400, 86_000).OK, "anchor still inside the window")
	require.True(t, CheckGuardsAt(st, newPrice, 86_400, 90_000).OK, "anchor expired: the contract rotates first")
	require.False(t, CheckGuardsAt(st, p(160), 86_400, 90_000).OK, "rotation never bypasses the breaker")
	require.False(t, CheckGuardsAt(st, newPrice, 0, 90_000).OK, "window 0 disables rotation")
}
