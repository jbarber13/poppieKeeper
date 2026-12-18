package arbfork

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	ghostabi "github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/corpactions"
	"github.com/oku-trade/poppie/pkg/gates"
	"github.com/oku-trade/poppie/pkg/issuers/xstocks"
	"github.com/oku-trade/poppie/pkg/kmsemu"
	"github.com/oku-trade/poppie/test/fakes"
)

var e18 = uint256.NewInt(1_000_000_000_000_000_000)

func scale(m *uint256.Int, num, den uint64) *uint256.Int {
	v := new(uint256.Int).Mul(m, uint256.NewInt(num))
	return v.Div(v, uint256.NewInt(den))
}

// syncBacked mirrors the on-chain state into the fake Backed API, as
// Backed's real API would, with the given reason for a pending change.
func (h *harness) syncBacked(a chains.Asset, reason string) {
	cur := h.onchainMultiplier(a)
	nm := h.viewU(a.Token, ghostabi.SIG("newMultiplier").Fn())
	at := h.viewU(a.Token, ghostabi.SIG("newMultiplierActivationTime").Fn())
	m := fakes.BackedMult{Current: f18(cur)}
	if at.Uint64() > uint64(h.now().Unix()) {
		m.New, m.Activation, m.Reason = f18(nm), time.Unix(int64(at.Uint64()), 0), reason
	}
	h.backed.SetMultiplier(a.Symbol, m)
}

func TestSplit(t *testing.T) {
	h := newHarness(t, pick("NFLXx", "AAPLx"))
	nflx := pick("NFLXx")[0]
	h.run() // bootstrap
	before := h.oraclePrice(nflx)

	// Backed schedules a 2:1 split 90 minutes out.
	old := h.onchainMultiplier(nflx)
	act := h.now().Add(90 * time.Minute)
	h.scheduleMultiplier(nflx, scale(old, 2, 1), act)
	h.syncBacked(nflx, "Split")
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Equal(t, gates.CodeSplitPending, h.skipCode(res, "NFLXx"))
	require.Contains(t, res.Pushed, "AAPLx")
	require.Empty(t, h.logs.errors(), "a pending split is planned, not a failure")

	// Ex-date open: the stock price halves before activation. Still
	// skipped, and repeated pending skips still don't page.
	h.warp(60 * time.Minute)
	h.prices["NFLX"] /= 2
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Equal(t, gates.CodeSplitPending, h.skipCode(res, "NFLXx"))
	res = h.run()
	require.Equal(t, gates.CodeSplitPending, h.skipCode(res, "NFLXx"))
	require.Empty(t, h.logs.errors(), "consecutive pending-split skips must not page")

	// After activation, with no calendar entry: rejected and paged.
	h.warp(35 * time.Minute)
	h.syncBacked(nflx, "")
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Equal(t, gates.CodeUnexplainedChange, h.skipCode(res, "NFLXx"))
	require.Contains(t, h.logs.errors(), gates.CodeUnexplainedChange)

	// Calendar gets the split: pushed, and the price is continuous.
	h.setCalendar([]corpactions.Event{{Ticker: "NFLX", Type: corpactions.Split, ExDate: act.Truncate(24 * time.Hour), Ratio: 2}})
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Contains(t, res.Pushed, "NFLXx", "%+v", res.Skipped)
	after := h.oraclePrice(nflx)
	require.Equal(t, before.Dec(), after.Dec(), "split must be a 0%% move")
}

func TestReverseSplitNeedsNoAdmin(t *testing.T) {
	h := newHarness(t, pick("AAPLx"))
	a := h.assets[0]
	h.run()
	before := h.oraclePrice(a)
	h.scheduleMultiplier(a, scale(h.onchainMultiplier(a), 1, 10), h.now().Add(-time.Second)) // immediate
	h.prices["AAPL"] *= 10
	h.syncBacked(a, "")
	h.setCalendar([]corpactions.Event{{Ticker: "AAPL", Type: corpactions.ReverseSplit, ExDate: h.now().Truncate(24 * time.Hour), Ratio: 0.1}})
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Contains(t, res.Pushed, "AAPLx", "%+v", res.Skipped)
	after := h.oraclePrice(a)
	// rounding: multiplier/10 truncates
	diff := new(uint256.Int)
	if after.Gt(before) {
		diff.Sub(after, before)
	} else {
		diff.Sub(before, after)
	}
	require.True(t, diff.Lt(uint256.NewInt(1e9)), "before %s after %s", before, after)
}

// TestRogueHalving replays HONx (2026-06-29): an instant x0.5 with no
// corporate action. Backed's API reflects it, so only the calendar check
// catches it.
func TestRogueHalving(t *testing.T) {
	h := newHarness(t, pick("AAPLx", "SPYx"))
	a := pick("AAPLx")[0]
	h.run()
	before := h.oraclePrice(a)
	h.scheduleMultiplier(a, scale(h.onchainMultiplier(a), 1, 2), h.now().Add(-time.Second))
	h.syncBacked(a, "")
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Equal(t, gates.CodeUnexplainedChange, h.skipCode(res, "AAPLx"))
	require.Contains(t, res.Pushed, "SPYx")
	require.Equal(t, before.Dec(), h.oraclePrice(a).Dec())
	require.Contains(t, h.logs.errors(), gates.CodeUnexplainedChange)

	// A -50% push would also trip this test's 20% breaker; at the
	// long-tail breakers (30-40%) and BSC's 50% it would not. The second
	// run keeps skipping and keeps paging.
	res = h.run()
	require.Equal(t, gates.CodeUnexplainedChange, h.skipCode(res, "AAPLx"))
	require.Contains(t, h.logs.errors(), gates.CodeUnexplainedChange)

	// Backed corrects it (back to the old value): accepted, since it
	// equals the last pushed multiplier.
	h.scheduleMultiplier(a, scale(h.onchainMultiplier(a), 2, 1), h.now().Add(-time.Second))
	h.syncBacked(a, "")
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Contains(t, res.Pushed, "AAPLx", "%+v", res.Skipped)
}

func TestScheduleChecks(t *testing.T) {
	h := newHarness(t, pick("SPYx"))
	a := h.assets[0]
	h.run()
	cur := h.onchainMultiplier(a)

	// On-chain schedule the API doesn't show.
	h.scheduleMultiplier(a, scale(cur, 1003, 1000), h.now().Add(2*time.Hour))
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Equal(t, xstocks.CodeScheduleNotInAPI, h.skipCode(res, "SPYx"))

	// API catches up (Dividend): pushed while pending.
	h.syncBacked(a, "Dividend")
	res = h.run()
	require.Contains(t, res.Pushed, "SPYx", "%+v", res.Skipped)

	// Override with a different value, closer in: API still shows the old
	// schedule -> mismatch. Then activation imminent once synced.
	h.scheduleMultiplier(a, scale(cur, 1004, 1000), h.now().Add(3*time.Minute))
	res = h.run()
	require.Equal(t, xstocks.CodeScheduleNotInAPI, h.skipCode(res, "SPYx"))
	h.syncBacked(a, "Dividend")
	res = h.run()
	require.Equal(t, xstocks.CodeActivationImminent, h.skipCode(res, "SPYx"))
	res = h.run()
	require.Equal(t, xstocks.CodeActivationImminent, h.skipCode(res, "SPYx"))
	require.Empty(t, h.logs.errors(), "imminent-activation skips must not page")

	// Backed's reason was recorded against the exact on-chain value.
	stt, err := h.state.Load()
	require.NoError(t, err)
	seen := stt.Get("SPYx").Seen
	require.NotEmpty(t, seen)
	require.Equal(t, scale(cur, 1004, 1000).Dec(), seen[len(seen)-1].New)
	require.Equal(t, "Dividend", seen[len(seen)-1].Reason)

	// After activation: dividend in calendar without a ratio -> accepted.
	h.warp(4 * time.Minute)
	h.syncBacked(a, "")
	h.setCalendar([]corpactions.Event{{Ticker: "SPY", Type: corpactions.Dividend, ExDate: h.now().Truncate(24 * time.Hour)}})
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Contains(t, res.Pushed, "SPYx", "%+v", res.Skipped)
}

// TestFeeAccrual: Backed's owner turns on the management fee. The wrapper
// rate decays per period with no transfer; the gate attributes it to fees.
func TestFeeAccrual(t *testing.T) {
	h := newHarness(t, pick("AAPLx"))
	a := h.assets[0]
	h.run()
	owner := h.viewAddr(a.Token, "owner")
	b := new(ghostabi.Builder)
	b.Uint256(uint256.NewInt(1e15)) // 0.1% per period
	h.sendAs(owner, a.Token, b.Finish(ghostabi.SIG("updateFeePerPeriod", ghostabi.UINT256).Fn()))
	before := h.onchainMultiplier(a)
	period := h.viewU(a.Token, ghostabi.SIG("periodLength").Fn()).Uint64()
	h.warp(time.Duration(period)*time.Second + time.Minute)
	afterRate := h.onchainMultiplier(a)
	require.True(t, afterRate.Lt(before), "wrapper rate must include accrued fee without a transfer")
	h.syncBacked(a, "")
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Contains(t, res.Pushed, "AAPLx", "%+v\n%s", res.Skipped, h.logs.String())
}

func TestIssuerPauses(t *testing.T) {
	h := newHarness(t, pick("AAPLx", "SPYx"))
	a := pick("AAPLx")[0]
	h.run()
	h.pause(a.Address, true) // wrapper
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Equal(t, gates.CodeIssuerPaused, h.skipCode(res, "AAPLx"))
	require.Contains(t, res.Pushed, "SPYx")
	// The oracle is never paused for issuer pauses.
	cfgRaw := h.oraclePrice(a)
	require.False(t, cfgRaw.IsZero())
	h.pause(a.Address, false)
	h.pause(a.Token, true)
	res = h.run()
	require.Equal(t, gates.CodeIssuerPaused, h.skipCode(res, "AAPLx"))
	// Second consecutive skip in a priced session pages.
	require.Contains(t, h.logs.errors(), "consecutive_skips/"+gates.CodeIssuerPaused)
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

// TestIssuerAPIOnlyOnChange: after bootstrap, Backed's multiplier API is
// called only for names whose multiplier changed or has a schedule pending.
func TestIssuerAPIOnlyOnChange(t *testing.T) {
	h := newHarness(t, pick("AAPLx", "SPYx", "NVDAx"))
	h.run()
	require.Equal(t, 3, h.backed.MultCalls, "bootstrap checks every name")
	h.refreshFeeds(fakes.StatusRegular)
	h.run()
	require.Equal(t, 3, h.backed.MultCalls, "unchanged names need no API call")

	spy := pick("SPYx")[0]
	h.scheduleMultiplier(spy, scale(h.onchainMultiplier(spy), 1003, 1000), h.now().Add(2*time.Hour))
	h.syncBacked(spy, "Dividend")
	res := h.run()
	require.Equal(t, 4, h.backed.MultCalls, "only the name with a pending schedule")
	require.Len(t, res.Pushed, 3, "%+v", res.Skipped)
}

func TestIssuerAPIDown(t *testing.T) {
	h := newHarness(t, pick("AAPLx", "SPYx"))
	h.run()
	h.backed.Fail(503)
	h.refreshFeeds(fakes.StatusRegular)

	// Unchanged multipliers need no API: pricing continues.
	res := h.run()
	require.Len(t, res.Pushed, 2, "%+v", res.Skipped)

	// A name with a pending schedule needs the API: skipped, then paged.
	spy := pick("SPYx")[0]
	h.scheduleMultiplier(spy, scale(h.onchainMultiplier(spy), 1003, 1000), h.now().Add(2*time.Hour))
	res = h.run()
	require.Equal(t, xstocks.CodeIssuerAPIUnavailable, h.skipCode(res, "SPYx"))
	require.Contains(t, res.Pushed, "AAPLx")
	res = h.run()
	require.Contains(t, h.logs.errors(), "consecutive_skips/"+xstocks.CodeIssuerAPIUnavailable)
	st, _ := h.haltMgr.Status(context.Background())
	require.Nil(t, st.Halt, "per-name failures must not trip the halt latch")

	// After state loss every name needs the API again: nothing is pushed.
	require.NoError(t, os.Remove(h.state.Path))
	res = h.run()
	require.Empty(t, res.Pushed)
	require.Equal(t, xstocks.CodeIssuerAPIUnavailable, h.skipCode(res, "AAPLx"))
}

func TestWindDownSignal(t *testing.T) {
	h := newHarness(t, pick("AAPLx"))
	h.run()
	h.backed.SetWindDown("AAPLx", false, true)
	h.runner = h.buildRunner() // status list is cached for StatusTTL (5 min)
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Contains(t, res.Pushed, "AAPLx")
	require.Contains(t, h.logs.errors(), xstocks.AlertWindDown)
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

// TestXStocksScaleAllCovered pushes every generated xStocks name (parked
// module; all xStocks with Data Streams coverage) with 150 ms Data Streams
// and 1 s Backed API latency, and reports run time and gas per asset.
func TestXStocksScaleAllCovered(t *testing.T) {
	h := newHarness(t, xstocks.ArbitrumAssets)
	h.ds.Latency = 150 * time.Millisecond
	h.backed.Latency = time.Second
	h.runner = rebuildWithBatch(h, 100)
	start := time.Now()
	res := h.run()
	dur := time.Since(start)
	require.Len(t, res.Pushed, len(h.assets), "%+v", res.Skipped)
	var gas, calldata uint64
	for _, tx := range res.TxHashes {
		r := h.receipt(common.HexToHash(tx))
		gas += r.GasUsed
		txn, _, err := h.eth.TransactionByHash(h.ctx, common.HexToHash(tx))
		require.NoError(t, err)
		calldata += uint64(len(txn.Data()))
	}
	t.Logf("%d names: run %s, %d tx, L2 gas %d (%d/asset), calldata %d bytes; Data Streams calls %d, Backed calls %d",
		len(res.Pushed), dur.Round(time.Millisecond), len(res.TxHashes), gas, gas/uint64(len(res.Pushed)), calldata, h.ds.Calls, h.backed.Calls)

	// Steady state: multipliers unchanged, so no per-name API calls.
	mult := h.backed.MultCalls
	h.refreshFeeds(fakes.StatusRegular)
	start = time.Now()
	res = h.run()
	require.Len(t, res.Pushed, len(h.assets), "%+v", res.Skipped)
	require.Equal(t, mult, h.backed.MultCalls)
	t.Logf("steady-state run: %s, 0 multiplier API calls", time.Since(start).Round(time.Millisecond))
}

// TestBinaryWiring runs the real cmd/pushv2-emu binary (fx wiring, env
// secrets, production KMS signer against kms-emu) against the fork.
func TestBinaryWiring(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	h.refreshFeeds(fakes.StatusRegular)
	bin := filepath.Join(t.TempDir(), "pushv2-emu")
	out, err := exec.Command("go", "build", "-o", bin, "../../cmd/pushv2-emu").CombinedOutput()
	require.NoError(t, err, "%s", out)
	var rpcURL string
	require.NoError(t, h.rpc.CallContext(h.ctx, new(any), "eth_chainId"))
	rpcURL = h.rpcURL
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"POPPIE_ENV=dev", "POPPIE_CHAIN=arbitrum",
		"POPPIE_ORACLE_ADDRESS="+h.oracle.Hex(),
		"POPPIE_RPC_URL_ARBITRUM="+rpcURL,
		"POPPIE_KMS_KEY_NAME="+h.cfg.KMSKeyName, "POPPIE_KMS_ENDPOINT="+h.cfg.KMSEndpoint,
		"POPPIE_HALT_DIR="+h.cfg.HaltDir,
		fmt.Sprintf("POPPIE_DEV_REALITY_START_BLOCK=%d", h.cfg.DevRealityStartBlock),
		"POPPIE_CHAINLINK_BASE_URL="+h.ds.URL,
		"POPPIE_CHAINLINK_USER_SECRET=cl-user", "CL_USER=u",
		"POPPIE_CHAINLINK_PASSWORD_SECRET=cl-pass", "CL_PASS=p",
		"POPPIE_XSTOCKS_API_URL="+h.backed.URL,
		"POPPIE_ALPHAVANTAGE_API_KEY_SECRET=av-key", "AV_KEY=k", "POPPIE_ALPHAVANTAGE_URL="+h.av.URL,
		"POPPIE_POLYGON_API_KEY_SECRET=poly-key", "POLY_KEY=k", "POPPIE_POLYGON_URL="+h.poly.URL,
		"POPPIE_CORP_ACTIONS_FILE="+h.calPath,
	)
	out, err = cmd.CombinedOutput()
	// The binary uses the compiled-in sequencer feed (real, up for months)
	// and the compiled-in Reality list; only the assets configured on this
	// oracle get pushed. It shares the harness's state (registry book
	// seeded to the fork block) and scan start.
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), `"pushed":["rAAPL","rSPY"]`, "%s", out)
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
