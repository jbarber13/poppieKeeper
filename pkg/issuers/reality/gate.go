package reality

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/corpactions"
	"github.com/oku-trade/poppie/pkg/gates"
)

// Reality gate codes (shared codes: gates.CodeSplitPending, gates.CodeUnexplainedChange,
// gates.CodeIssuerPaused, gates.CodeCalendarUnavailable, gates.AlertBootstrap).
const (
	// CodeSplitRegimePending: an explained split executed on-chain, but
	// the equity source still quotes the pre-split price (RE-5: Reality
	// executes hours before the ex-date open). Planned; pages after
	// the ex-date open + RegimeGrace.
	CodeSplitRegimePending = "split_regime_pending"
	// CodeSplitNotExecuted: a split's effective time passed unexecuted
	// and the equity source already quotes post-split (RE-4).
	CodeSplitNotExecuted     = "split_not_executed"
	CodeRebaseIndexSet       = "reality_rebase_index_set"
	CodeNotScaledUI          = "reality_not_erc8056"
	CodeRegistryReplaced     = "reality_registry_replaced"
	CodeBeaconChanged        = "reality_beacon_changed"
	CodeRegistryIncomplete   = "reality_registry_incomplete"
	AlertActionUnexecuted    = "registry_action_unexecuted"
	AlertActionsNetZero      = "registry_actions_net_zero"
	AlertDividendOverBreak   = "dividend_exceeds_breaker"
	AlertActionExecutedEarly = "registry_action_executed_early"
	// CodeDelisted: isDelisted() is true (page). CodeRelisted: the token was
	// delisted and is now relisted; held until a human clears it (page).
	CodeDelisted = "reality_delisted"
	CodeRelisted = "reality_relisted"
	// AlertDuplicateOpen: an open action repeats the ratio of an action
	// already executed on the same token (the RE-14 / RE-19 cancel bug).
	AlertDuplicateOpen = "registry_duplicate_open"
)

// RealityConfig sets the Reality split gate.
type RealityConfig struct {
	// Lookahead: a registry split effective within this window ahead
	// holds the name (split_pending) until its post-split regime is
	// confirmed. Default 0: hold from the effective time. Before Reality
	// executes, the multiplier and the equity quote are read at one block
	// and are on the same side of the split, so a push is correct, and the
	// pushed price per raw token stays correct across the execution
	// (equity / r x multiplier x r). A longer look-ahead only makes the
	// name stale (no borrow, withdraw or liquidation) for no gain.
	Lookahead time.Duration
	// DividendLookahead: calendar dividends with an ex-date this far ahead
	// are checked against the breaker (dividend_exceeds_breaker).
	DividendLookahead time.Duration
	// PendingGrace: the hold continues this long after the effective
	// time if the action is unexecuted; after it, the unexecuted action
	// pages (RE-4) and the name is held only if the equity already moved.
	PendingGrace time.Duration
	// RegimeGrace: split_regime_pending pages once it lasts past the
	// ex-date regular open plus this.
	RegimeGrace time.Duration
	// RatioTolerance: relative tolerance matching the multiplier step to
	// the registry ratio and the calendar ratio.
	RatioTolerance float64
	// CalendarWindow: calendar entries count within this window around
	// the action's effective time.
	CalendarWindow time.Duration
	// ExecutionWindow: the registry executes an action only up to this
	// long after its date (120 days, ExpirationDurationUpdated, RE-20).
	// An open action past it can no longer change the multiplier.
	ExecutionWindow time.Duration
}

// Open reports whether a can still be executed at now: not executed, not
// cancelled, and inside the registry's execution window.
func (c RealityConfig) Open(a Action, now time.Time) bool {
	if a.Executed() || a.Cancelled() {
		return false
	}
	return c.ExecutionWindow <= 0 || !now.After(a.EffectiveAt.Add(c.ExecutionWindow))
}

// DuplicateOpen lists open Rebase actions whose ratio repeats an action
// already executed on the same token (RE-14, RE-19: Reality's cancel bug
// left such actions executable). actions are one token's.
func DuplicateOpen(cfg RealityConfig, actions []Action, now time.Time) []Action {
	var out []Action
	for _, a := range actions {
		if !cfg.Open(a, now) {
			continue
		}
		for _, e := range actions {
			if e.Executed() && e.ID != a.ID && e.FromBps == a.FromBps && e.ToBps == a.ToBps {
				out = append(out, a)
				break
			}
		}
	}
	return out
}

func DefaultRealityConfig() RealityConfig {
	return RealityConfig{
		Lookahead:         0,
		DividendLookahead: 24 * time.Hour,
		PendingGrace:      4 * time.Hour,
		RegimeGrace:       2 * time.Hour,
		RatioTolerance:    0.001,
		CalendarWindow:    4 * 24 * time.Hour,
		ExecutionWindow:   120 * 24 * time.Hour,
	}
}

// RealityInput is everything the gate looks at for one rToken.
type RealityInput struct {
	Symbol, Ticker string
	Now            time.Time
	OnChain        State
	// Registry is the configured action registry.
	Registry common.Address
	// Prev / PrevTime: multiplier and time of the last accepted push (keeper
	// state); Prev nil means none (bootstrap).
	Prev      *uint256.Int
	PrevTime  time.Time
	PrevBlock uint64 // pinned block of the last accepted push (0: unknown)
	// Equity is the primary stock price (18 dp); LastPrice the oracle's
	// last price (18 dp; nil or zero skips the regime check).
	Equity    *uint256.Int
	LastPrice *uint256.Int
	// Actions are this token's Rebase actions from the registry book.
	Actions      []Action
	Consumed     map[common.Hash]time.Time
	CalendarUsed map[string]common.Hash
}

// RealityVerdict extends gates.MultiplierVerdict with the paging class and what
// to record once the push lands.
type RealityVerdict struct {
	gates.MultiplierVerdict
	Planned, Page bool
	// Consume: executed actions this push accounts for.
	Consume []common.Hash
	// CalendarKey: the calendar entry used to explain the step.
	CalendarKey string
	// Unexecuted: actions past effective + PendingGrace, still unexecuted
	// (alert once each).
	Unexecuted []Action
}

// Reality applies the Reality split gate: hold and skip, fail closed, never
// price through the gap between a multiplier step and the equity source.
func Gate(ctx context.Context, cfg RealityConfig, cal corpactions.Calendar, in RealityInput) RealityVerdict {
	out := RealityVerdict{}
	st := in.OnChain
	fail := func(code string, planned, page bool, detail string, args ...any) RealityVerdict {
		out.Pass, out.Code, out.Planned, out.Page = false, code, planned, page
		out.Detail = fmt.Sprintf("%s: %s", in.Symbol, fmt.Sprintf(detail, args...))
		return out
	}
	switch {
	case !st.ScaledUI:
		return fail(CodeNotScaledUI, false, true, "supportsInterface(0xa60bf13d) is false")
	case st.RebaseIndex == nil || st.RebaseIndex.Cmp(One) != 0:
		return fail(CodeRebaseIndexSet, false, true, "rebaseIndex %v != 1e18: balances are no longer static (RE-3)", st.RebaseIndex)
	case st.Registry != in.Registry:
		return fail(CodeRegistryReplaced, false, true, "action registry %s, configured %s", st.Registry.Hex(), in.Registry.Hex())
	case st.Paused:
		return fail(gates.CodeIssuerPaused, false, false, "token paused")
	}
	cur := st.UIMultiplier
	out.Multiplier = cur

	// Executed actions not yet accounted for by an accepted push: after
	// the block the last push was priced at (or its time, for state
	// written before blocks were recorded); on bootstrap, within the
	// calendar window.
	var executed []Action
	for _, a := range in.Actions {
		if !a.Executed() {
			continue
		}
		switch {
		case in.Prev == nil:
			if a.ExecutedAt.Before(in.Now.Add(-cfg.CalendarWindow)) {
				continue
			}
		case in.PrevBlock != 0:
			if a.ExecutedBlock <= in.PrevBlock {
				continue
			}
		default:
			if !a.ExecutedAt.After(in.PrevTime) {
				continue
			}
		}
		if _, ok := in.Consumed[a.ID]; ok {
			continue
		}
		executed = append(executed, a)
	}

	unchanged := in.Prev != nil && in.Prev.Cmp(cur) == 0
	if in.Prev == nil || unchanged {
		// No step to explain. Hold a split that is due, or overdue but
		// already priced in by the equity source.
		for _, a := range in.Actions {
			if !cfg.Open(a, in.Now) {
				continue
			}
			if _, ok := in.Consumed[a.ID]; ok {
				continue
			}
			lo, hi := a.EffectiveAt.Add(-cfg.Lookahead), a.EffectiveAt.Add(cfg.PendingGrace)
			if !in.Now.Before(lo) && !in.Now.After(hi) {
				return fail(gates.CodeSplitPending, true, false, "registry %s, not executed yet", a)
			}
			if in.Now.After(hi) {
				if regime(in.Equity, cur, in.LastPrice, 1/a.Ratio()) {
					return fail(CodeSplitNotExecuted, false, true,
						"registry %s unexecuted, but the equity source already quotes post-split (equity x multiplier ~ last x %.6f)", a, 1/a.Ratio())
				}
				out.Unexecuted = append(out.Unexecuted, a)
			}
		}
		if in.Prev == nil {
			// Bootstrap: a recent execution must still be priced on the
			// same side of the split.
			r := 1.0
			for _, a := range executed {
				r *= a.Ratio()
				out.Consume = append(out.Consume, a.ID)
			}
			if len(executed) > 0 && regime(in.Equity, cur, in.LastPrice, r) {
				return fail(CodeSplitRegimePending, true, false, "bootstrap after %d recent execution(s) (x%.6f): equity still pre-split", len(executed), r)
			}
			out.Alerts = append(out.Alerts, gates.AlertBootstrap)
		} else if len(executed) > 0 {
			// Executions that net to no change (for example rCRWD: early
			// split, reversed, RE-4).
			for _, a := range executed {
				out.Consume = append(out.Consume, a.ID)
			}
			out.Alerts = append(out.Alerts, AlertActionsNetZero)
		}
		out.Pass, out.Code = true, gates.CodeOK
		return out
	}

	// The multiplier stepped since the last accepted push.
	step := gates.ToFloat(cur) / gates.ToFloat(in.Prev)
	if len(executed) == 0 {
		return fail(gates.CodeUnexplainedChange, false, true, "uiMultiplier %s -> %s (x%.6f) with no executed registry action since the last accepted push", in.Prev, cur, step)
	}
	if len(executed) > 1 {
		ids := make([]string, len(executed))
		for i, a := range executed {
			ids[i] = a.String()
		}
		return fail(gates.CodeUnexplainedChange, false, true, "uiMultiplier x%.6f after %d registry executions (%s): each explains one step only", step, len(executed), strings.Join(ids, "; "))
	}
	a := executed[0]
	r := a.Ratio()
	if math.Abs(step/r-1) > cfg.RatioTolerance {
		return fail(gates.CodeUnexplainedChange, false, true, "uiMultiplier x%.6f does not match registry %s (x%.6f)", step, a, r)
	}
	events, err := cal.Events(ctx, in.Ticker, a.EffectiveAt.Add(-cfg.CalendarWindow), a.EffectiveAt.Add(cfg.CalendarWindow))
	if err != nil {
		return fail(gates.CodeCalendarUnavailable, false, false, "%v", err)
	}
	var match *corpactions.Event
	var used []string
	for i, e := range events {
		switch e.Type {
		case corpactions.Split, corpactions.ReverseSplit, corpactions.Approval:
		default:
			continue // a dividend never explains a Reality multiplier change
		}
		if e.Ratio <= 0 || math.Abs(r/e.Ratio-1) > cfg.RatioTolerance {
			continue
		}
		if prev, ok := in.CalendarUsed[CalendarKey(e)]; ok && prev != a.ID {
			used = append(used, fmt.Sprintf("%s %s already explained %s", e.Type, e.ExDate.Format("2006-01-02"), prev.Hex()[:10]))
			continue
		}
		match = &events[i]
		break
	}
	if match == nil {
		why := fmt.Sprintf("%d calendar events, none matches x%.6f", len(events), r)
		if len(used) > 0 {
			why = strings.Join(used, "; ")
		}
		return fail(gates.CodeUnexplainedChange, false, true, "uiMultiplier x%.6f matches registry %s, but no corporate-action calendar entry: %s", step, a, why)
	}

	// Regime: is the equity source already on the post-split side?
	if regime(in.Equity, cur, in.LastPrice, r) {
		deadline := ExDateOpen(match.ExDate).Add(cfg.RegimeGrace)
		late := in.Now.After(deadline)
		return fail(CodeSplitRegimePending, true, late,
			"registry %s executed %s; equity x new multiplier ~ last x %.4f (equity still pre-split); pages after %s",
			a, a.ExecutedAt.UTC().Format(time.RFC3339), r, deadline.UTC().Format(time.RFC3339))
	}
	out.Pass, out.Code = true, gates.CodeOK
	out.Consume = []common.Hash{a.ID}
	out.CalendarKey = CalendarKey(*match)
	out.Explained = fmt.Sprintf("x%.6f matches registry %s (executed %s) and %s %s",
		step, a, a.ExecutedAt.UTC().Format(time.RFC3339), match.Type, match.ExDate.Format("2006-01-02"))
	return out
}

// regime reports that equity x mult sits closer to last x r than to last:
// the price computed now would carry a step of r (the multiplier and the
// equity source are on different sides of a split). False when it cannot
// tell (no last price, no equity, r == 1).
func regime(equity, mult, last *uint256.Int, r float64) bool {
	if equity == nil || last == nil || last.IsZero() || mult == nil || r <= 0 || r == 1 {
		return false
	}
	cand := gates.ToFloat(equity) * gates.ToFloat(mult)
	x := math.Log(cand / gates.ToFloat(last))
	return math.Abs(x-math.Log(r)) < math.Abs(x)
}

// CalendarKey identifies one calendar entry.
func CalendarKey(e corpactions.Event) string {
	return fmt.Sprintf("%s|%s|%s|%g", strings.ToUpper(e.Ticker), e.Type, e.ExDate.UTC().Format("2006-01-02"), e.Ratio)
}

var newYork = mustLoadLocation("America/New_York")

func mustLoadLocation(name string) *time.Location {
	l, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return l
}

// ExDateOpen is the US regular-session open (09:30 New York) on the
// calendar ex-date (its UTC calendar day).
func ExDateOpen(exDate time.Time) time.Time {
	y, m, d := exDate.UTC().Date()
	return time.Date(y, m, d, 9, 30, 0, 0, newYork)
}

// RealityDividendWarnings lists calendar dividends for ticker with an
// ex-date in [now-24h, now+lookahead] whose expected price drop exceeds
// the per-push breaker. The drop is Amount/equity when the cash amount is
// known, else 1 - 1/Ratio. Dividends never touch the Reality multiplier:
// the ex-date drop goes through the stock gate and the breaker preflight
// like any move (RE-9), so a large one is skipped by the guards.
func RealityDividendWarnings(ctx context.Context, cal corpactions.Calendar, ticker string, now time.Time, lookahead time.Duration, equity float64, breakerBps uint64) ([]string, error) {
	events, err := cal.Events(ctx, ticker, now.Add(-24*time.Hour), now.Add(lookahead))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range events {
		if e.Type != corpactions.Dividend {
			continue
		}
		var drop float64
		switch {
		case e.Amount > 0 && equity > 0:
			drop = e.Amount / equity
		case e.Ratio > 1:
			drop = 1 - 1/e.Ratio
		default:
			continue
		}
		if bps := drop * 10_000; bps > float64(breakerBps) {
			out = append(out, fmt.Sprintf("%s dividend ex %s: expected drop %.0f bps > breaker %d bps", ticker, e.ExDate.Format("2006-01-02"), bps, breakerBps))
		}
	}
	return out, nil
}
