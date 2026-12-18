package xstocks

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/corpactions"
	"github.com/oku-trade/poppie/pkg/gates"
	"github.com/oku-trade/poppie/pkg/keeperstate"
)

var now = time.Date(2026, 11, 10, 15, 0, 0, 0, time.UTC)

func u(s string) *uint256.Int { return uint256.MustFromDecimal(s) }

func state(cur string) State {
	return State{WrapperRate: u(cur), Current: u(cur), Pending: u(cur), FeePerPeriod: new(uint256.Int)}
}

func api(cur float64) *APIMultiplier { return &APIMultiplier{Current: cur} }

func TestMultiplierGate(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultMultiplierConfig()
	cal := corpactions.Static{
		{Ticker: "NFLX", Type: corpactions.Split, ExDate: now.Add(-24 * time.Hour), Ratio: 10},
		{Ticker: "AAPL", Type: corpactions.Dividend, ExDate: now.Add(-48 * time.Hour)},
	}
	base := func(sym, tick, cur string, apiCur float64, prev *uint256.Int) MultiplierInput {
		return MultiplierInput{Symbol: sym, Ticker: tick, BlockTime: now, OnChain: state(cur), API: api(apiCur), Prev: prev, PrevTime: now.Add(-30 * time.Minute)}
	}

	t.Run("unchanged passes", func(t *testing.T) {
		v := Multiplier(ctx, cfg, cal, base("AAPLx", "AAPL", "1003269012539818700", 1.0032690125398187, u("1003269012539818700")))
		require.True(t, v.Pass, v.Detail)
	})
	t.Run("bootstrap passes with alert", func(t *testing.T) {
		v := Multiplier(ctx, cfg, cal, base("AAPLx", "AAPL", "1003269012539818700", 1.0032690125398187, nil))
		require.True(t, v.Pass)
		require.Contains(t, v.Alerts, gates.AlertBootstrap)
	})
	t.Run("api not needed when unchanged", func(t *testing.T) {
		in := base("AAPLx", "AAPL", "1000000000000000000", 1, u("1000000000000000000"))
		in.API = nil
		v := Multiplier(ctx, cfg, cal, in)
		require.True(t, v.Pass, v.Detail)
		require.Equal(t, "1000000000000000000", v.Multiplier.Dec())
	})
	t.Run("api down fails closed when changed", func(t *testing.T) {
		in := base("NFLXx", "NFLX", "10000000000000000000", 10, u("1000000000000000000"))
		in.API, in.APIErr = nil, errors.New("timeout")
		require.Equal(t, CodeIssuerAPIUnavailable, Multiplier(ctx, cfg, cal, in).Code)
	})
	t.Run("api down fails closed on bootstrap", func(t *testing.T) {
		in := base("AAPLx", "AAPL", "1000000000000000000", 1, nil)
		in.API, in.APIErr = nil, errors.New("timeout")
		require.Equal(t, CodeIssuerAPIUnavailable, Multiplier(ctx, cfg, cal, in).Code)
	})
	t.Run("api down fails closed while pending", func(t *testing.T) {
		in := base("AAPLx", "AAPL", "1000000000000000000", 1, u("1000000000000000000"))
		in.OnChain.Pending, in.OnChain.ActivationTime = u("1010000000000000000"), uint64(now.Add(time.Hour).Unix())
		in.API, in.APIErr = nil, errors.New("timeout")
		require.Equal(t, CodeIssuerAPIUnavailable, Multiplier(ctx, cfg, cal, in).Code)
	})
	t.Run("api disagrees", func(t *testing.T) {
		v := Multiplier(ctx, cfg, cal, base("AAPLx", "AAPL", "1003269012539818700", 1.0031, u("1003269012539818700")))
		require.Equal(t, CodeAPIMismatch, v.Code)
	})
	t.Run("split matching calendar passes", func(t *testing.T) {
		v := Multiplier(ctx, cfg, cal, base("NFLXx", "NFLX", "10000000000000000000", 10, u("1000000000000000000")))
		require.True(t, v.Pass, v.Detail)
		require.Contains(t, v.Explained, "split")
	})
	t.Run("HONx-style halving rejected", func(t *testing.T) {
		v := Multiplier(ctx, cfg, cal, base("HONx", "HON", "500000000000000000", 0.5, u("1000000000000000000")))
		require.Equal(t, gates.CodeUnexplainedChange, v.Code)
	})
	t.Run("dividend step within bound passes", func(t *testing.T) {
		v := Multiplier(ctx, cfg, cal, base("AAPLx", "AAPL", "1006000000000000000", 1.006, u("1003269012539818700")))
		require.True(t, v.Pass, v.Detail)
	})
	t.Run("administrative change rejected even with calendar", func(t *testing.T) {
		in := base("AAPLx", "AAPL", "1006000000000000000", 1.006, u("1003269012539818700"))
		in.Seen = []keeperstate.SeenSchedule{{New: "1006000000000000000", Reason: ReasonAdministrative}}
		require.Equal(t, gates.CodeUnexplainedChange, Multiplier(ctx, cfg, cal, in).Code)
	})
	t.Run("pending schedule missing from API", func(t *testing.T) {
		in := base("SPYx", "SPY", "1007474126658766000", 1.007474126658766, u("1007474126658766000"))
		in.OnChain.Pending = u("1010000000000000000")
		in.OnChain.ActivationTime = uint64(now.Add(time.Hour).Unix())
		require.Equal(t, CodeScheduleNotInAPI, Multiplier(ctx, cfg, cal, in).Code)
	})
	t.Run("pending dividend far away passes; imminent skips", func(t *testing.T) {
		in := base("SPYx", "SPY", "1007474126658766000", 1.007474126658766, u("1007474126658766000"))
		in.OnChain.Pending = u("1010000000000000000")
		act := now.Add(time.Hour)
		in.OnChain.ActivationTime = uint64(act.Unix())
		in.API.New, in.API.Activation, in.API.Reason = 1.01, act, ReasonDividend
		require.True(t, Multiplier(ctx, cfg, cal, in).Pass)
		act = now.Add(2 * time.Minute)
		in.OnChain.ActivationTime = uint64(act.Unix())
		in.API.Activation = act
		require.Equal(t, CodeActivationImminent, Multiplier(ctx, cfg, cal, in).Code)
	})
	t.Run("pending split skips", func(t *testing.T) {
		in := base("NFLXx", "NFLX", "1000000000000000000", 1, u("1000000000000000000"))
		act := now.Add(time.Hour)
		in.OnChain.Pending, in.OnChain.ActivationTime = u("10000000000000000000"), uint64(act.Unix())
		in.API.New, in.API.Activation, in.API.Reason = 10, act, ReasonSplit
		require.Equal(t, gates.CodeSplitPending, Multiplier(ctx, cfg, cal, in).Code)
	})
	t.Run("wrapper paused", func(t *testing.T) {
		in := base("AAPLx", "AAPL", "1000000000000000000", 1, u("1000000000000000000"))
		in.OnChain.WrapperPaused = true
		require.Equal(t, gates.CodeIssuerPaused, Multiplier(ctx, cfg, cal, in).Code)
	})
	t.Run("split plus fee periods matches calendar", func(t *testing.T) {
		// 2:1 split and two 0.1% fee periods since the last push.
		in := base("NFLXx", "NFLX", "1996002000000000000", 1.996002, u("1000000000000000000"))
		in.OnChain.FeePerPeriod = u("1000000000000000")
		v := Multiplier(ctx, cfg, corpactions.Static{{Ticker: "NFLX", Type: corpactions.Split, ExDate: now, Ratio: 2}}, in)
		require.True(t, v.Pass, v.Detail)
		require.Contains(t, v.Explained, "2 fee period")
	})
	t.Run("fee accrual decay explained", func(t *testing.T) {
		in := base("AAPLx", "AAPL", "999000000000000000", 0.999, u("1000000000000000000"))
		in.OnChain.FeePerPeriod = u("1000000000000000")
		v := Multiplier(ctx, cfg, cal, in)
		require.True(t, v.Pass, v.Detail)
		require.Contains(t, v.Explained, "fee")
	})
	t.Run("administrative change still rejected after a fee period", func(t *testing.T) {
		// Backed scheduled 1.006 (Administrative); one 0.1% fee period
		// accrued after activation, so the current value is 1.006 x 0.999.
		in := base("AAPLx", "AAPL", "1004994000000000000", 1.004994, u("1003269012539818700"))
		in.OnChain.FeePerPeriod = u("1000000000000000")
		in.Seen = []keeperstate.SeenSchedule{{New: "1006000000000000000", Activation: now.Add(-10 * time.Minute), Reason: ReasonAdministrative}}
		require.Equal(t, gates.CodeUnexplainedChange, Multiplier(ctx, cfg, cal, in).Code)
	})
	t.Run("administrative schedule activated since last push rejected whatever its value", func(t *testing.T) {
		in := base("AAPLx", "AAPL", "1006000000000000000", 1.006, u("1003269012539818700"))
		in.Seen = []keeperstate.SeenSchedule{{New: "1007000000000000000", Activation: now.Add(-10 * time.Minute), Reason: ReasonAdministrative}}
		require.Equal(t, gates.CodeUnexplainedChange, Multiplier(ctx, cfg, cal, in).Code)
	})
	t.Run("wrapper and token disagree", func(t *testing.T) {
		in := base("AAPLx", "AAPL", "1000000000000000000", 1, u("1000000000000000000"))
		in.OnChain.WrapperRate = u("1000000000000000001")
		require.Equal(t, CodeWrapperTokenMismatch, Multiplier(ctx, cfg, cal, in).Code)
	})
}
