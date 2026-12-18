package reality

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/corpactions"
	"github.com/oku-trade/poppie/pkg/gates"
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

func rstate(mult string) State {
	return State{UIMultiplier: u(mult), RebaseIndex: u("1000000000000000000"), ScaledUI: true, Registry: rReg}
}

// base: last push at 03:00 UTC (block 50) with multiplier 1 and price 300.
func rin(now time.Time, mult string, equity float64, actions ...Action) RealityInput {
	return RealityInput{
		Symbol: "rSOXX", Ticker: "SOXX", Now: now, OnChain: rstate(mult), Registry: rReg,
		Prev: u("1000000000000000000"), PrevTime: time.Date(2026, 11, 5, 3, 0, 0, 0, time.UTC), PrevBlock: 50,
		Equity: p18(equity), LastPrice: p18(300), Actions: actions,
		Consumed: map[common.Hash]time.Time{}, CalendarUsed: map[string]common.Hash{},
	}
}

var splitCal = corpactions.Static{{Ticker: "SOXX", Type: corpactions.Split, ExDate: exDay, Ratio: 3}}

func TestRealityTokenChecks(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultRealityConfig()
	now := soxxEx.Add(time.Hour)
	cases := []struct {
		name          string
		mod           func(*RealityInput)
		code          string
		planned, page bool
	}{
		{"ok", func(*RealityInput) {}, gates.CodeOK, false, false},
		{"not erc-8056", func(in *RealityInput) { in.OnChain.ScaledUI = false }, CodeNotScaledUI, false, true},
		{"rebase index set", func(in *RealityInput) { in.OnChain.RebaseIndex = u("500000000000000000") }, CodeRebaseIndexSet, false, true},
		{"registry replaced", func(in *RealityInput) { in.OnChain.Registry = common.HexToAddress("0xd0d0") }, CodeRegistryReplaced, false, true},
		{"paused", func(in *RealityInput) { in.OnChain.Paused = true }, gates.CodeIssuerPaused, false, false},
	}
	for _, c := range cases {
		in := rin(now, "1000000000000000000", 300)
		c.mod(&in)
		v := Gate(ctx, cfg, splitCal, in)
		require.Equal(t, c.code, v.Code, c.name+": "+v.Detail)
		require.Equal(t, c.code == gates.CodeOK, v.Pass, c.name)
		require.Equal(t, c.planned, v.Planned, c.name)
		require.Equal(t, c.page, v.Page, c.name)
	}
}

func TestRealitySplitPending(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultRealityConfig()
	a := act(1, 10000, 30000, soxxEf)
	one := "1000000000000000000"

	// Before the effective time, the multiplier and the equity are on the
	// same side of the split: pushed (created 3 days ahead, or 10 h before).
	for _, now := range []time.Time{soxxEf.Add(-72 * time.Hour), soxxEf.Add(-10 * time.Hour)} {
		v := Gate(ctx, cfg, splitCal, rin(now, one, 300, a))
		require.True(t, v.Pass, v.Detail)
	}

	// From the effective time, while not yet executed: held, planned, no
	// page.
	var v RealityVerdict
	for _, now := range []time.Time{soxxEf, soxxEf.Add(90 * time.Minute)} {
		v = Gate(ctx, cfg, splitCal, rin(now, one, 300, a))
		require.Equal(t, gates.CodeSplitPending, v.Code, v.Detail)
		require.True(t, v.Planned)
		require.False(t, v.Page)
	}

	// Cancelled: not held.
	c := a
	c.CancelledBlock = 20
	v = Gate(ctx, cfg, splitCal, rin(soxxEf.Add(-time.Hour), one, 300, c))
	require.True(t, v.Pass, v.Detail)

	// A longer look-ahead holds earlier.
	long := cfg
	long.Lookahead = 24 * time.Hour
	v = Gate(ctx, long, splitCal, rin(soxxEf.Add(-10*time.Hour), one, 300, a))
	require.Equal(t, gates.CodeSplitPending, v.Code, v.Detail)

	// Bootstrap (no keeper state) during the window: still held.
	in := rin(soxxEf.Add(time.Minute), one, 300, a)
	in.Prev = nil
	v = Gate(ctx, cfg, splitCal, in)
	require.Equal(t, gates.CodeSplitPending, v.Code)
}

func TestRealityUnexecutedPastEffective(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultRealityConfig()
	a := act(1, 10000, 30000, soxxEf)
	one := "1000000000000000000"
	late := soxxEf.Add(cfg.PendingGrace + time.Hour)

	// Equity still pre-split: pushed, with the action reported for a
	// one-shot page (RE-4: rMTUM, rQUAL).
	v := Gate(ctx, cfg, splitCal, rin(late, one, 300, a))
	require.True(t, v.Pass, v.Detail)
	require.Len(t, v.Unexecuted, 1)

	// The ex-date open: equity is split-adjusted (100) but the multiplier
	// is still 1: equity x 1 ~ last / 3. Held and paged.
	v = Gate(ctx, cfg, splitCal, rin(late, one, 100, a))
	require.Equal(t, CodeSplitNotExecuted, v.Code, v.Detail)
	require.True(t, v.Page)
	require.False(t, v.Planned)
}

func TestRealityExplainedSplit(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultRealityConfig()
	a := executed(act(1, 10000, 30000, soxxEf), 100, soxxEx)
	three := "3000000000000000000"

	// 09:05 UTC (pre-market): equity still pre-split (300 x 3 = 900 vs last
	// 300): held, planned, no page before the ex-date open + grace.
	now := soxxEx.Add(35 * time.Minute)
	v := Gate(ctx, cfg, splitCal, rin(now, three, 300, a))
	require.Equal(t, CodeSplitRegimePending, v.Code, v.Detail)
	require.True(t, v.Planned)
	require.False(t, v.Page)

	// Still pre-split after the open (14:30 UTC, EST) + 2 h: pages.
	v = Gate(ctx, cfg, splitCal, rin(time.Date(2026, 11, 5, 16, 45, 0, 0, time.UTC), three, 300, a))
	require.Equal(t, CodeSplitRegimePending, v.Code)
	require.True(t, v.Page)

	// Post-split equity: 100 x 3 = 300, a 0% move. Accepted.
	v = Gate(ctx, cfg, splitCal, rin(now, three, 100, a))
	require.True(t, v.Pass, v.Detail)
	require.Equal(t, three, v.Multiplier.Dec())
	require.Equal(t, []common.Hash{a.ID}, v.Consume)
	require.Equal(t, "SOXX|split|2026-11-05|3", v.CalendarKey)
	require.Contains(t, v.Explained, "registry")

	// Without a last price the regime cannot be checked: the breaker
	// preflight decides.
	in := rin(now, three, 300, a)
	in.LastPrice = nil
	require.True(t, Gate(ctx, cfg, splitCal, in).Pass)
}

func TestRealityReverseSplit(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultRealityConfig()
	a := executed(act(1, 100000, 10000, soxxEf), 100, soxxEx)
	cal := corpactions.Static{{Ticker: "SOXX", Type: corpactions.ReverseSplit, ExDate: exDay, Ratio: 0.1}}
	in := rin(soxxEx.Add(time.Hour), "100000000000000000", 3000, a)
	v := Gate(ctx, cfg, cal, in)
	require.True(t, v.Pass, v.Detail)
	in.Equity = p18(300) // pre-reverse-split equity: 300 x 0.1 = 30 vs last 300
	v = Gate(ctx, cfg, cal, in)
	require.Equal(t, CodeSplitRegimePending, v.Code, v.Detail)
}

func TestRealityUnexplained(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultRealityConfig()
	now := soxxEx.Add(time.Hour)
	three := "3000000000000000000"
	a := executed(act(1, 10000, 30000, soxxEf), 100, soxxEx)

	check := func(name string, cal corpactions.Calendar, in RealityInput, code string, contains string) {
		t.Helper()
		v := Gate(ctx, cfg, cal, in)
		require.Equal(t, code, v.Code, name+": "+v.Detail)
		require.Contains(t, v.Detail, contains, name)
		if code == gates.CodeUnexplainedChange {
			require.True(t, v.Page, name)
			require.False(t, v.Planned, name)
		}
	}
	// A step with no executed registry action.
	check("no action", splitCal, rin(now, three, 100), gates.CodeUnexplainedChange, "no executed registry action")
	// Executed before the last accepted push (already reflected).
	old := executed(act(1, 10000, 30000, soxxEf), 40, soxxEx)
	check("action before last push", splitCal, rin(now, three, 100, old), gates.CodeUnexplainedChange, "no executed registry action")
	// Already consumed by an accepted push.
	in := rin(now, three, 100, a)
	in.Consumed[a.ID] = now
	check("consumed", splitCal, in, gates.CodeUnexplainedChange, "no executed registry action")
	// Ratio differs from the registry.
	check("ratio", splitCal, rin(now, "2000000000000000000", 150, a), gates.CodeUnexplainedChange, "does not match registry")
	// No calendar entry.
	check("no calendar", corpactions.Static{}, rin(now, three, 100, a), gates.CodeUnexplainedChange, "no corporate-action calendar entry")
	// A dividend never explains a Reality multiplier change.
	div := corpactions.Static{{Ticker: "SOXX", Type: corpactions.Dividend, ExDate: exDay, Ratio: 3}}
	check("dividend", div, rin(now, three, 100, a), gates.CodeUnexplainedChange, "none matches")
	// Calendar ratio differs.
	check("calendar ratio", corpactions.Static{{Ticker: "SOXX", Type: corpactions.Split, ExDate: exDay, Ratio: 2}}, rin(now, three, 100, a), gates.CodeUnexplainedChange, "none matches")
	// Calendar entry outside the window around the effective time.
	check("calendar window", corpactions.Static{{Ticker: "SOXX", Type: corpactions.Split, ExDate: exDay.Add(-10 * 24 * time.Hour), Ratio: 3}}, rin(now, three, 100, a), gates.CodeUnexplainedChange, "0 calendar events")
	// Calendar unavailable: held, not paged at once.
	v := Gate(ctx, cfg, errCal{}, rin(now, three, 100, a))
	require.Equal(t, gates.CodeCalendarUnavailable, v.Code)
	require.False(t, v.Page)
}

// rHON (RE-4): the 2->1 reverse split executed twice on 2026-06-29 under
// two action IDs.
func TestRealityDoubleExecution(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultRealityConfig()
	eff := time.Date(2026, 6, 29, 4, 0, 0, 0, time.UTC)
	cal := corpactions.Static{{Ticker: "SOXX", Type: corpactions.ReverseSplit, ExDate: time.Date(2026, 6, 29, 0, 0, 0, 0, time.UTC), Ratio: 0.5}}
	a1 := executed(act(1, 20000, 10000, eff), 100, eff.Add(41*time.Second))
	a2 := executed(act(2, 20000, 10000, eff), 200, eff.Add(6*time.Hour+49*time.Minute))
	now := eff.Add(10 * time.Hour)
	base := func(mult string, equity float64, acts ...Action) RealityInput {
		in := rin(now, mult, equity, acts...)
		in.PrevTime, in.PrevBlock = eff.Add(-time.Hour), 50
		return in
	}

	// Keeper down across both: x0.25 against two executions.
	v := Gate(ctx, cfg, cal, base("250000000000000000", 1200, a1, a2))
	require.Equal(t, gates.CodeUnexplainedChange, v.Code, v.Detail)
	require.Contains(t, v.Detail, "2 registry executions")
	require.True(t, v.Page)

	// Keeper ran between: the first step is explained and accepted...
	v = Gate(ctx, cfg, cal, base("500000000000000000", 600, a1))
	require.True(t, v.Pass, v.Detail)
	// ...the second x0.5 matches its own action, but the calendar entry
	// already explained the first.
	in := base("250000000000000000", 1200, a1, a2)
	in.Prev, in.PrevBlock = u("500000000000000000"), 150
	in.Consumed[a1.ID] = now
	in.CalendarUsed[v.CalendarKey] = a1.ID
	in.LastPrice = p18(300)
	v = Gate(ctx, cfg, cal, in)
	require.Equal(t, gates.CodeUnexplainedChange, v.Code, v.Detail)
	require.Contains(t, v.Detail, "already explained")
}

func TestRealityBootstrapAndNetZero(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultRealityConfig()
	now := soxxEx.Add(time.Hour)
	a := executed(act(1, 10000, 30000, soxxEf), 100, soxxEx)

	// Bootstrap, no recent action: accepted, alerted.
	in := rin(now, "1000000000000000000", 300)
	in.Prev = nil
	v := Gate(ctx, cfg, splitCal, in)
	require.True(t, v.Pass)
	require.Contains(t, v.Alerts, gates.AlertBootstrap)

	// Bootstrap right after an execution, equity still pre-split: held.
	in = rin(now, "3000000000000000000", 300, a)
	in.Prev = nil
	v = Gate(ctx, cfg, splitCal, in)
	require.Equal(t, CodeSplitRegimePending, v.Code)
	in.Equity = p18(100)
	v = Gate(ctx, cfg, splitCal, in)
	require.True(t, v.Pass, v.Detail)
	require.Equal(t, []common.Hash{a.ID}, v.Consume)

	// rCRWD-style: split then reversal while the keeper was down; the
	// multiplier is back to the last accepted value.
	rev := executed(act(2, 30000, 10000, soxxEf), 110, soxxEx.Add(time.Minute))
	v = Gate(ctx, cfg, splitCal, rin(now, "1000000000000000000", 300, a, rev))
	require.True(t, v.Pass, v.Detail)
	require.Contains(t, v.Alerts, AlertActionsNetZero)
	require.Len(t, v.Consume, 2)

	// State written before LastPushBlock existed: falls back to time.
	in = rin(now, "3000000000000000000", 100, a)
	in.PrevBlock = 0
	require.True(t, Gate(ctx, cfg, splitCal, in).Pass)
	in.PrevTime = soxxEx.Add(time.Minute)
	require.Equal(t, gates.CodeUnexplainedChange, Gate(ctx, cfg, splitCal, in).Code)
}

func TestRealityDividendWarnings(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)
	cal := corpactions.Static{
		{Ticker: "AAPL", Type: corpactions.Dividend, ExDate: now.Add(12 * time.Hour), Amount: 0.26},
		{Ticker: "BIG", Type: corpactions.Dividend, ExDate: now.Add(12 * time.Hour), Amount: 30},
		{Ticker: "RAT", Type: corpactions.Dividend, ExDate: now.Add(-12 * time.Hour), Ratio: 1.5},
		{Ticker: "FAR", Type: corpactions.Dividend, ExDate: now.Add(72 * time.Hour), Amount: 90},
		{Ticker: "UNK", Type: corpactions.Dividend, ExDate: now.Add(time.Hour)},
		{Ticker: "SPL", Type: corpactions.Split, ExDate: now.Add(time.Hour), Ratio: 0.1},
	}
	warn := func(tk string) []string {
		w, err := RealityDividendWarnings(ctx, cal, tk, now, 24*time.Hour, 100, 2000)
		require.NoError(t, err)
		return w
	}
	require.Empty(t, warn("AAPL"), "26 bps < 2000")
	require.Len(t, warn("BIG"), 1, "3000 bps > 2000")
	require.Len(t, warn("RAT"), 1, "ratio 1.5: 3333 bps")
	require.Empty(t, warn("FAR"), "outside the lookahead")
	require.Empty(t, warn("UNK"), "amount unknown")
	require.Empty(t, warn("SPL"), "not a dividend")
	_, err := RealityDividendWarnings(ctx, errCal{}, "X", now, time.Hour, 100, 1)
	require.Error(t, err)
}

func TestExDateOpen(t *testing.T) {
	require.Equal(t, time.Date(2026, 11, 5, 14, 30, 0, 0, time.UTC), ExDateOpen(exDay).UTC(), "EST")
	require.Equal(t, time.Date(2026, 6, 29, 13, 30, 0, 0, time.UTC), ExDateOpen(time.Date(2026, 6, 29, 0, 0, 0, 0, time.UTC)).UTC(), "EDT")
}

type errCal struct{}

func (errCal) Events(context.Context, string, time.Time, time.Time) ([]corpactions.Event, error) {
	return nil, errors.New("calendar down")
}
