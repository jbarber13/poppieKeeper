package reality

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/internal/datastreams"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// Codes (classes live in internal/decide).
const (
	CodeOK                = "ok"
	CodeSplitPending      = "split_pending"
	CodeUnexplainedChange = "unexplained_multiplier_change"
	CodeIssuerPaused      = "issuer_paused"
	CodeIssuerReadFailed  = "issuer_read_failed"
	// CodeSplitRegimePending: an explained split executed, but the equity
	// source still quotes pre-split (RE-5). CodeSplitRegimeOverdue: the same,
	// past the ex-date open + RegimeGrace.
	CodeSplitRegimePending = "split_regime_pending"
	CodeSplitRegimeOverdue = "split_regime_overdue"
	// CodeSplitNotExecuted: a split's effective time passed unexecuted and
	// the equity source already quotes post-split (RE-4).
	CodeSplitNotExecuted   = "split_not_executed"
	CodeRebaseIndexSet     = "reality_rebase_index_set"
	CodeNotScaledUI        = "reality_not_erc8056"
	CodeRegistryReplaced   = "reality_registry_replaced"
	CodeBeaconChanged      = "reality_beacon_changed"
	CodeBeaconUpgraded     = "reality_beacon_upgraded" // info: an upgrade that does not trip
	CodeRegistryIncomplete = "reality_registry_incomplete"
	CodeLogUndecodable     = "reality_log_undecodable"
	CodeDelisted           = "reality_delisted"
	CodeRelisted           = "reality_relisted"
	// CodeActionChangedUnlisted: a registry update changed an action of a
	// token the profile does not list (logged, not paged).
	CodeActionChangedUnlisted = "reality_action_changed_unlisted"

	AlertBootstrap           = "multiplier_bootstrapped"
	AlertActionUnexecuted    = "registry_action_unexecuted"
	AlertActionsNetZero      = "registry_actions_net_zero"
	AlertDividendOverBreak   = "dividend_exceeds_breaker"
	AlertActionExecutedEarly = "registry_action_executed_early"
	// AlertDuplicateOpen: an open action repeats the ratio of an action
	// already executed on the same token (RE-14, RE-19).
	AlertDuplicateOpen = "registry_duplicate_open"
)

// Config is the split gate configuration.
type Config struct {
	// Lookahead: a split effective within this window ahead holds the name.
	Lookahead time.Duration
	// DividendLookahead: calendar dividends this far ahead are checked against the breaker.
	DividendLookahead time.Duration
	// PendingGrace: the hold continues this long after the effective time
	// while unexecuted; after it, the action pages once (RE-4).
	PendingGrace time.Duration
	// RegimeGrace: split_regime_pending turns overdue after the ex-date open plus this.
	RegimeGrace time.Duration
	// RatioTolerance matches the step to the registry and calendar ratios.
	RatioTolerance float64
	// CalendarWindow: calendar entries count within this window of the effective time.
	CalendarWindow time.Duration
	// ExecutionWindow: the registry executes an action only up to this long after its date (RE-20).
	ExecutionWindow time.Duration
	// PruneAfter drops actions this long after their effective time.
	PruneAfter time.Duration
}

// ConfigFrom builds the gate configuration from the profile.
func ConfigFrom(r profile.Reality) Config {
	return Config{
		Lookahead: r.Lookahead.Duration, DividendLookahead: r.DividendLookahead.Duration,
		PendingGrace: r.PendingGrace.Duration, RegimeGrace: r.RegimeGrace.Duration,
		RatioTolerance: r.RatioTolerance, CalendarWindow: r.CalendarWindow.Duration,
		ExecutionWindow: r.ExecutionWindow.Duration, PruneAfter: r.PruneAfter.Duration,
	}
}

// Open reports whether a can still be executed at now.
func (c Config) Open(a Action, now time.Time) bool {
	if a.Executed() || a.Cancelled() {
		return false
	}
	return c.ExecutionWindow <= 0 || !now.After(a.EffectiveAt.Add(c.ExecutionWindow))
}

// DuplicateOpen lists open Rebase actions whose ratio repeats an action
// already executed on the same token. actions are one token's.
func DuplicateOpen(cfg Config, actions []Action, now time.Time) []Action {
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

// Input is everything the split gate looks at for one rToken.
type Input struct {
	Symbol, Ticker string
	Now            time.Time
	OnChain        TokenState
	Registry       common.Address // the configured action registry
	// Prev / PrevTime / PrevBlock: the last accepted push; Prev nil is bootstrap.
	Prev      *uint256.Int
	PrevTime  time.Time
	PrevBlock uint64
	// Equity is the primary stock price; LastPrice the oracle's (18 dp).
	Equity    *uint256.Int
	LastPrice *uint256.Int
	// Actions are this token's Rebase actions.
	Actions      []Action
	Consumed     map[common.Hash]time.Time
	CalendarUsed map[string]common.Hash
}

// Verdict is the split gate's result.
type Verdict struct {
	Pass       bool
	Code       string
	Detail     string
	Multiplier *uint256.Int
	Alerts     []string
	Explained  string
	// Consume: executed actions the push accounts for.
	Consume []common.Hash
	// CalendarKey: the calendar entry used to explain the step.
	CalendarKey string
	// Unexecuted: actions past effective + PendingGrace, still unexecuted.
	Unexecuted []Action
}

// Gate applies the split gate: hold and skip, fail closed, never price
// through the gap between a multiplier step and the equity source.
func Gate(cfg Config, cal []state.CalendarEvent, in Input) Verdict {
	out := Verdict{}
	st := in.OnChain
	fail := func(code string, detail string, args ...any) Verdict {
		out.Pass, out.Code = false, code
		out.Detail = fmt.Sprintf("%s: %s", in.Symbol, fmt.Sprintf(detail, args...))
		return out
	}
	switch {
	case !st.ScaledUI:
		return fail(CodeNotScaledUI, "supportsInterface(0xa60bf13d) is false")
	case st.RebaseIndex == nil || st.RebaseIndex.Cmp(One) != 0:
		return fail(CodeRebaseIndexSet, "rebaseIndex %v != 1e18: balances are no longer static (RE-3)", st.RebaseIndex)
	case st.Registry != in.Registry:
		return fail(CodeRegistryReplaced, "action registry %s, configured %s", st.Registry.Hex(), in.Registry.Hex())
	case st.Paused:
		return fail(CodeIssuerPaused, "token paused")
	}
	cur := st.UIMultiplier
	out.Multiplier = cur

	// Executed actions not yet accounted for by an accepted push.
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
				return fail(CodeSplitPending, "registry %s, not executed yet", a)
			}
			if in.Now.After(hi) {
				if regime(in.Equity, cur, in.LastPrice, 1/a.Ratio()) {
					return fail(CodeSplitNotExecuted,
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
				return fail(CodeSplitRegimePending, "bootstrap after %d recent execution(s) (x%.6f): equity still pre-split", len(executed), r)
			}
			out.Alerts = append(out.Alerts, AlertBootstrap)
		} else if len(executed) > 0 {
			// Executions that net to no change (rCRWD, RE-4).
			for _, a := range executed {
				out.Consume = append(out.Consume, a.ID)
			}
			out.Alerts = append(out.Alerts, AlertActionsNetZero)
		}
		out.Pass, out.Code = true, CodeOK
		return out
	}

	// The multiplier stepped since the last accepted push.
	step := datastreams.Float18(cur) / datastreams.Float18(in.Prev)
	if len(executed) == 0 {
		return fail(CodeUnexplainedChange, "uiMultiplier %s -> %s (x%.6f) with no executed registry action since the last accepted push", in.Prev, cur, step)
	}
	if len(executed) > 1 {
		ids := make([]string, len(executed))
		for i, a := range executed {
			ids[i] = a.String()
		}
		return fail(CodeUnexplainedChange, "uiMultiplier x%.6f after %d registry executions (%s): each explains one step only", step, len(executed), strings.Join(ids, "; "))
	}
	a := executed[0]
	r := a.Ratio()
	if math.Abs(step/r-1) > cfg.RatioTolerance {
		return fail(CodeUnexplainedChange, "uiMultiplier x%.6f does not match registry %s (x%.6f)", step, a, r)
	}
	events := state.CalendarBetween(cal, in.Ticker, a.EffectiveAt.Add(-cfg.CalendarWindow), a.EffectiveAt.Add(cfg.CalendarWindow))
	var match *state.CalendarEvent
	var used []string
	for i, e := range events {
		switch e.Type {
		case state.Split, state.ReverseSplit, state.Approval:
		default:
			continue // a dividend never explains a Reality multiplier change
		}
		if e.Ratio <= 0 || math.Abs(r/e.Ratio-1) > cfg.RatioTolerance {
			continue
		}
		if prev, ok := in.CalendarUsed[e.Key()]; ok && prev != a.ID {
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
		return fail(CodeUnexplainedChange, "uiMultiplier x%.6f matches registry %s, but no corporate-action calendar entry: %s", step, a, why)
	}

	// Regime: is the equity source already on the post-split side?
	if regime(in.Equity, cur, in.LastPrice, r) {
		deadline := ExDateOpen(match.ExDate).Add(cfg.RegimeGrace)
		code := CodeSplitRegimePending
		if in.Now.After(deadline) {
			code = CodeSplitRegimeOverdue
		}
		return fail(code, "registry %s executed %s; equity x new multiplier ~ last x %.4f (equity still pre-split); overdue after %s",
			a, a.ExecutedAt.UTC().Format(time.RFC3339), r, deadline.UTC().Format(time.RFC3339))
	}
	out.Pass, out.Code = true, CodeOK
	out.Consume = []common.Hash{a.ID}
	out.CalendarKey = match.Key()
	out.Explained = fmt.Sprintf("x%.6f matches registry %s (executed %s) and %s %s",
		step, a, a.ExecutedAt.UTC().Format(time.RFC3339), match.Type, match.ExDate.Format("2006-01-02"))
	return out
}

// regime reports that equity x mult sits closer to last x r than to last.
// False when it cannot tell (no last price, no equity, r == 1).
func regime(equity, mult, last *uint256.Int, r float64) bool {
	if equity == nil || last == nil || last.IsZero() || mult == nil || r <= 0 || r == 1 {
		return false
	}
	cand := datastreams.Float18(equity) * datastreams.Float18(mult)
	x := math.Log(cand / datastreams.Float18(last))
	return math.Abs(x-math.Log(r)) < math.Abs(x)
}

// ExDateOpen is 09:30 New York on the calendar ex-date (its UTC day).
func ExDateOpen(exDate time.Time) time.Time {
	y, m, d := exDate.UTC().Date()
	return time.Date(y, m, d, 9, 30, 0, 0, datastreams.NewYork)
}

// DividendWarnings lists calendar dividends for ticker with an ex-date in
// [now-24h, now+lookahead] whose expected drop (Amount/equity, else
// 1 - 1/Ratio) exceeds the per-push breaker.
func DividendWarnings(cal []state.CalendarEvent, ticker string, now time.Time, lookahead time.Duration, equity float64, breakerBps uint64) []DividendWarning {
	var out []DividendWarning
	for _, e := range state.CalendarBetween(cal, ticker, now.Add(-24*time.Hour), now.Add(lookahead)) {
		if e.Type != state.Dividend {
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
			out = append(out, DividendWarning{Key: fmt.Sprintf("%s|%g", e.Key(), e.Amount), Detail: fmt.Sprintf("%s dividend ex %s: expected drop %.0f bps > breaker %d bps", ticker, e.ExDate.Format("2006-01-02"), bps, breakerBps)})
		}
	}
	return out
}

// DividendWarning is one dividend whose expected drop exceeds the breaker;
// Key identifies the entry (calendar key and amount).
type DividendWarning struct {
	Key    string
	Detail string
}
