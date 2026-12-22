package arbfork

import (
	"bytes"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/internal/kmsfake"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
	"github.com/oku-trade/poppie/test/arbfork/fakes"
)

var e18 = uint256.NewInt(1_000_000_000_000_000_000)

func scale(m *uint256.Int, num, den uint64) *uint256.Int {
	v := new(uint256.Int).Mul(m, uint256.NewInt(num))
	return v.Div(v, uint256.NewInt(den))
}

// TestSecondSource drives the D11 gate (K-16..K-19) with the Alpaca source.
func TestSecondSource(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))

	// Agreeing prices push (the first cycle also pages multiplier_bootstrapped).
	res := h.run()
	require.ElementsMatch(t, []string{"rAAPL", "rSPY"}, res.Pushed)

	// A trade older than the regular max_quote_age (5 min) is no data, even
	// 5% off: neither a mismatch nor a pass. The name fails closed (warn)
	// and pages on the second consecutive run; rSPY still pushes.
	for i := range 2 {
		h.refreshFeeds(fakes.StatusRegular)
		h.alpaca.Set("AAPL", h.prices["AAPL"]*1.05, h.now().Add(-6*time.Minute))
		res = h.run()
		require.Equal(t, decide.CodeNoFreshSecondSource, skipCode(res, "rAAPL"))
		require.Contains(t, res.Pushed, "rSPY")
		require.NotContains(t, h.logs.pages(), decide.CodeSecondSourceDisagree)
		if i == 0 {
			require.Empty(t, h.logs.pages())
		} else {
			require.Equal(t, []string{decide.StreakPrefix + decide.CodeNoFreshSecondSource}, h.logs.pages())
		}
	}

	// A fresh trade 5% off blocks that name and pages now.
	h.refreshFeeds(fakes.StatusRegular)
	h.alpaca.Set("AAPL", h.prices["AAPL"]*1.05, h.now())
	res = h.run()
	require.Equal(t, decide.CodeSecondSourceDisagree, skipCode(res, "rAAPL"))
	require.Contains(t, res.Pushed, "rSPY")
	require.Contains(t, h.logs.pages(), decide.CodeSecondSourceDisagree)

	// Vendor outage: every name fails closed, second_sources_unavailable
	// pages, and the run is not a failure (latch streak 0).
	h.refreshFeeds(fakes.StatusRegular)
	h.alpaca.Fail(500)
	res = h.run()
	require.Empty(t, res.Pushed)
	require.Equal(t, decide.CodeNoFreshSecondSource, skipCode(res, "rAAPL"))
	require.Equal(t, decide.CodeNoFreshSecondSource, skipCode(res, "rSPY"))
	require.Contains(t, h.logs.pages(), decide.CodeSourcesDown)
	require.Zero(t, h.k.State().Halt.FailureStreak)

	// Overnight: no configured second source covers it, so the session is
	// not priced. A planned skip: the name goes stale quietly, and repeated
	// runs never page (even though the fake happens to quote overnight).
	h.alpaca.Fail(0)
	for i := range 3 {
		h.refreshFeeds(fakes.StatusOvernight)
		res = h.run()
		require.Empty(t, res.Pushed)
		require.Equal(t, decide.CodeNoSecondSourceConfig, skipCode(res, "rAAPL"))
		require.Empty(t, h.logs.pages(), "overnight run %d", i+1)
	}

	// Recovered: pushes again.
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.ElementsMatch(t, []string{"rAAPL", "rSPY"}, res.Pushed)
}

// TestNoSecondSourceFailsClosed (K-15, K-18): the gate on without Alpaca
// credentials never falls back to off. Every cycle prices nothing and fails
// with no_second_sources (page); the third trips the halt latch.
func TestNoSecondSourceFailsClosed(t *testing.T) {
	h := newHarnessWith(t, pickReality("rAAPL"), harnessOpts{noSource: true})
	for i := range 3 {
		h.refreshFeeds(fakes.StatusRegular)
		res := h.run()
		require.Empty(t, res.Pushed)
		require.Contains(t, h.logs.pages(), decide.CodeNoSecondSources, "run %d", i+1)
		require.Equal(t, i+1, h.k.State().Halt.FailureStreak)
	}
	require.True(t, h.k.State().Halt.Tripped)
}

func TestSequencerGate(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL"))
	h.setSequencer(1, h.now().Add(-time.Minute))
	res := h.run()
	require.Equal(t, decide.CodeSequencerGate, skipCode(res, "rAAPL"))
	require.Empty(t, res.Pushed)
	h.setSequencer(0, h.now().Add(-5*time.Minute))
	res = h.run()
	require.Equal(t, decide.CodeSequencerGrace, skipCode(res, "rAAPL"), "inside grace")
	h.setSequencer(0, h.now().Add(-25*time.Minute))
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Contains(t, res.Pushed, "rAAPL")
}

// A Data Streams "closed" session (weekend, holiday, an early close's afternoon)
// prices nothing and is no failure: every name is a planned market_closed skip
// (so the cycle is not a priced session), no alert, no halt streak, and /healthz
// stays up through many cadences without a push.
func TestMarketClosedIsQuiet(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	h.refreshFeeds(fakes.StatusClosed)
	res := h.run()
	require.Empty(t, res.Pushed)
	require.Empty(t, res.Txs)
	require.Equal(t, decide.CodeMarketClosed, skipCode(res, "rAAPL"))
	require.Empty(t, h.logs.pages())

	healthy := func() bool {
		rec := httptest.NewRecorder()
		h.k.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		return rec.Code == http.StatusOK
	}
	for range 4 {
		for _, s := range res.Skipped {
			require.Equal(t, decide.CodeMarketClosed, s.Code)
			require.Equal(t, decide.Info, decide.ClassOf(s.Code))
		}
		require.Len(t, res.Skipped, 2)
		require.Empty(t, res.Errors, "no alert, so no failure code")
		require.Zero(t, h.k.State().Halt.FailureStreak)
		require.True(t, healthy())
		h.warp(h.p.Cadence.Duration)
		h.refreshFeeds(fakes.StatusClosed)
		res = h.run()
	}
	require.Empty(t, res.Pushed)
}

// TestFrozenMidSkipped (POP-108): every rAAPL report is fresh, but its mid
// has not changed for an hour (lastSeenTimestampNs). The keeper must not
// push that price; rSPY, priced normally, still pushes. Once the mid
// moves again, rAAPL pushes.
func TestFrozenMidSkipped(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	h.refreshFeeds(fakes.StatusRegular)
	for _, a := range h.assets {
		if a.Label != "rAAPL" {
			continue
		}
		for _, id := range a.Feeds.All() {
			h.ds.SetOpts(id, fakes.ReportOpts{LastSeen: h.now().Add(-time.Hour)})
		}
	}
	res := h.run()
	require.NotContains(t, res.Pushed, "rAAPL")
	require.Contains(t, res.Pushed, "rSPY")
	// mid_stale, or regular_open_pending if this runs in the 10 min after
	// 09:30 ET (the frozen mid then predates the open).
	require.Contains(t, []string{decide.CodeMidStale, decide.CodeRegularOpenPending}, skipCode(res, "rAAPL"))

	h.refreshFeeds(fakes.StatusRegular) // mid updated now
	res = h.run()
	require.Contains(t, res.Pushed, "rAAPL")
}

// TestWideSpreadAndZeroMid (POP-108): a wide bid/ask spread is skipped
// (warn); a zero mid is skipped before any gate and pages, not reported as a
// second-source disagreement.
func TestWideSpreadAndZeroMid(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	h.refreshFeeds(fakes.StatusRegular)
	for _, a := range h.assets {
		for _, id := range a.Feeds.All() {
			switch a.Label {
			case "rAAPL": // 4% spread in regular hours (limit 1%)
				p := h.prices[a.Ticker]
				h.ds.SetOpts(id, fakes.ReportOpts{Bid: fakes.Price18(p * 0.98), Ask: fakes.Price18(p * 1.02)})
				if id == a.Feeds.Alt {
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
	require.Equal(t, decide.CodeWideSpread, skipCode(res, "rAAPL"))
	require.Equal(t, decide.CodeZeroMid, skipCode(res, "rSPY"))
	require.Contains(t, h.logs.pages(), decide.CodeZeroMid)
	require.NotContains(t, h.logs.pages(), decide.CodeSecondSourceDisagree)
}

// TestKMSOutage: a sustained KMS outage fails every signature within the
// signer's time bound; each cycle priced names and landed nothing, and three
// such cycles trip the latch.
func TestKMSOutage(t *testing.T) {
	h := newHarnessWith(t, pickReality("rAAPL"), harnessOpts{kms: true})
	h.run()
	h.kms.SetFaults(kmsfake.Faults{FailRate: 1, FailCode: codes.Unavailable})
	for i := range 3 {
		h.refreshFeeds(fakes.StatusRegular)
		start := time.Now()
		res := h.run()
		require.Empty(t, res.Pushed)
		require.Equal(t, decide.CodeChunkFailed, skipCode(res, "rAAPL"))
		require.Contains(t, res.Skipped[0].Reason, "sign")
		t.Logf("run %d failed after %s: %s", i+1, time.Since(start).Round(time.Millisecond), res.Skipped[0].Reason)
	}
	st := h.k.State()
	require.True(t, st.Halt.Tripped, "3 failed runs trip the halt latch")
	require.Contains(t, h.logs.pages(), decide.CodeHaltTripped)
	h.kms.SetFaults(kmsfake.Faults{})
	// Halted: no push even with KMS back.
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Empty(t, res.Pushed)
	require.Contains(t, h.logs.pages(), decide.CodeHalted)
}

func TestChunking(t *testing.T) {
	h := newHarnessWith(t, pickReality("rAAPL", "rSPY", "rNVDA", "rTSLA", "rQQQ", "rMSFT", "rGOOGL"),
		harnessOpts{profile: func(p *profile.Profile) { p.Sender.MaxBatch = 3 }})
	res := h.run()
	require.Len(t, res.Pushed, 7)
	require.Len(t, res.Txs, 3)
}

// TestBatchRevertDropsAndPages: the on-chain guards reject a name the
// off-chain check passed (here the admin tightens its breaker just before
// the push). The keeper drops it, re-estimates without it, and pages.
func TestBatchRevertDropsAndPages(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	a := pickReality("rAAPL")[0]
	h.run()
	h.prices["AAPL"] *= 1.01
	h.refreshFeeds(fakes.StatusRegular)
	fired := false
	h.proxy.onEstimate(func(data []byte) error {
		if isPush(data) && !fired {
			fired = true
			h.setThresholds(a.Address, 1, 3000) // 0.01% breaker
		}
		return nil
	})
	res := h.run()
	require.Equal(t, decide.CodeBatchRevert, skipCode(res, "rAAPL"))
	require.Equal(t, []string{"rSPY"}, res.Pushed, "retried once without the culprit")
	require.Contains(t, h.logs.pages(), decide.CodeBatchRevert)

	// Next run the off-chain check catches it; the streak continues and pages.
	h.proxy.onEstimate(nil)
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Equal(t, decide.CodeGuardSkip, skipCode(res, "rAAPL"))
	require.Contains(t, h.logs.pages(), decide.StreakPrefix+decide.CodeGuardSkip)
}

// TestFailedChunkSkipsOnlyItsNames: one chunk's RPC failure skips its
// names; other chunks land, so the run succeeds and the latch is untouched.
func TestFailedChunkSkipsOnlyItsNames(t *testing.T) {
	h := newHarnessWith(t, pickReality("rAAPL", "rSPY", "rNVDA"), harnessOpts{profile: func(p *profile.Profile) { p.Sender.MaxBatch = 1 }})
	h.run()
	h.refreshFeeds(fakes.StatusRegular)
	a := pickReality("rAAPL")[0]
	h.proxy.onEstimate(func(data []byte) error {
		if isPush(data) && bytes.Contains(data, a.Address.Bytes()) {
			return errors.New("connection reset by peer")
		}
		return nil
	})
	res := h.run()
	require.Equal(t, decide.CodeChunkFailed, skipCode(res, "rAAPL"))
	require.ElementsMatch(t, []string{"rSPY", "rNVDA"}, res.Pushed)
	st := h.k.State()
	require.False(t, st.Halt.Tripped)
	require.Zero(t, st.Halt.FailureStreak)
}

// TestSequencerRoundNotStarted: startedAt = 0 is an invalid round.
func TestSequencerRoundNotStarted(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL"))
	h.setSequencer(0, time.Unix(0, 0))
	res := h.run()
	require.Equal(t, decide.CodeSequencerGate, skipCode(res, "rAAPL"))
	require.Empty(t, res.Pushed)
	require.Contains(t, h.logs.pages(), decide.CodeSequencerGate)
}

// TestOraclePauseHoldsUntilCleared: once an asset is paused on the oracle,
// the keeper holds it. An admin re-seed within the breaker must not be
// followed by an automatic unpause; only a human release resumes it.
func TestOraclePauseHoldsUntilCleared(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	h.refreshFeeds(fakes.StatusRegular)
	require.Contains(t, h.run().Pushed, "rAAPL")
	a := pickReality("rAAPL")[0]
	price := h.lastPrice(a)
	h.adminPause(a.Address)

	h.warp(time.Minute)
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Equal(t, decide.CodeOperatorHold, skipCode(res, "rAAPL"))
	require.Contains(t, res.Pushed, "rSPY")
	require.Contains(t, h.logs.pages(), decide.CodeOperatorHoldSet)

	// A re-seed (possibly by a compromised admin) does not resume pricing.
	h.adminSetPrice(a.Address, price)
	h.warp(time.Minute)
	h.refreshFeeds(fakes.StatusRegular)
	require.Equal(t, decide.CodeOperatorHold, skipCode(h.run(), "rAAPL"))

	h.operator(state.OpRelease, map[string]string{"label": "rAAPL"})
	h.warp(time.Minute)
	h.refreshFeeds(fakes.StatusRegular)
	require.Contains(t, h.run().Pushed, "rAAPL")
	paused, _ := h.assetConfig(a.Address)
	require.False(t, paused, "the push after release unpaused the asset")
}
