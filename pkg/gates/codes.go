package gates

import (
	"math/big"

	"github.com/holiman/uint256"
)

// Codes shared by every issuer's multiplier gate (pkg/issuers/*). Each
// issuer module defines its own issuer-specific codes.
const (
	CodeSplitPending        = "split_pending"
	CodeUnexplainedChange   = "unexplained_multiplier_change"
	CodeCalendarUnavailable = "corporate_action_calendar_unavailable"
	CodeIssuerPaused        = "issuer_paused"
	AlertBootstrap          = "multiplier_bootstrapped"
)

// ToFloat converts an 18-decimal fixed-point value to float64.
func ToFloat(v *uint256.Int) float64 {
	f, _ := new(big.Float).Quo(new(big.Float).SetInt(v.ToBig()), big.NewFloat(1e18)).Float64()
	return f
}

// MultiplierVerdict is an issuer multiplier gate's result: the stock-gate
// Verdict plus the accepted multiplier and non-blocking alerts.
type MultiplierVerdict struct {
	Verdict
	Multiplier *uint256.Int
	Alerts     []string
	// Explained describes an accepted change (for logs/state).
	Explained string
}
