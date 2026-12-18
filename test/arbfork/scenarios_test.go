package arbfork

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	ghostabi "github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/oku-trade/poppie/pkg/gates"
	"github.com/oku-trade/poppie/pkg/kmsemu"
	"github.com/oku-trade/poppie/test/fakes"
)

var e18 = uint256.NewInt(1_000_000_000_000_000_000)

func scale(m *uint256.Int, num, den uint64) *uint256.Int {
	v := new(uint256.Int).Mul(m, uint256.NewInt(num))
	return v.Div(v, uint256.NewInt(den))
}

func TestSecondSources(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	h.run()

	// One source disagrees by 5%: blocked and paged.
	h.refreshFeeds(fakes.StatusRegular)
	h.poly.Set("AAPL", h.prices["AAPL"]*1.05, h.now())
	res := h.run()
	require.Equal(t, gates.CodeSecondSourceDisagree, h.skipCode(res, "rAAPL"))
	require.Contains(t, h.logs.errors(), gates.CodeSecondSourceDisagree)

	// One source stale, other agrees: pushed.
	h.refreshFeeds(fakes.StatusRegular)
	h.poly.Set("AAPL", h.prices["AAPL"], h.now().Add(-time.Hour))
	res = h.run()
	require.Contains(t, res.Pushed, "rAAPL")

	// Both sources down: fail closed; every-source-down pages; run OK.
	h.refreshFeeds(fakes.StatusRegular)
	h.av.Fail(500)
	h.poly.Fail(500)
	res = h.run()
	require.Empty(t, res.Pushed)
	require.Equal(t, gates.CodeNoFreshSecondSource, h.skipCode(res, "rAAPL"))
	require.Contains(t, h.logs.errors(), "second_sources_unavailable")
	st, err := h.haltMgr.Status(context.Background())
	require.NoError(t, err)
	require.Nil(t, st.Halt)

	// Overnight: no configured second source covers it, so the session is
	// not priced. A planned skip: the name goes stale quietly, and repeated
	// runs never page (even though the fakes happen to quote overnight).
	h.av.Fail(0)
	h.poly.Fail(0)
	for i := 0; i < 3; i++ {
		h.refreshFeeds(fakes.StatusOvernight)
		res = h.run()
		require.Empty(t, res.Pushed)
		require.Equal(t, gates.CodeNoSecondSourceConfig, h.skipCode(res, "rAAPL"))
		require.Empty(t, h.logs.errors(), "overnight run %d", i+1)
	}
}

func TestSequencerGate(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL"))
	h.setSequencer(1, h.now().Add(-time.Minute))
	res := h.run()
	require.True(t, res.Halted)
	require.Empty(t, res.Pushed)
	h.setSequencer(0, h.now().Add(-5*time.Minute))
	res = h.run()
	require.True(t, res.Halted, "inside grace")
	h.setSequencer(0, h.now().Add(-25*time.Minute))
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Contains(t, res.Pushed, "rAAPL")
}

func TestMarketClosedIsQuiet(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	h.refreshFeeds(fakes.StatusClosed)
	res := h.run()
	require.Empty(t, res.Pushed)
	require.Equal(t, "market_closed", h.skipCode(res, "rAAPL"))
	require.Empty(t, h.logs.errors())
}

// TestFrozenMidSkipped (POP-108): every rAAPL report is fresh, but its mid
// has not changed for an hour (lastSeenTimestampNs). The keeper must not
// push that price; rSPY, priced normally, still pushes. Once the mid
// moves again, rAAPL pushes.
func TestFrozenMidSkipped(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	h.refreshFeeds(fakes.StatusRegular)
	frozen := func() {
		for _, a := range h.assets {
			if a.Label != "rAAPL" {
				continue
			}
			for _, id := range a.ChainlinkFeeds.AllFeedIDs() {
				h.ds.SetOpts(id, fakes.ReportOpts{LastSeen: h.now().Add(-time.Hour)})
			}
		}
	}
	frozen()
	res := h.run()
	require.NotContains(t, res.Pushed, "rAAPL")
	require.Contains(t, res.Pushed, "rSPY")
	// mid_stale, or regular_open_pending if this runs in the 10 min after
	// 09:30 ET (the frozen mid then predates the open).
	require.Contains(t, []string{"mid_stale", "regular_open_pending"}, h.skipCode(res, "rAAPL"))

	h.refreshFeeds(fakes.StatusRegular) // mid updated now
	res = h.run()
	require.Contains(t, res.Pushed, "rAAPL")
}

// TestWideSpreadAndZeroMid (POP-108): a wide bid/ask spread is skipped
// (warn); a zero mid is skipped before any gate and alerts (ERROR), not
// reported as a second-source disagreement.
func TestWideSpreadAndZeroMid(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	h.refreshFeeds(fakes.StatusRegular)
	for _, a := range h.assets {
		for _, id := range a.ChainlinkFeeds.AllFeedIDs() {
			switch a.Label {
			case "rAAPL": // 4% spread in regular hours (limit 1%)
				p := h.prices[a.Ticker]
				h.ds.SetOpts(id, fakes.ReportOpts{Bid: fakes.Price18(p * 0.98), Ask: fakes.Price18(p * 1.02)})
				if id == a.ChainlinkFeeds.Alt {
					// the v8 all-hours feed has no bid/ask and would price
					// instead (correctly): take it away, as if not entitled
					h.ds.Fail(id, 401)
				}
			case "rSPY":
				h.ds.Set(id, big.NewInt(0), h.now(), fakes.StatusRegular)
			}
		}
	}
	res := h.run()
	require.Empty(t, res.Pushed)
	require.Equal(t, "wide_spread", h.skipCode(res, "rAAPL"))
	require.Equal(t, "zero_mid", h.skipCode(res, "rSPY"))
	require.Contains(t, h.logs.errors(), "zero_mid")
	require.NotContains(t, h.logs.errors(), "second_source_disagrees")
}

// TestKMSOutage: a sustained KMS outage makes SignTx block (client-side
// retries) until the run's context ends; three such runs trip the latch.
func TestKMSOutage(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL"))
	h.run()
	h.kms.SetFaults(kmsemu.Faults{FailRate: 1, FailCode: codes.Unavailable})
	for i := 0; i < 3; i++ {
		h.refreshFeeds(fakes.StatusRegular)
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		start := time.Now()
		_, err := h.runner.Run(ctx)
		cancel()
		require.Error(t, err)
		require.Contains(t, err.Error(), "signer")
		t.Logf("run %d failed after %s: %v", i+1, time.Since(start).Round(time.Millisecond), err)
	}
	st, err := h.haltMgr.Status(context.Background())
	require.NoError(t, err)
	require.NotNil(t, st.Halt, "3 failed runs trip the halt latch")
	h.kms.SetFaults(kmsemu.Faults{})
}

func TestChunking(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY", "rNVDA", "rTSLA", "rQQQ", "rMSFT", "rGOOGL"))
	h.runner = rebuildWithBatch(h, 3)
	res := h.run()
	require.Len(t, res.Pushed, 7)
	require.Len(t, res.TxHashes, 3)
}

// TestBatchRevertDropsAndPages: the on-chain guards reject a name the
// off-chain check passed (here the admin tightens its breaker just before
// the push). The keeper drops it, retries once without it, and alerts.
func TestBatchRevertDropsAndPages(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	a := pickReality("rAAPL")[0]
	h.run()
	h.prices["AAPL"] *= 1.01
	h.refreshFeeds(fakes.StatusRegular)
	fired := false
	h.estimate = func(ethereum.CallMsg) error {
		if !fired {
			fired = true
			h.setThresholds(a.Address, 1, 3000) // 0.01% breaker
		}
		return nil
	}
	res := h.run()
	require.Equal(t, "batch_revert", h.skipCode(res, "rAAPL"))
	require.Equal(t, []string{"rSPY"}, res.Pushed, "retried once without the culprit")
	require.Contains(t, h.logs.errors(), "batch_revert")

	// Next run the off-chain check catches it; the streak continues and pages.
	h.estimate = nil
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Equal(t, "guard_skip", h.skipCode(res, "rAAPL"))
	require.Contains(t, h.logs.errors(), "consecutive_skips/guard_skip")
}

// TestFailedChunkSkipsOnlyItsNames: one chunk's RPC failure skips its
// names; other chunks land, so the run succeeds and the latch is untouched.
func TestFailedChunkSkipsOnlyItsNames(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY", "rNVDA"))
	h.runner = rebuildWithBatch(h, 1)
	h.run()
	h.refreshFeeds(fakes.StatusRegular)
	a := pickReality("rAAPL")[0]
	h.estimate = func(msg ethereum.CallMsg) error {
		if bytes.Contains(msg.Data, a.Address.Bytes()) {
			return errors.New("connection reset by peer")
		}
		return nil
	}
	res := h.run()
	require.Equal(t, "chunk_failed", h.skipCode(res, "rAAPL"))
	require.ElementsMatch(t, []string{"rSPY", "rNVDA"}, res.Pushed)
	st, err := h.haltMgr.Status(context.Background())
	require.NoError(t, err)
	require.Nil(t, st.Halt)
}

// TestSequencerRoundNotStarted: startedAt = 0 is an invalid round.
func TestSequencerRoundNotStarted(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL"))
	h.setSequencer(0, time.Unix(0, 0))
	res := h.run()
	require.True(t, res.Halted)
	require.Empty(t, res.Pushed)
	require.Contains(t, h.logs.errors(), "sequencer_gate")
}

// TestOraclePauseHoldsUntilCleared (D21): once an asset is paused on the
// oracle, the keeper holds it. An admin re-seed within the breaker must not
// be followed by an automatic unpause; only a human clear resumes it.
func TestOraclePauseHoldsUntilCleared(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	h.refreshFeeds(fakes.StatusRegular)
	require.Contains(t, h.run().Pushed, "rAAPL")
	a := pickReality("rAAPL")[0]
	price := h.oraclePrice(a)

	b := new(ghostabi.Builder)
	arr := b.EnterDynamicArray()
	arr.Address(a.Address)
	arr.Exit()
	h.sendAs(common.HexToAddress(anvilAdmin), h.oracle, b.Finish(ghostabi.SIG("pauseAssets", ghostabi.SLICE(ghostabi.ADDRESS)).Fn()))

	h.warp(time.Minute)
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Equal(t, "operator_hold", h.skipCode(res, "rAAPL"))
	require.Contains(t, res.Pushed, "rSPY")
	require.Contains(t, h.logs.errors(), "operator_hold_set")

	// A re-seed (possibly by a compromised admin) does not resume pricing.
	h.adminSetPrice(a.Address, price)
	h.warp(time.Minute)
	h.refreshFeeds(fakes.StatusRegular)
	require.Equal(t, "operator_hold", h.skipCode(h.run(), "rAAPL"))

	st, err := h.state.Load()
	require.NoError(t, err)
	st.Get("rAAPL").Hold.Released = true // keeper-state clear-hold rAAPL
	require.NoError(t, h.state.Save(st))
	h.warp(time.Minute)
	h.refreshFeeds(fakes.StatusRegular)
	require.Contains(t, h.run().Pushed, "rAAPL")
}
