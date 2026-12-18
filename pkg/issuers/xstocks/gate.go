package xstocks

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/corpactions"
	"github.com/oku-trade/poppie/pkg/gates"
	"github.com/oku-trade/poppie/pkg/keeperstate"
)

// Multiplier gate codes.
const (
	CodeIssuerAPIUnavailable   = "issuer_api_unavailable"
	CodeWrapperTokenMismatch   = "wrapper_token_mismatch"
	CodeAPIMismatch            = "issuer_api_mismatch"
	CodeScheduleNotInAPI       = "schedule_not_in_api"
	CodeActivationImminent     = "multiplier_activation_imminent"
	AlertAdministrativePending = "administrative_multiplier_scheduled"
	AlertWindDown              = "issuer_wind_down_signal"
)

// MultiplierConfig sets the multiplier gate.
type MultiplierConfig struct {
	// APIRelTolerance: on-chain vs Backed API current multiplier. API
	// values are floats; observed agreement on 53 names was exact to
	// 1e-12, so this can be tight.
	APIRelTolerance float64
	// ActivationGuard: skip a name whose scheduled activation falls within
	// this window from now, so the multiplier read at the pinned block
	// cannot change before the push lands (KEEP-12).
	ActivationGuard time.Duration
	// RatioTolerance: relative tolerance when matching a change to a
	// calendar ratio.
	RatioTolerance float64
	// MaxUnquantifiedStep bounds a dividend or spin-off change whose
	// calendar entry has no ratio (multiplier rise only).
	MaxUnquantifiedStep float64
	// Lookback: calendar window before the previous accepted push.
	Lookback time.Duration
}

func DefaultMultiplierConfig() MultiplierConfig {
	return MultiplierConfig{
		APIRelTolerance:     1e-9,
		ActivationGuard:     5 * time.Minute,
		RatioTolerance:      0.001,
		MaxUnquantifiedStep: 0.05,
		Lookback:            7 * 24 * time.Hour,
	}
}

// MultiplierInput is everything the gate looks at for one name.
type MultiplierInput struct {
	Symbol, Ticker string
	BlockTime      time.Time
	OnChain        State
	API            *APIMultiplier
	APIErr         error
	// Prev is the multiplier used at the last accepted push (keeper
	// state). nil means no state yet: the current value is bootstrapped.
	Prev     *uint256.Int
	PrevTime time.Time
	Seen     []keeperstate.SeenSchedule
}

// Multiplier applies the multiplier gate.
func Multiplier(ctx context.Context, cfg MultiplierConfig, cal corpactions.Calendar, in MultiplierInput) gates.MultiplierVerdict {
	st := in.OnChain
	out := gates.MultiplierVerdict{}
	fail := func(code, detail string) gates.MultiplierVerdict {
		out.Code, out.Detail = code, fmt.Sprintf("%s: %s", in.Symbol, detail)
		return out
	}
	if st.TokenPaused || st.WrapperPaused {
		return fail(gates.CodeIssuerPaused, fmt.Sprintf("token paused %v, wrapper paused %v", st.TokenPaused, st.WrapperPaused))
	}
	if st.WrapperRate.Cmp(st.Current) != 0 {
		return fail(CodeWrapperTokenMismatch, fmt.Sprintf("wrapper.convertToAssets(1e18)=%s token.getCurrentMultiplier()=%s", st.WrapperRate, st.Current))
	}
	blockUnix := uint64(in.BlockTime.Unix())
	cur := gates.ToFloat(st.Current)
	if in.API == nil {
		// The issuer API is consulted only when something changed: a
		// schedule is pending, there is no reference multiplier, or the
		// multiplier differs from the last accepted push (KEEP-6). An
		// unchanged multiplier was already checked against the API when it
		// was first accepted.
		if NeedsAPI(st, in.Prev, blockUnix) {
			return fail(CodeIssuerAPIUnavailable, fmt.Sprintf("%v", in.APIErr))
		}
		out.Multiplier = st.Current
		out.Pass, out.Code = true, gates.CodeOK
		return out
	}
	if rel := math.Abs(in.API.Current-cur) / cur; rel > cfg.APIRelTolerance {
		return fail(CodeAPIMismatch, fmt.Sprintf("on-chain %.12f vs API %.12f (rel %.2e)", cur, in.API.Current, rel))
	}

	if st.HasPending(blockUnix) {
		act := time.Unix(int64(st.ActivationTime), 0)
		pending := gates.ToFloat(st.Pending)
		if in.API.New == 0 || math.Abs(in.API.New-pending)/pending > cfg.APIRelTolerance || !in.API.Activation.Equal(act) {
			return fail(CodeScheduleNotInAPI, fmt.Sprintf("on-chain pending %.12f at %s; API new %.12f at %s reason %q",
				pending, act.UTC().Format(time.RFC3339), in.API.New, in.API.Activation.UTC().Format(time.RFC3339), in.API.Reason))
		}
		if in.API.Reason == ReasonAdministrative {
			out.Alerts = append(out.Alerts, AlertAdministrativePending)
		}
		if act.Sub(in.BlockTime) <= cfg.ActivationGuard {
			return fail(CodeActivationImminent, fmt.Sprintf("activation at %s, %s after the read block",
				act.UTC().Format(time.RFC3339), act.Sub(in.BlockTime).Round(time.Second)))
		}
		if in.API.Reason == ReasonSplit || in.API.Reason == ReasonReverseSplit {
			// The stock price switches to split-adjusted at the ex-date
			// open while the multiplier waits for activation; both stock
			// sources move together, so only this rule catches it.
			return fail(gates.CodeSplitPending, fmt.Sprintf("%s to %.6f pending until %s", in.API.Reason, pending, act.UTC().Format(time.RFC3339)))
		}
	}

	out.Multiplier = st.Current
	if in.Prev == nil {
		out.Alerts = append(out.Alerts, gates.AlertBootstrap)
		out.Pass, out.Code = true, gates.CodeOK
		return out
	}
	if in.Prev.Cmp(st.Current) == 0 {
		out.Pass, out.Code = true, gates.CodeOK
		return out
	}

	// The multiplier changed since the last accepted push: it must match a
	// known corporate action.
	ratio := cur / gates.ToFloat(in.Prev)
	if explained := explainFee(st, ratio); explained != "" {
		out.Pass, out.Code, out.Explained = true, gates.CodeOK, explained
		return out
	}
	reason, adminActivated := seenReason(st, in.Seen, in.PrevTime, in.BlockTime)
	if reason == ReasonAdministrative || adminActivated {
		return fail(gates.CodeUnexplainedChange, fmt.Sprintf("change x%.6f with Administrative reason", ratio))
	}
	from := in.PrevTime.Add(-cfg.Lookback)
	events, err := cal.Events(ctx, in.Ticker, from, in.BlockTime.Add(24*time.Hour))
	if err != nil {
		return fail(gates.CodeCalendarUnavailable, err.Error())
	}
	// With a management fee, fee periods may have passed alongside the
	// corporate action: divide out (1-fee)^k before matching.
	for k, adj := range feeAdjusted(st, ratio) {
		for _, e := range events {
			if ok, why := matches(cfg, e, adj); ok {
				if k > 0 {
					why += fmt.Sprintf(" (after %d fee period(s))", k)
				}
				out.Pass, out.Code = true, gates.CodeOK
				out.Explained = fmt.Sprintf("x%.6f matches %s %s (Backed reason %q)%s", ratio, e.Type, e.ExDate.Format("2006-01-02"), reason, why)
				return out
			}
		}
	}
	return fail(gates.CodeUnexplainedChange, fmt.Sprintf("multiplier %.12f -> %.12f (x%.6f), Backed reason %q, %d calendar events, none match",
		gates.ToFloat(in.Prev), cur, ratio, reason, len(events)))
}

func matches(cfg MultiplierConfig, e corpactions.Event, ratio float64) (bool, string) {
	if e.Ratio > 0 {
		return math.Abs(ratio/e.Ratio-1) <= cfg.RatioTolerance, ""
	}
	switch e.Type {
	case corpactions.Dividend, corpactions.SpinOff:
		if ratio > 1 && ratio-1 <= cfg.MaxUnquantifiedStep {
			return true, " (no ratio in calendar; within the unquantified-step bound)"
		}
	}
	return false, ""
}

// seenReason returns Backed's reason for the schedule that produced the
// current multiplier. A seen value matches if it equals the current
// multiplier after up to 8 fee periods, since a management fee can accrue
// between activation and the read. adminActivated reports any schedule
// with the Administrative reason that activated since the last accepted
// push, whatever its value, so a fee step cannot hide it.
func seenReason(st State, seen []keeperstate.SeenSchedule, prevTime, blockTime time.Time) (string, bool) {
	cur := gates.ToFloat(st.Current)
	f := 1.0
	if st.FeePerPeriod != nil && !st.FeePerPeriod.IsZero() {
		f = 1 - gates.ToFloat(st.FeePerPeriod)
	}
	reason, admin := "", false
	for _, s := range seen {
		if s.Reason == ReasonAdministrative && s.Activation.After(prevTime) && !s.Activation.After(blockTime) {
			admin = true
		}
		v, err := uint256.FromDecimal(s.New)
		if err != nil || cur == 0 {
			continue
		}
		nv := gates.ToFloat(v)
		for k := 0; k <= 8; k++ {
			if math.Abs(nv*math.Pow(f, float64(k))-cur)/cur < 1e-9 {
				reason = s.Reason
				break
			}
			if f == 1 {
				break
			}
		}
	}
	return reason, admin
}

// NeedsAPI reports whether the issuer API must be consulted for a name:
// a schedule is pending on-chain, there is no reference multiplier, or the
// current multiplier differs from it.
func NeedsAPI(st State, prev *uint256.Int, blockUnix uint64) bool {
	return st.HasPending(blockUnix) || prev == nil || prev.Cmp(st.Current) != 0
}

// feeAdjusted returns ratio / (1-fee)^k for k = 0..8 (only k = 0 when
// there is no fee).
func feeAdjusted(st State, ratio float64) []float64 {
	out := []float64{ratio}
	if st.FeePerPeriod == nil || st.FeePerPeriod.IsZero() {
		return out
	}
	f := 1 - gates.ToFloat(st.FeePerPeriod)
	for k := 1; k <= 8; k++ {
		out = append(out, ratio/math.Pow(f, float64(k)))
	}
	return out
}

// explainFee accepts a pure fee-accrual decay: ratio == (1-fee)^k for a
// small k with feePerPeriod > 0.
func explainFee(st State, ratio float64) string {
	if st.FeePerPeriod == nil || st.FeePerPeriod.IsZero() || ratio >= 1 {
		return ""
	}
	f := 1 - gates.ToFloat(st.FeePerPeriod)
	for k := 1; k <= 8; k++ {
		if math.Abs(ratio-math.Pow(f, float64(k))) < 1e-12 {
			return fmt.Sprintf("fee accrual, %d period(s)", k)
		}
	}
	return ""
}
