package reality

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
)

// The rSOXX 3:1 split (RE-5): effective 2026-11-05 07:00 UTC, executed
// 08:30 UTC; SOXX trades split-adjusted from the 14:30 UTC open.
var (
	rReg   = common.HexToAddress("0xd01f8AA971A3f4d13d52299bDD30225B1D7F40F1")
	rTok   = common.HexToAddress("0x8E4Ad4Ee23d909AEfcC50A93fF367C36881C6fc0")
	soxxEf = time.Date(2026, 11, 5, 7, 0, 0, 0, time.UTC)
	soxxEx = time.Date(2026, 11, 5, 8, 30, 18, 0, time.UTC)
	exDay  = time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
)

func u(s string) *uint256.Int { return uint256.MustFromDecimal(s) }

func p18(f float64) *uint256.Int {
	i, _ := new(big.Float).Mul(big.NewFloat(f), big.NewFloat(1e18)).Int(nil)
	v, _ := uint256.FromBig(i)
	return v
}

func act(id byte, from, to uint64, eff time.Time) Action {
	return Action{ID: common.Hash{id}, Token: rTok, Kind: KindRebase, TypeName: "Rebase", FromBps: from, ToBps: to, EffectiveAt: eff, CreatedBlock: 10}
}

func executed(a Action, block uint64, at time.Time) Action {
	a.ExecutedBlock, a.ExecutedAt = block, at
	return a
}

func rstate(mult string) TokenState {
	return TokenState{UIMultiplier: u(mult), RebaseIndex: u("1000000000000000000"), ScaledUI: true, Registry: rReg}
}

// base: last push at 03:00 UTC (block 50) with multiplier 1 and price 300.
func rin(now time.Time, mult string, equity float64, actions ...Action) Input {
	return Input{
		Symbol: "rSOXX", Ticker: "SOXX", Now: now, OnChain: rstate(mult), Registry: rReg,
		Prev: u("1000000000000000000"), PrevTime: time.Date(2026, 11, 5, 3, 0, 0, 0, time.UTC), PrevBlock: 50,
		Equity: p18(equity), LastPrice: p18(300), Actions: actions,
		Consumed: map[common.Hash]time.Time{}, CalendarUsed: map[string]common.Hash{},
	}
}

var splitCal = calendar{{Ticker: "SOXX", Type: state.Split, ExDate: exDay, Ratio: 3}}

func TestRealityTokenChecks(t *testing.T) {
	cfg := testConfig(t)
	now := soxxEx.Add(time.Hour)
	cases := []struct {
		name  string
		mod   func(*Input)
		code  string
		class decide.Class
	}{
		{"ok", func(*Input) {}, CodeOK, ""},
		{"not erc-8056", func(in *Input) { in.OnChain.ScaledUI = false }, CodeNotScaledUI, decide.Page},
		{"rebase index set", func(in *Input) { in.OnChain.RebaseIndex = u("500000000000000000") }, CodeRebaseIndexSet, decide.Page},
		{"registry replaced", func(in *Input) { in.OnChain.Registry = common.HexToAddress("0xd0d0") }, CodeRegistryReplaced, decide.Page},
		{"paused", func(in *Input) { in.OnChain.Paused = true }, CodeIssuerPaused, decide.Warn},
	}
	for _, c := range cases {
		in := rin(now, "1000000000000000000", 300)
		c.mod(&in)
		v := Gate(cfg, splitCal, in)
		require.Equal(t, c.code, v.Code, c.name+": "+v.Detail)
		require.Equal(t, c.code == CodeOK, v.Pass, c.name)
		if c.class != "" {
			require.Equal(t, c.class, decide.ClassOf(v.Code), c.name)
		}
	}
}

func TestRealitySplitPending(t *testing.T) {
	cfg := testConfig(t)
	a := act(1, 10000, 30000, soxxEf)
	one := "1000000000000000000"

	// Before the effective time, the multiplier and the equity are on the
	// same side of the split: pushed (created 3 days ahead, or 10 h before).
	for _, now := range []time.Time{soxxEf.Add(-72 * time.Hour), soxxEf.Add(-10 * time.Hour)} {
		v := Gate(cfg, splitCal, rin(now, one, 300, a))
		require.True(t, v.Pass, v.Detail)
	}

	// From the effective time, while not yet executed: held, planned, no
	// page.
	var v Verdict
	for _, now := range []time.Time{soxxEf, soxxEf.Add(90 * time.Minute)} {
		v = Gate(cfg, splitCal, rin(now, one, 300, a))
		require.Equal(t, CodeSplitPending, v.Code, v.Detail)
		require.Equal(t, decide.Info, decide.ClassOf(v.Code))
	}

	// Cancelled: not held.
	c := a
	c.CancelledBlock = 20
	v = Gate(cfg, splitCal, rin(soxxEf.Add(-time.Hour), one, 300, c))
	require.True(t, v.Pass, v.Detail)

	// A longer look-ahead holds earlier.
	long := cfg
	long.Lookahead = 24 * time.Hour
	v = Gate(long, splitCal, rin(soxxEf.Add(-10*time.Hour), one, 300, a))
	require.Equal(t, CodeSplitPending, v.Code, v.Detail)

	// Bootstrap (no keeper state) during the window: still held.
	in := rin(soxxEf.Add(time.Minute), one, 300, a)
	in.Prev = nil
	v = Gate(cfg, splitCal, in)
	require.Equal(t, CodeSplitPending, v.Code)
}

func TestRealityUnexecutedPastEffective(t *testing.T) {
	cfg := testConfig(t)
	a := act(1, 10000, 30000, soxxEf)
	one := "1000000000000000000"
	late := soxxEf.Add(cfg.PendingGrace + time.Hour)

	// Equity still pre-split: pushed, with the action reported for a
	// one-shot page (RE-4: rMTUM, rQUAL).
	v := Gate(cfg, splitCal, rin(late, one, 300, a))
	require.True(t, v.Pass, v.Detail)
	require.Len(t, v.Unexecuted, 1)

	// The ex-date open: equity is split-adjusted (100) but the multiplier
	// is still 1: equity x 1 ~ last / 3. Held and paged.
	v = Gate(cfg, splitCal, rin(late, one, 100, a))
	require.Equal(t, CodeSplitNotExecuted, v.Code, v.Detail)
	require.Equal(t, decide.Page, decide.ClassOf(v.Code))
}

func TestRealityExplainedSplit(t *testing.T) {
	cfg := testConfig(t)
	a := executed(act(1, 10000, 30000, soxxEf), 100, soxxEx)
	three := "3000000000000000000"

	// 09:05 UTC (pre-market): equity still pre-split (300 x 3 = 900 vs last
	// 300): held, planned, no page before the ex-date open + grace.
	now := soxxEx.Add(35 * time.Minute)
	v := Gate(cfg, splitCal, rin(now, three, 300, a))
	require.Equal(t, CodeSplitRegimePending, v.Code, v.Detail)
	require.Equal(t, decide.Info, decide.ClassOf(v.Code))
	// Just before the open + 2 h: still planned.
	v = Gate(cfg, splitCal, rin(time.Date(2026, 11, 5, 16, 29, 0, 0, time.UTC), three, 300, a))
	require.Equal(t, CodeSplitRegimePending, v.Code)

	// Still pre-split after the open (14:30 UTC, EST) + 2 h: pages.
	v = Gate(cfg, splitCal, rin(time.Date(2026, 11, 5, 16, 45, 0, 0, time.UTC), three, 300, a))
	require.Equal(t, CodeSplitRegimeOverdue, v.Code)
	require.Equal(t, decide.Page, decide.ClassOf(v.Code))

	// Post-split equity: 100 x 3 = 300, a 0% move. Accepted.
	v = Gate(cfg, splitCal, rin(now, three, 100, a))
	require.True(t, v.Pass, v.Detail)
	require.Equal(t, three, v.Multiplier.Dec())
	require.Equal(t, []common.Hash{a.ID}, v.Consume)
	require.Equal(t, "SOXX|split|2026-11-05|3", v.CalendarKey)
	require.Contains(t, v.Explained, "registry")

	// Without a last price the regime cannot be checked: the breaker
	// preflight decides.
	in := rin(now, three, 300, a)
	in.LastPrice = nil
	require.True(t, Gate(cfg, splitCal, in).Pass)
}

func TestRealityReverseSplit(t *testing.T) {
	cfg := testConfig(t)
	a := executed(act(1, 100000, 10000, soxxEf), 100, soxxEx)
	cal := calendar{{Ticker: "SOXX", Type: state.ReverseSplit, ExDate: exDay, Ratio: 0.1}}
	in := rin(soxxEx.Add(time.Hour), "100000000000000000", 3000, a)
	v := Gate(cfg, cal, in)
	require.True(t, v.Pass, v.Detail)
	in.Equity = p18(300) // pre-reverse-split equity: 300 x 0.1 = 30 vs last 300
	v = Gate(cfg, cal, in)
	require.Equal(t, CodeSplitRegimePending, v.Code, v.Detail)
}

func TestRealityUnexplained(t *testing.T) {
	cfg := testConfig(t)
	now := soxxEx.Add(time.Hour)
	three := "3000000000000000000"
	a := executed(act(1, 10000, 30000, soxxEf), 100, soxxEx)

	check := func(name string, cal calendar, in Input, code string, contains string) {
		t.Helper()
		v := Gate(cfg, cal, in)
		require.Equal(t, code, v.Code, name+": "+v.Detail)
		require.Contains(t, v.Detail, contains, name)
		if code == CodeUnexplainedChange {
			require.Equal(t, decide.Page, decide.ClassOf(v.Code), name)
		}
	}
	// A step with no executed registry action.
	check("no action", splitCal, rin(now, three, 100), CodeUnexplainedChange, "no executed registry action")
	// Executed before the last accepted push (already reflected).
	old := executed(act(1, 10000, 30000, soxxEf), 40, soxxEx)
	check("action before last push", splitCal, rin(now, three, 100, old), CodeUnexplainedChange, "no executed registry action")
	// Already consumed by an accepted push.
	in := rin(now, three, 100, a)
	in.Consumed[a.ID] = now
	check("consumed", splitCal, in, CodeUnexplainedChange, "no executed registry action")
	// Ratio differs from the registry.
	check("ratio", splitCal, rin(now, "2000000000000000000", 150, a), CodeUnexplainedChange, "does not match registry")
	// No calendar entry.
	check("no calendar", calendar{}, rin(now, three, 100, a), CodeUnexplainedChange, "no corporate-action calendar entry")
	// A dividend never explains a Reality multiplier change.
	div := calendar{{Ticker: "SOXX", Type: state.Dividend, ExDate: exDay, Ratio: 3}}
	check("dividend", div, rin(now, three, 100, a), CodeUnexplainedChange, "none matches")
	// Calendar ratio differs.
	check("calendar ratio", calendar{{Ticker: "SOXX", Type: state.Split, ExDate: exDay, Ratio: 2}}, rin(now, three, 100, a), CodeUnexplainedChange, "none matches")
	// Calendar entry outside the window around the effective time.
	check("calendar window", calendar{{Ticker: "SOXX", Type: state.Split, ExDate: exDay.Add(-10 * 24 * time.Hour), Ratio: 3}}, rin(now, three, 100, a), CodeUnexplainedChange, "0 calendar events")
}

// rHON (RE-4): the 2->1 reverse split executed twice on 2026-06-29 under
// two action IDs.
func TestRealityDoubleExecution(t *testing.T) {
	cfg := testConfig(t)
	eff := time.Date(2026, 6, 29, 4, 0, 0, 0, time.UTC)
	cal := calendar{{Ticker: "SOXX", Type: state.ReverseSplit, ExDate: time.Date(2026, 6, 29, 0, 0, 0, 0, time.UTC), Ratio: 0.5}}
	a1 := executed(act(1, 20000, 10000, eff), 100, eff.Add(41*time.Second))
	a2 := executed(act(2, 20000, 10000, eff), 200, eff.Add(6*time.Hour+49*time.Minute))
	now := eff.Add(10 * time.Hour)
	base := func(mult string, equity float64, acts ...Action) Input {
		in := rin(now, mult, equity, acts...)
		in.PrevTime, in.PrevBlock = eff.Add(-time.Hour), 50
		return in
	}

	// Keeper down across both: x0.25 against two executions.
	v := Gate(cfg, cal, base("250000000000000000", 1200, a1, a2))
	require.Equal(t, CodeUnexplainedChange, v.Code, v.Detail)
	require.Contains(t, v.Detail, "2 registry executions")
	require.Equal(t, decide.Page, decide.ClassOf(v.Code))

	// Keeper ran between: the first step is explained and accepted...
	v = Gate(cfg, cal, base("500000000000000000", 600, a1))
	require.True(t, v.Pass, v.Detail)
	// ...the second x0.5 matches its own action, but the calendar entry
	// already explained the first.
	in := base("250000000000000000", 1200, a1, a2)
	in.Prev, in.PrevBlock = u("500000000000000000"), 150
	in.Consumed[a1.ID] = now
	in.CalendarUsed[v.CalendarKey] = a1.ID
	in.LastPrice = p18(300)
	v = Gate(cfg, cal, in)
	require.Equal(t, CodeUnexplainedChange, v.Code, v.Detail)
	require.Contains(t, v.Detail, "already explained")
}

func TestRealityBootstrapAndNetZero(t *testing.T) {
	cfg := testConfig(t)
	now := soxxEx.Add(time.Hour)
	a := executed(act(1, 10000, 30000, soxxEf), 100, soxxEx)

	// Bootstrap, no recent action: accepted, alerted.
	in := rin(now, "1000000000000000000", 300)
	in.Prev = nil
	v := Gate(cfg, splitCal, in)
	require.True(t, v.Pass)
	require.Contains(t, v.Alerts, AlertBootstrap)

	// Bootstrap right after an execution, equity still pre-split: held.
	in = rin(now, "3000000000000000000", 300, a)
	in.Prev = nil
	v = Gate(cfg, splitCal, in)
	require.Equal(t, CodeSplitRegimePending, v.Code)
	in.Equity = p18(100)
	v = Gate(cfg, splitCal, in)
	require.True(t, v.Pass, v.Detail)
	require.Equal(t, []common.Hash{a.ID}, v.Consume)

	// rCRWD-style: split then reversal while the keeper was down; the
	// multiplier is back to the last accepted value.
	rev := executed(act(2, 30000, 10000, soxxEf), 110, soxxEx.Add(time.Minute))
	v = Gate(cfg, splitCal, rin(now, "1000000000000000000", 300, a, rev))
	require.True(t, v.Pass, v.Detail)
	require.Contains(t, v.Alerts, AlertActionsNetZero)
	require.Len(t, v.Consume, 2)

	// State written before LastPushBlock existed: falls back to time.
	in = rin(now, "3000000000000000000", 100, a)
	in.PrevBlock = 0
	require.True(t, Gate(cfg, splitCal, in).Pass)
	in.PrevTime = soxxEx.Add(time.Minute)
	require.Equal(t, CodeUnexplainedChange, Gate(cfg, splitCal, in).Code)
}

func TestRealityDividendWarnings(t *testing.T) {
	now := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	cal := calendar{
		{Ticker: "AAPL", Type: state.Dividend, ExDate: now.Add(12 * time.Hour), Amount: 0.26},
		{Ticker: "BIG", Type: state.Dividend, ExDate: now.Add(12 * time.Hour), Amount: 30},
		{Ticker: "RAT", Type: state.Dividend, ExDate: now.Add(-12 * time.Hour), Ratio: 1.5},
		{Ticker: "FAR", Type: state.Dividend, ExDate: now.Add(72 * time.Hour), Amount: 90},
		{Ticker: "UNK", Type: state.Dividend, ExDate: now.Add(time.Hour)},
		{Ticker: "SPL", Type: state.Split, ExDate: now.Add(time.Hour), Ratio: 0.1},
	}
	warn := func(tk string) []DividendWarning {
		return DividendWarnings(cal, tk, now, 24*time.Hour, 100, 2000)
	}
	require.Empty(t, warn("AAPL"), "26 bps < 2000")
	require.Len(t, warn("BIG"), 1, "3000 bps > 2000")
	require.Equal(t, cal[1].Key()+"|30", warn("BIG")[0].Key)
	require.Len(t, warn("RAT"), 1, "ratio 1.5: 3333 bps")
	require.Empty(t, warn("FAR"), "outside the lookahead")
	require.Empty(t, warn("UNK"), "amount unknown")
	require.Empty(t, warn("SPL"), "not a dividend")
}

func TestExDateOpen(t *testing.T) {
	require.Equal(t, time.Date(2026, 11, 5, 14, 30, 0, 0, time.UTC), ExDateOpen(exDay).UTC(), "EST")
	require.Equal(t, time.Date(2026, 6, 29, 13, 30, 0, 0, time.UTC), ExDateOpen(time.Date(2026, 6, 29, 0, 0, 0, 0, time.UTC)).UTC(), "EDT")
}

type calendar = []state.CalendarEvent

// testConfig is the shipped profile's Reality configuration.
func testConfig(t *testing.T) Config {
	t.Helper()
	p, err := profile.Load("arbitrum-c")
	require.NoError(t, err)
	return ConfigFrom(p.Reality)
}

// The shipped values are the ones the reference keeper used.
func TestProfileRealityConfig(t *testing.T) {
	require.Equal(t, Config{
		Lookahead: 0, DividendLookahead: 24 * time.Hour, PendingGrace: 4 * time.Hour, RegimeGrace: 2 * time.Hour,
		RatioTolerance: 0.001, CalendarWindow: 4 * 24 * time.Hour, ExecutionWindow: 120 * 24 * time.Hour,
		PruneAfter: 125 * 24 * time.Hour,
	}, testConfig(t))
}
