package arbfork

import (
	"context"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/internal/keeper"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/internal/state"
	"github.com/oku-trade/poppie/test/arbfork/fakes"
)

// TestD21PausesForcedPrice: an AdminPriceForced on an unpaused asset is
// paused by the keeper; the asset is held through a re-seed until an
// operator releases it, and the next push unpauses it (the gap-fix flow).
func TestD21PausesForcedPrice(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	a := pickReality("rAAPL")[0]
	h.refreshFeeds(fakes.StatusRegular)
	require.Len(t, h.run().Pushed, 2)
	seed := h.lastPrice(a)
	from := h.head() + 1

	forced := h.adminSetPrice(a.Address, scale(seed, 3, 2)) // +50%: a rogue price
	h.logs.Reset()
	h.sync()
	paused := h.oracleEvents(from, "AssetPaused")
	require.Len(t, paused, 1)
	require.Equal(t, a.Address, paused[0].Asset)
	tx, _, err := h.eth.TransactionByHash(h.ctx, paused[0].Log.TxHash)
	require.NoError(t, err)
	require.Equal(t, h.p.Oracle, *tx.To())
	sender, err := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
	require.NoError(t, err)
	require.Equal(t, h.signer.Address(), sender, "sent by the keeper")
	require.Equal(t, []string{keeper.CodePauseSent}, h.logs.pages())
	st := h.k.State()
	require.Equal(t, forced.TxHash, st.D21.Frozen["rAAPL"].Trigger)
	require.Equal(t, paused[0].Log.TxHash, st.D21.Frozen["rAAPL"].Tx)
	require.Equal(t, keeper.HoldD21, st.Names["rAAPL"].Hold.Code)
	require.Len(t, st.D21.Pauses, 1)

	// Held; the other name still prices.
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Equal(t, decide.CodeOperatorHold, skipCode(res, "rAAPL"))
	require.Equal(t, []string{"rSPY"}, res.Pushed)

	// The admin re-seeds while paused: not a trigger, and still held.
	h.adminSetPrice(a.Address, seed)
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Equal(t, decide.CodeOperatorHold, skipCode(res, "rAAPL"))
	require.Len(t, h.oracleEvents(from, "AssetPaused"), 1, "no second pause")
	require.NotContains(t, h.logs.pages(), keeper.CodePauseSent)

	// Released: the next push lands and unpauses.
	h.operator(state.OpRelease, map[string]string{"label": "rAAPL"})
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Contains(t, res.Pushed, "rAAPL", "%+v", res.Skipped)
	p, _ := h.assetConfig(a.Address)
	require.False(t, p)
	require.Empty(t, h.k.State().D21.Frozen)
}

// TestD21AlreadyPaused: a forced price on an asset that is paused at that
// block is a re-seed: no transaction.
func TestD21AlreadyPaused(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL"))
	a := pickReality("rAAPL")[0]
	h.adminPause(a.Address)
	h.sync()
	nonce := h.nonce()
	from := h.head() + 1
	h.adminSetPrice(a.Address, scale(e18, 270, 1))
	h.logs.Reset()
	h.sync()
	require.Equal(t, nonce, h.nonce(), "the keeper sent nothing")
	require.Empty(t, h.oracleEvents(from, "AssetPaused"))
	require.Empty(t, h.logs.pages())
	st := h.k.State()
	require.Empty(t, st.D21.Frozen)
	require.Empty(t, st.D21.Pending)
	require.Nil(t, st.Name("rAAPL").Hold)
}

// TestD21PausedByOthers: a forced price on an unpaused asset that someone
// else paused before the keeper's own pause went out is held and paged once,
// also when the admin re-seeded it after the running cycle's pinned block:
// the push must not unpause it.
func TestD21PausedByOthers(t *testing.T) {
	assets := pickReality("rAAPL", "rSPY")
	h := newHarness(t, assets)
	h.refreshFeeds(fakes.StatusRegular)
	require.Len(t, h.run().Pushed, 2)
	requireHeld := func(a profile.Asset) {
		t.Helper()
		paused, _ := h.assetConfig(a.Address)
		require.True(t, paused)
		hold := h.k.State().Name(a.Label).Hold
		require.NotNil(t, hold)
		require.Equal(t, keeper.HoldD21, hold.Code)
		require.False(t, hold.Released)
	}

	// Found paused at the head, during a cycle.
	h.refreshFeeds(fakes.StatusRegular)
	h.mine()
	h.sync()
	a := assets[0]
	seed := scale(h.lastPrice(a), 101, 100) // within the breaker: a push would land
	h.adminSetPrice(a.Address, seed)
	h.adminPause(a.Address)
	h.adminSetPrice(a.Address, seed)
	time.Sleep(3 * time.Second) // the follower (2 s poll) queues the batch
	h.logs.Reset()
	res := h.k.Cycle(h.ctx)
	require.Equal(t, []string{"rSPY"}, res.Pushed)
	require.Equal(t, decide.CodeOperatorHold, skipCode(res, a.Label))
	requireHeld(a)
	require.Equal(t, []string{decide.CodeOperatorHoldSet}, h.logs.pages())

	h.refreshFeeds(fakes.StatusRegular)
	require.Equal(t, decide.CodeOperatorHold, skipCode(h.run(), a.Label))
	requireHeld(a)
	require.Empty(t, h.logs.pages(), "not paged again")

	// Paused between the head read and the send.
	b := assets[1]
	h.proxy.onEstimate(func([]byte) error {
		h.proxy.onEstimate(nil)
		h.adminPause(b.Address)
		return nil
	})
	nonce := h.nonce()
	h.adminSetPrice(b.Address, scale(h.lastPrice(b), 101, 100))
	h.logs.Reset()
	h.sync()
	require.Equal(t, nonce, h.nonce(), "the keeper sent nothing")
	requireHeld(b)
	require.Equal(t, []string{decide.CodeOperatorHoldSet}, h.logs.pages())
}

// TestPushKeepsMidCyclePause: an admin pause and re-seed after the cycle's
// pinned block, with no forced price on an unpaused asset, is not undone by
// the push; the next cycle holds the name and pages.
func TestPushKeepsMidCyclePause(t *testing.T) {
	assets := pickReality("rAAPL", "rSPY")
	h := newHarness(t, assets)
	h.refreshFeeds(fakes.StatusRegular)
	require.Len(t, h.run().Pushed, 2)
	h.refreshFeeds(fakes.StatusRegular)
	h.mine()
	h.sync()
	a := assets[0]
	seed := h.lastPrice(a)
	h.adminPause(a.Address)
	h.adminSetPrice(a.Address, seed)
	res := h.k.Cycle(h.ctx)
	require.Equal(t, []string{"rSPY"}, res.Pushed)
	require.Equal(t, decide.CodeOperatorHold, skipCode(res, a.Label))
	paused, _ := h.assetConfig(a.Address)
	require.True(t, paused)

	h.refreshFeeds(fakes.StatusRegular)
	require.Equal(t, decide.CodeOperatorHold, skipCode(h.run(), a.Label))
	require.Equal(t, []string{decide.CodeOperatorHoldSet}, h.logs.pages())
}

// TestPushNeedsPausedRead: a chunk whose names' pause state cannot be read
// at the head is not sent, though the send path itself works.
func TestPushNeedsPausedRead(t *testing.T) {
	h := newHarnessWith(t, pickReality("rAAPL", "rSPY"), harnessOpts{quorum: true, profile: func(p *profile.Profile) { p.Sender.MaxBatch = 1 }})
	h.refreshFeeds(fakes.StatusRegular)
	h.proxy.onEstimate(func([]byte) error { // the first chunk is on its way: eth_call loses its quorum
		for i, r := range h.replicas {
			r.mu.Lock()
			r.lie = byte(i + 1)
			r.mu.Unlock()
		}
		return nil
	})
	res := h.run()
	require.Equal(t, []string{"rAAPL"}, res.Pushed)
	require.Equal(t, decide.CodeChunkFailed, skipCode(res, "rSPY"))
	require.Zero(t, h.k.State().Halt.FailureStreak)
}

// TestD21RateLimit: six forced prices in an hour pause five assets; the
// sixth pages emergency_pause_rate_limited and is not paused.
func TestD21RateLimit(t *testing.T) {
	assets := pickReality("rAAPL", "rSPY", "rNVDA", "rTSLA", "rQQQ", "rMSFT")
	h := newHarness(t, assets)
	from := h.head() + 1
	for _, a := range assets {
		h.adminSetPrice(a.Address, scale(e18, 123, 1))
	}
	h.logs.Reset()
	h.sync()
	paused := h.oracleEvents(from, "AssetPaused")
	require.Len(t, paused, 5)
	for i, e := range paused {
		require.Equal(t, assets[i].Address, e.Asset, "in trigger order")
	}
	p, _ := h.assetConfig(assets[5].Address)
	require.False(t, p, "the sixth is not paused")
	pages := h.logs.pages()
	require.Equal(t, 5, count(pages, keeper.CodePauseSent))
	require.Equal(t, 1, count(pages, keeper.CodePauseRateLimit))
	st := h.k.State()
	require.Len(t, st.D21.Frozen, 5)
	require.NotContains(t, st.D21.Frozen, assets[5].Label)
}

// TestD21PreemptsPush: a forced price seen during a multi-chunk push is
// paused before the next chunk is sent.
func TestD21PreemptsPush(t *testing.T) {
	assets := pickReality("rAAPL", "rSPY", "rNVDA")
	h := newHarnessWith(t, assets, harnessOpts{profile: func(p *profile.Profile) { p.Sender.MaxBatch = 1 }})
	h.refreshFeeds(fakes.StatusRegular)
	h.run()
	target := assets[2] // in the last chunk
	h.refreshFeeds(fakes.StatusRegular)
	fired := false
	h.proxy.onEstimate(func(data []byte) error {
		if isPush(data) && !fired {
			fired = true
			h.adminSetPrice(target.Address, scale(e18, 999, 1))
			time.Sleep(3 * time.Second) // the follower (2 s poll) sees it
		}
		return nil
	})
	from := h.head() + 1
	res := h.run()
	require.True(t, fired)
	paused := h.oracleEvents(from, "AssetPaused")
	require.Len(t, paused, 1)
	pushed := h.oracleEvents(from, "PriceUpdated")
	require.Len(t, pushed, 2, "%+v", res.Skipped)
	require.Less(t, pushed[0].Log.BlockNumber, paused[0].Log.BlockNumber, "the first chunk went out before the trigger was seen")
	require.Less(t, paused[0].Log.BlockNumber, pushed[1].Log.BlockNumber, "the pause preempted the next chunk")
	// The paused name is dropped before its chunk is sent.
	require.Equal(t, decide.CodeOperatorHold, skipCode(res, target.Label))
	require.ElementsMatch(t, []string{"rAAPL", "rSPY"}, res.Pushed)
}

// TestD21PausesBeforeOnlyChunk: with every name in one chunk (instance C's
// shape), a forced price seen after the cycle's pinned block is paused
// before the push, and the paused name is not in the push. A cycle that
// drops every name this way is no failure.
func TestD21PausesBeforeOnlyChunk(t *testing.T) {
	assets := pickReality("rAAPL", "rSPY", "rNVDA")
	h := newHarness(t, assets)
	require.Greater(t, h.p.Sender.MaxBatch, len(assets))
	h.refreshFeeds(fakes.StatusRegular)
	require.Len(t, h.run().Pushed, 3)
	force := func(as ...profile.Asset) {
		h.refreshFeeds(fakes.StatusRegular)
		h.mine()
		h.sync()
		for _, a := range as {
			h.adminSetPrice(a.Address, scale(h.lastPrice(a), 101, 100)) // within the breaker: a push would land
		}
		time.Sleep(3 * time.Second) // the follower (2 s poll) queues the batch
	}

	target := assets[2]
	from := h.head() + 1
	force(target)
	res := h.k.Cycle(h.ctx)
	paused, pushed := h.oracleEvents(from, "AssetPaused"), h.oracleEvents(from, "PriceUpdated")
	require.Len(t, paused, 1)
	require.Equal(t, target.Address, paused[0].Asset)
	require.Len(t, pushed, 2, "%+v", res.Skipped)
	require.Less(t, paused[0].Log.BlockNumber, pushed[0].Log.BlockNumber, "the pause goes first")
	require.ElementsMatch(t, []string{"rAAPL", "rSPY"}, res.Pushed)
	require.Equal(t, decide.CodeOperatorHold, skipCode(res, target.Label))
	require.Len(t, res.Txs, 1)

	from = h.head() + 1
	force(assets[0], assets[1])
	res = h.k.Cycle(h.ctx)
	require.Len(t, h.oracleEvents(from, "AssetPaused"), 2)
	require.Empty(t, h.oracleEvents(from, "PriceUpdated"))
	require.Empty(t, res.Txs)
	require.Empty(t, res.Errors)
	require.Zero(t, h.k.State().Halt.FailureStreak)
}

// TestD21QueueSurvivesRestart: a pause still queued when the keeper stops
// (sequencer down; the cursor is already past the trigger) is sent by the
// next process, and a rescan of its trigger does not queue it twice.
func TestD21QueueSurvivesRestart(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL"))
	a := pickReality("rAAPL")[0]
	h.setSequencer(1, h.now().Add(-time.Minute))
	h.sync()
	before := h.k.State().Follower
	from := h.head() + 1
	forced := h.adminSetPrice(a.Address, scale(e18, 123, 1))
	h.sync()
	require.Empty(t, h.oracleEvents(from, "AssetPaused"), "queued: the sequencer is down")
	h.stop()
	st, err := h.store.Load()
	require.NoError(t, err)
	require.GreaterOrEqual(t, st.Follower.Number, forced.BlockNumber.Uint64(), "the trigger is not scanned again")

	st.Rewind(before) // the sequencer is still down and the trigger is scanned again
	require.NoError(t, h.store.Save(st, h.now()))
	h.startKeeper()
	h.sync()
	require.Len(t, h.k.State().D21.Pending, 1)
	h.stop()

	h.setSequencer(0, h.now().Add(-time.Minute))
	h.startKeeper()
	h.sync()
	paused := h.oracleEvents(from, "AssetPaused")
	require.Len(t, paused, 1)
	require.Equal(t, a.Address, paused[0].Asset)
	st, err = h.store.Load()
	require.NoError(t, err)
	require.Equal(t, forced.TxHash, st.D21.Frozen["rAAPL"].Trigger)
	require.Empty(t, st.D21.Pending)
}

// TestD21ShutdownIsNoAttempt: as many shutdowns in the middle of a pause
// send as a pause has attempts neither drop it nor page a failure; the next
// start sends it.
func TestD21ShutdownIsNoAttempt(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL"))
	a := pickReality("rAAPL")[0]
	from := h.head() + 1
	h.adminSetPrice(a.Address, scale(e18, 123, 1))
	h.logs.Reset()
	for range 3 {
		ctx, cancel := context.WithCancel(h.ctx)
		h.proxy.onEstimate(func([]byte) error { cancel(); return nil })
		_ = h.k.Sync(ctx) // canceled, or done with the batch it was canceled in
		require.Error(t, ctx.Err(), "stopped mid-send")
		h.stop()
		h.startKeeper()
	}
	require.Empty(t, h.oracleEvents(from, "AssetPaused"))
	pending := h.k.State().D21.Pending
	require.Len(t, pending, 1)
	require.Zero(t, pending[0].Attempts)
	h.proxy.onEstimate(nil)
	h.sync()
	require.Len(t, h.oracleEvents(from, "AssetPaused"), 1)
	require.Equal(t, []string{keeper.CodePauseSent}, h.logs.pages())
}

// TestOperatorHoldMidCycle: an operator hold appended while a cycle runs is
// applied by the service (the only state writer) after the cycle, with no
// conflict; a rogue second writer of state.json is a conflict that stops
// the service.
func TestOperatorHoldMidCycle(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY"))
	h.refreshFeeds(fakes.StatusRegular)
	gen := h.k.State().Generation
	fired := false
	h.proxy.onEstimate(func(data []byte) error {
		if isPush(data) && !fired {
			fired = true
			h.operator(state.OpHold, map[string]string{"label": "rSPY"})
		}
		return nil
	})
	res := h.run()
	require.True(t, fired)
	require.Len(t, res.Pushed, 2, "the hold arrived after the decisions")
	require.NotContains(t, h.logs.pages(), keeper.CodeStateConflict)
	require.Greater(t, h.k.State().Generation, gen)

	h.proxy.onEstimate(nil)
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run() // applies the operator log first
	require.Equal(t, decide.CodeOperatorHold, skipCode(res, "rSPY"))
	require.Equal(t, []string{"rAAPL"}, res.Pushed)
	st := h.k.State()
	last := st.Operator.Audit[len(st.Operator.Audit)-1]
	require.Equal(t, state.OpHold, last.Op.Op)
	require.Empty(t, last.Code)

	// A second writer saves state.json behind the service's back.
	rogue, err := h.store.Load()
	require.NoError(t, err)
	require.NoError(t, h.store.Save(rogue, h.now()))
	h.k.Cycle(h.ctx)
	require.ErrorIs(t, h.k.Err(), state.ErrConflict)
	require.Contains(t, h.logs.pages(), keeper.CodeStateConflict)
}

func (h *harness) nonce() uint64 {
	h.t.Helper()
	n, err := h.eth.NonceAt(h.ctx, h.signer.Address(), nil)
	require.NoError(h.t, err)
	return n
}
