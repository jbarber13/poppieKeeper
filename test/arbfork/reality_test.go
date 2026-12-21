package arbfork

// Reality (Bitget rTokens) scenarios on a second anvil fork, pinned just
// before Reality executed the real rSOXX 3:1 split (2026-11-05 08:30 UTC,
// RE-5), the block poppieOracle's eval/fork/RealityArbFork.t.sol uses.
// Reality's keys are impersonated: the admin Safe executes registry
// actions (0xe5839443) and replaces the registry (0x79c36a7f), the action
// creator creates actions (0xc8cba437), the beacon owner Safe upgrades.

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	ghostabi "github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/internal/keeper"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/reality"
	"github.com/oku-trade/poppie/internal/state"
	"github.com/oku-trade/poppie/test/arbfork/fakes"
)

// RealityForkBlock: 2026-11-05 03:35 UTC, rSOXX split pending (effective
// 07:00 UTC). Override with ARB_REALITY_FORK_BLOCK.
const RealityForkBlock = 521342402

var (
	realityAdminSafe   = common.HexToAddress("0xE6568007dB6E9188798AE0b65e5532F14a1ABcBB")
	realityCreator     = common.HexToAddress("0xdf8f9E822C2A70A175344c6E916202f9dDDaC62B")
	realityBeaconOwner = common.HexToAddress("0x7fD7A3Af05065fceEBbDa0B021206943423e4fdc")
	realityMinter      = common.HexToAddress("0x129Ea4DDb91C836f89Dfa9EF8102F9E505DFC4ba") // any contract with code
	soxxSplitID        = common.HexToHash("0x077fabc3608719f0def5393d21fac276c60f762fca6cfc2b34283213f56c3a96")
	nov5               = time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
)

// rSOXX is test-only: Arbitrum Data Streams has no SOXX feed in the
// 2026-11-10 snapshot, so it carries placeholder feed IDs the fake serves.
var rSOXX = profile.Asset{
	Label: "rSOXX", Symbol: "rSOXX", Ticker: "SOXX", Issuer: profile.IssuerReality,
	Address: common.HexToAddress("0x8E4Ad4Ee23d909AEfcC50A93fF367C36881C6fc0"),
	Feeds: profile.Feeds{
		Reg: "0x000b" + strings.Repeat("5", 58) + "01",
		Ext: "0x000b" + strings.Repeat("5", 58) + "02",
		On:  "0x000b" + strings.Repeat("5", 58) + "03",
	},
}

// arbC is the arbitrum-c profile (assets and the Reality deployment).
func arbC() *profile.Profile {
	p, err := profile.Load("arbitrum-c")
	if err != nil {
		panic(err)
	}
	return p
}

func pickReality(labels ...string) []profile.Asset {
	p := arbC()
	var out []profile.Asset
	for _, l := range labels {
		if l == "rSOXX" {
			out = append(out, rSOXX)
			continue
		}
		a, ok := p.Asset(l)
		if !ok {
			panic("no asset " + l)
		}
		out = append(out, a)
	}
	return out
}

func realityBlock() string {
	if b := os.Getenv("ARB_REALITY_FORK_BLOCK"); b != "" {
		return b
	}
	return fmt.Sprint(RealityForkBlock)
}

// newRealityHarness forks at RealityForkBlock with the keeper clock on
// chain time (one minute after the fork block). The harness seeds the
// registry book up to the fork block; this also records every name as last
// pushed at multiplier 1 there.
func newRealityHarness(t *testing.T, assets []profile.Asset) *harness {
	return newHarnessWith(t, assets, harnessOpts{
		block: realityBlock(), keepForkTime: true, afterForkTime: time.Minute,
		before: func(h *harness, st *state.State) {
			fb := h.forkBlock()
			for _, a := range assets {
				n := st.Name(a.Label)
				n.LastMultiplier, n.LastPushTime, n.LastPushBlock = e18.Dec(), h.now().Add(-time.Minute), fb
			}
		},
	})
}

// registryFixture is Reality's real registry logs (with their block
// timestamps, which the follower would fill in).
func registryFixture(t *testing.T) []types.Log {
	raw, err := os.ReadFile("../../testdata/reality/registry_logs.json")
	require.NoError(t, err)
	var f struct {
		Logs []struct {
			Address     common.Address `json:"address"`
			Topics      []common.Hash  `json:"topics"`
			Data        hexutil.Bytes  `json:"data"`
			BlockNumber hexutil.Uint64 `json:"blockNumber"`
			TxHash      common.Hash    `json:"transactionHash"`
			LogIndex    hexutil.Uint64 `json:"logIndex"`
			TimeStamp   hexutil.Uint64 `json:"timeStamp"`
		} `json:"logs"`
	}
	require.NoError(t, json.Unmarshal(raw, &f))
	var out []types.Log
	for _, l := range f.Logs {
		out = append(out, types.Log{Address: l.Address, Topics: l.Topics, Data: l.Data, BlockNumber: uint64(l.BlockNumber),
			TxHash: l.TxHash, Index: uint(l.LogIndex), BlockTimestamp: uint64(l.TimeStamp)})
	}
	return out
}

// warpTo moves chain and keeper time to t.
func (h *harness) warpTo(t time.Time) {
	h.warp(t.Sub(h.now()))
}

// createActionTemplate is the real rSOXX creation calldata (tx
// 0xf7d6…bdea from the action creator). Selector 0xc8cba437(bytes32 id,
// ((bytes32 dataHash, bytes32 typeHash, address token, uint256 effectiveAt,
// uint8 kind, uint8 status, string typeName), bytes data)). New actions
// swap the id, token, effective time and (from, to); the registry does not
// check dataHash against the data at creation, and execution checks the
// ratio (fork test, 2026-11-30).
const createActionTemplate = "c8cba437077fabc3608719f0def5393d21fac276c60f762fca6cfc2b34283213f56c3a96000000000000000000000000000000000000000000000000000000000000004000000000000000000000000000000000000000000000000000000000000000400000000000000000000000000000000000000000000000000000000000000160257b7a177632c3df10c498826dc420b7e45c7aba77ef08f5754b6f8d6fca78b64047016b15ecdae9d8f2e50f5cdde4e0ff094bbeda5948e9282d6a620cc278ee0000000000000000000000008e4ad4ee23d909aefcc50a93ff367c36881c6fc0000000000000000000000000000000000000000000000000000000006aec29700000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000e000000000000000000000000000000000000000000000000000000000000000065265626173650000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000004000000000000000000000000000000000000000000000000000000000000027100000000000000000000000000000000000000000000000000000000000007530"

func word(v *uint256.Int) []byte { b := v.Bytes32(); return b[:] }

// createAction creates a Rebase action as Reality's action creator.
func (h *harness) createAction(id common.Hash, token common.Address, eff time.Time, from, to uint64) {
	h.t.Helper()
	data, err := hex.DecodeString(createActionTemplate)
	require.NoError(h.t, err)
	set := func(w int, b []byte) { copy(data[4+w*32:4+(w+1)*32], b) }
	set(0, id.Bytes())
	set(6, common.LeftPadBytes(token.Bytes(), 32))
	set(7, word(uint256.NewInt(uint64(eff.Unix()))))
	set(14, word(uint256.NewInt(from)))
	set(15, word(uint256.NewInt(to)))
	h.sendAs(realityCreator, h.p.Reality.Registry, data)
}

// executeAction executes a registry action on the token as the admin Safe.
func (h *harness) executeAction(token common.Address, id common.Hash, from, to uint64) {
	h.t.Helper()
	data := append([]byte{0xe5, 0x83, 0x94, 0x43}, id.Bytes()...)
	data = append(data, word(uint256.NewInt(from))...)
	data = append(data, word(uint256.NewInt(to))...)
	h.sendAs(realityAdminSafe, token, data)
}

// TestRealitySplitRegime replays the rSOXX 3:1 split: priced before its
// effective time (multiplier and equity on the same side), held from the
// effective time until executed, executed at 08:30 UTC while the equity
// source still quotes pre-split (no push), pushed as a 0% move once the
// equity is split-adjusted.
func TestRealitySplitRegime(t *testing.T) {
	h := newRealityHarness(t, pickReality("rSOXX", "rAAPL"))
	h.calendar(state.CalendarEvent{Ticker: "SOXX", Type: state.Split, ExDate: nov5, Ratio: 3})
	before := h.lastPrice(rSOXX)

	// 03:36 UTC: the split is effective at 07:00. Before then the pair is
	// consistent, so rSOXX prices (an unchanged price).
	h.refreshFeeds(fakes.StatusPremarket)
	res := h.run()
	require.Contains(t, res.Pushed, "rSOXX", "%+v", res.Skipped)
	require.Contains(t, res.Pushed, "rAAPL")
	require.Equal(t, before.Dec(), h.lastPrice(rSOXX).Dec())
	require.Empty(t, h.logs.pages())

	// 07:10 UTC: effective, not yet executed: held (planned).
	h.warpTo(time.Date(2026, 11, 5, 7, 10, 0, 0, time.UTC))
	h.refreshFeeds(fakes.StatusPremarket)
	res = h.run()
	require.Equal(t, reality.CodeSplitPending, skipCode(res, "rSOXX"), "%+v", res.Skipped)
	require.Contains(t, res.Pushed, "rAAPL")
	require.Empty(t, h.logs.pages(), "a pending split is planned")

	// 08:30 UTC: Reality executes the real registry action.
	h.warpTo(time.Date(2026, 11, 5, 8, 30, 18, 0, time.UTC))
	h.executeAction(rSOXX.Address, soxxSplitID, 10000, 30000)
	require.Equal(t, scale(e18, 3, 1).Dec(), h.onchainMultiplier(rSOXX).Dec())

	// 09:05 UTC pre-market, equity still pre-split: equity x 3 is a +200%
	// candidate. Held (planned), twice, without paging.
	h.warp(35 * time.Minute)
	for range 2 {
		h.refreshFeeds(fakes.StatusPremarket)
		res = h.run()
		require.Equal(t, reality.CodeSplitRegimePending, skipCode(res, "rSOXX"), "%+v", res.Skipped)
		require.Empty(t, h.logs.pages())
	}
	require.Equal(t, before.Dec(), h.lastPrice(rSOXX).Dec())

	// The equity source goes split-adjusted: 100 x 3 = 300, a 0% move.
	h.prices["SOXX"] /= 3
	h.refreshFeeds(fakes.StatusPremarket)
	res = h.run()
	require.Contains(t, res.Pushed, "rSOXX", "%+v", res.Skipped)
	require.Equal(t, before.Dec(), h.lastPrice(rSOXX).Dec(), "split must be a 0%% move")
	require.Contains(t, h.logs.alerts("WARN"), decide.CodeChangeAccepted)
	require.Empty(t, h.logs.pages())

	// Steady state afterwards.
	h.refreshFeeds(fakes.StatusPremarket)
	res = h.run()
	require.Contains(t, res.Pushed, "rSOXX")
}

// TestRealityEarlyExecution: the same action executed 3.4 h before its
// effective time (RE-2: nothing on-chain checks it) alerts once.
func TestRealityEarlyExecution(t *testing.T) {
	h := newRealityHarness(t, pickReality("rSOXX"))
	h.calendar(state.CalendarEvent{Ticker: "SOXX", Type: state.Split, ExDate: nov5, Ratio: 3})
	h.executeAction(rSOXX.Address, soxxSplitID, 10000, 30000)
	h.refreshFeeds(fakes.StatusPremarket)
	res := h.run()
	require.Equal(t, reality.CodeSplitRegimePending, skipCode(res, "rSOXX"), "%+v", res.Skipped)
	require.Contains(t, h.logs.pages(), string(reality.NoticeExecutedEarly))
	res = h.run()
	require.NotContains(t, h.logs.pages(), string(reality.NoticeExecutedEarly), "alerted once")
	require.Equal(t, reality.CodeSplitRegimePending, skipCode(res, "rSOXX"))
}

// TestRealityReverseSplit creates and executes a 1:10 reverse split on
// rAAPL with Reality's own keys.
func TestRealityReverseSplit(t *testing.T) {
	h := newRealityHarness(t, pickReality("rAAPL"))
	a := h.assets[0]
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Contains(t, res.Pushed, "rAAPL", "%+v", res.Skipped)
	before := h.lastPrice(a)

	id := common.HexToHash("0xbeef01")
	eff := h.now().Add(30 * time.Minute)
	h.createAction(id, a.Address, eff, 100000, 10000)
	h.calendar(state.CalendarEvent{Ticker: "AAPL", Type: state.ReverseSplit, ExDate: nov5, Ratio: 0.1})
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Contains(t, res.Pushed, "rAAPL", "before its effective time: %+v", res.Skipped)

	h.warp(31 * time.Minute)
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Equal(t, reality.CodeSplitPending, skipCode(res, "rAAPL"), "%+v", res.Skipped)

	h.executeAction(a.Address, id, 100000, 10000)
	require.Equal(t, scale(e18, 1, 10).Dec(), h.onchainMultiplier(a).Dec())
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Equal(t, reality.CodeSplitRegimePending, skipCode(res, "rAAPL"), "%+v", res.Skipped)

	h.prices["AAPL"] *= 10
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Contains(t, res.Pushed, "rAAPL", "%+v", res.Skipped)
	require.Equal(t, before.Dec(), h.lastPrice(a).Dec())
	require.Empty(t, h.logs.pages())
}

// TestRealityDuplicateExecution replays rHON (RE-4): a 2->1 reverse split
// executed twice under two action IDs. The first step is explained and
// pushed; the second matches its own action, but the single calendar
// entry already explained the first: skipped and paged.
func TestRealityDuplicateExecution(t *testing.T) {
	h := newRealityHarness(t, pickReality("rAAPL", "rNVDA"))
	a := h.assets[0]
	h.calendar(state.CalendarEvent{Ticker: "AAPL", Type: state.ReverseSplit, ExDate: nov5, Ratio: 0.5})
	h.refreshFeeds(fakes.StatusRegular)
	h.run()

	eff := h.now().Add(-time.Minute)
	h.createAction(common.HexToHash("0xa1"), a.Address, eff, 20000, 10000)
	h.executeAction(a.Address, common.HexToHash("0xa1"), 20000, 10000)
	h.prices["AAPL"] *= 2
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Contains(t, res.Pushed, "rAAPL", "%+v", res.Skipped)
	accepted := h.lastPrice(a)

	h.warp(6 * time.Hour)
	h.createAction(common.HexToHash("0xa2"), a.Address, eff, 20000, 10000)
	h.executeAction(a.Address, common.HexToHash("0xa2"), 20000, 10000)
	h.prices["AAPL"] *= 2 // whatever the market does, the step is unexplained
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Equal(t, reality.CodeUnexplainedChange, skipCode(res, "rAAPL"), "%+v", res.Skipped)
	require.Contains(t, h.logs.pages(), reality.CodeUnexplainedChange)
	require.Contains(t, res.Pushed, "rNVDA")
	require.Equal(t, accepted.Dec(), h.lastPrice(a).Dec())
}

// TestRealityRegistryReplaced: the admin Safe points rAAPL at another
// action registry (RE-2). rAAPL halts and pages; other names push.
func TestRealityRegistryReplaced(t *testing.T) {
	h := newRealityHarness(t, pickReality("rAAPL", "rNVDA"))
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Len(t, res.Pushed, 2, "%+v", res.Skipped)

	b := new(ghostabi.Builder)
	b.Address(common.HexToAddress("0xd0d0"))
	h.sendAs(realityAdminSafe, pickReality("rAAPL")[0].Address, b.Finish([]byte{0x79, 0xc3, 0x6a, 0x7f}))
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Equal(t, reality.CodeRegistryReplaced, skipCode(res, "rAAPL"), "%+v", res.Skipped)
	require.Contains(t, res.Pushed, "rNVDA")
	require.Contains(t, h.logs.pages(), reality.CodeRegistryReplaced)

	// Restored by the admin: still halted until a human clears the trip.
	b = new(ghostabi.Builder)
	b.Address(h.p.Reality.Registry)
	h.sendAs(realityAdminSafe, pickReality("rAAPL")[0].Address, b.Finish([]byte{0x79, 0xc3, 0x6a, 0x7f}))
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Equal(t, reality.CodeRegistryReplaced, skipCode(res, "rAAPL"))
}

// TestRealityDividendDip: dividends never touch uiMultiplier; the ex-date
// drop is an ordinary price move through the stock gate and the breaker.
// A dividend larger than the breaker warns ahead and the guards skip it.
func TestRealityDividendDip(t *testing.T) {
	h := newRealityHarness(t, pickReality("rAAPL"))
	a := h.assets[0]
	h.calendar(state.CalendarEvent{Ticker: "AAPL", Type: state.Dividend, ExDate: nov5, Amount: 0.26})
	h.refreshFeeds(fakes.StatusRegular)
	h.run()
	h.prices["AAPL"] -= 0.26
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Contains(t, res.Pushed, "rAAPL", "%+v", res.Skipped)
	require.Equal(t, fakes.Price18(h.prices["AAPL"]).String(), h.lastPrice(a).Dec())
	require.Equal(t, e18.Dec(), h.onchainMultiplier(a).Dec())
	require.Empty(t, h.logs.pages())

	// A special dividend of 70 on ~270 (2,600 bps) against a 2,000 bps
	// breaker: warned (not paged) while still pushing, then skipped by the
	// guard preflight on the ex-date drop.
	h.calendar(state.CalendarEvent{Ticker: "AAPL", Type: state.Dividend, ExDate: nov5.Add(24 * time.Hour), Amount: 70})
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Contains(t, res.Pushed, "rAAPL")
	require.Contains(t, h.logs.alerts("WARN"), reality.AlertDividendOverBreak)
	require.Empty(t, h.logs.pages())
	h.prices["AAPL"] -= 70
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Equal(t, decide.CodeGuardSkip, skipCode(res, "rAAPL"), "%+v", res.Skipped)
}

// TestRealityBeaconUpgrade: the beacon owner Safe upgrades every rToken
// at once (RE-7). Every Reality name halts and pages, and stays halted
// after a downgrade back until a human clears the trip.
func TestRealityBeaconUpgrade(t *testing.T) {
	h := newRealityHarness(t, pickReality("rAAPL", "rNVDA"))
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Len(t, res.Pushed, 2, "%+v", res.Skipped)

	upgrade := func(impl common.Address) {
		b := new(ghostabi.Builder)
		b.Address(impl)
		h.sendAs(realityBeaconOwner, h.p.Reality.Beacon, b.Finish(ghostabi.SIG("upgradeTo", ghostabi.ADDRESS).Fn()))
	}
	upgrade(realityMinter)
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	for _, l := range []string{"rAAPL", "rNVDA"} {
		require.Equal(t, reality.CodeBeaconChanged, skipCode(res, l), "%+v", res.Skipped)
	}
	require.Contains(t, h.logs.pages(), reality.CodeBeaconChanged)

	upgrade(h.p.Reality.Implementation)
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Equal(t, reality.CodeBeaconChanged, skipCode(res, "rAAPL"), "trip persists")
	require.Empty(t, res.Pushed)
}

// TestReorgRewindsAndRescans (POP-99): blocks the keeper already applied (a
// new registry action and a registry replacement on rAAPL) are reorged
// out by a longer branch with another action. The keeper pages
// reorg_detected once, rewinds to its checkpoint, undoes both, applies the
// new branch and keeps pricing: no halt, no trip left behind.
func TestReorgRewindsAndRescans(t *testing.T) {
	h := newRealityHarness(t, pickReality("rAAPL", "rNVDA"))
	a := h.assets[0]
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Len(t, res.Pushed, 2, "%+v", res.Skipped)

	var snap hexutil.Big
	require.NoError(t, h.rpc.CallContext(h.ctx, &snap, "evm_snapshot"))
	gone, kept := common.HexToHash("0xb1"), common.HexToHash("0xb2")
	later := h.now().Add(30 * 24 * time.Hour)
	h.createAction(gone, a.Address, later, 10000, 20000)
	b := new(ghostabi.Builder)
	b.Address(common.HexToAddress("0xd0d0"))
	h.sendAs(realityAdminSafe, a.Address, b.Finish([]byte{0x79, 0xc3, 0x6a, 0x7f}))
	h.sync()
	st := h.k.State()
	require.Contains(t, st.Reality.Actions, gone)
	require.Len(t, st.Reality.Trips, 1)
	reorged := h.head()

	var ok bool
	require.NoError(t, h.rpc.CallContext(h.ctx, &ok, "evm_revert", snap))
	require.True(t, ok)
	h.createAction(kept, a.Address, later, 10000, 30000)
	for h.head() <= reorged {
		h.mine()
	}
	h.logs.Reset()
	h.sync()
	st = h.k.State()
	require.Equal(t, []string{keeper.CodeReorg}, h.logs.pages(), h.logs.String())
	require.Contains(t, h.logs.String(), "Reality log(s) undone, rescanning")
	require.NotContains(t, st.Reality.Actions, gone)
	require.Equal(t, uint64(30000), st.Reality.Actions[kept].ToBps)
	require.Empty(t, st.Reality.Trips)
	require.False(t, st.Halt.Tripped)

	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Len(t, res.Pushed, 2, "%+v", res.Skipped)
}
