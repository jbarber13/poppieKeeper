package oracle

import "github.com/holiman/uint256"

var bps10000 = uint256.NewInt(10_000)

// PreflightResult reports whether a price push would pass both on-chain guards.
type PreflightResult struct {
	PerPushDeviationBps    uint64
	CumulativeDeviationBps uint64
	OK                     bool
	Reason                 string
}

// CheckGuards mirrors both on-chain guards. Prices and thresholds are all
// unsigned (matching the packed contract).
func CheckGuards(state AssetState, newPrice *uint256.Int) PreflightResult {
	var result PreflightResult

	// guard 1: per-push circuit breaker
	if state.LastPrice != nil && !state.LastPrice.IsZero() {
		if state.CircuitBreakerThreshold > 0 {
			dev := deviationBps(newPrice, state.LastPrice)
			result.PerPushDeviationBps = clampU64(dev)
			threshold := uint256.NewInt(state.CircuitBreakerThreshold)
			if dev.Cmp(threshold) > 0 {
				result.Reason = "circuit breaker"
				return result
			}
		}
	}

	// guard 2: cumulative deviation cap
	if state.AnchorPrice != nil && !state.AnchorPrice.IsZero() {
		if state.CumulativeDeviationCap > 0 {
			dev := deviationBps(newPrice, state.AnchorPrice)
			result.CumulativeDeviationBps = clampU64(dev)
			cap := uint256.NewInt(state.CumulativeDeviationCap)
			if dev.Cmp(cap) > 0 {
				result.Reason = "cumulative deviation"
				return result
			}
		}
	}

	result.OK = true
	return result
}

// deviationBps computes |a - b| * 10000 / b as uint256. Both values are
// unsigned (prices are always positive in our system).
func deviationBps(a, b *uint256.Int) *uint256.Int {
	if b == nil || b.IsZero() {
		return new(uint256.Int)
	}
	diff := new(uint256.Int)
	if a.Cmp(b) >= 0 {
		diff.Sub(a, b)
	} else {
		diff.Sub(b, a)
	}
	result, _ := new(uint256.Int).MulDivOverflow(diff, bps10000, b)
	return result
}

func clampU64(v *uint256.Int) uint64 {
	if v.IsUint64() {
		return v.Uint64()
	}
	return ^uint64(0)
}

// CheckGuardsAt is CheckGuards with the contract's anchor rotation: when
// the anchor is older than anchorWindow at push time ts, the contract
// first rotates the anchor to the new price, so the cumulative check
// passes trivially. Used by the v2 keeper; the v1 pipeline keeps
// CheckGuards unchanged.
func CheckGuardsAt(state AssetState, newPrice *uint256.Int, anchorWindow, ts uint64) PreflightResult {
	if anchorWindow != 0 && state.AnchorPrice != nil && !state.AnchorPrice.IsZero() &&
		ts > state.AnchorTimestamp && ts-state.AnchorTimestamp > anchorWindow {
		rotated := state
		rotated.AnchorPrice = newPrice
		return CheckGuards(rotated, newPrice)
	}
	return CheckGuards(state, newPrice)
}
