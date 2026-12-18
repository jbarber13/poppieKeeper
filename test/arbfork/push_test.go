package arbfork

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/internal/profile"
	"github.com/oku-trade/poppie/test/arbfork/fakes"
)

// TestCleanPush: the first run bootstraps every multiplier and pushes
// equity price x uiMultiplier.
func TestCleanPush(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY", "rNVDA", "rTSLA", "rQQQ", "rMSFT", "rGOOGL", "rNFLX", "rCOST"))
	h.prices["AAPL"] = 272 // +0.7% vs the seed
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Len(t, res.Pushed, len(h.assets), "skipped: %+v\nlogs:%s", res.Skipped, h.logs.String())
	require.Len(t, res.Txs, 1)
	a := pickReality("rAAPL")[0]
	want := mul18(fakes.Price18(272), h.onchainMultiplier(a))
	require.Equal(t, want.Dec(), h.oraclePrice(a).Dec())
	// The only page is the bootstrap: no reference multiplier yet, so
	// current multipliers are accepted unchecked (one page per run, KEEP-7).
	require.Equal(t, []string{decide.CodeBootstrapped}, h.logs.pages(), h.logs.String())

	// Second run: the references exist, nothing pages.
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Len(t, res.Pushed, len(h.assets))
	require.Empty(t, h.logs.pages(), h.logs.String())
}

// TestRealityScaleAllCovered pushes every profile Reality name that exists
// at the fork block and has a regular-session feed, in chunks of 100 with
// 150 ms Data Streams latency, and reports run time and gas per asset.
func TestRealityScaleAllCovered(t *testing.T) {
	url := requireTools(t)
	block := fmt.Sprint(ForkBlock)
	if b := os.Getenv("ARB_FORK_BLOCK"); b != "" {
		block = b
	}
	var n big.Int
	n.SetString(block, 10)
	up, err := ethclient.Dial(url)
	require.NoError(t, err)
	var assets []profile.Asset
	all := arbC().Assets
	for _, a := range all {
		if a.Feeds.Reg == "" && a.Feeds.Alt == "" {
			continue // no feed serves the regular session the fakes publish
		}
		code, err := up.CodeAt(context.Background(), a.Address, &n)
		require.NoError(t, err)
		if len(code) > 0 {
			assets = append(assets, a)
		}
	}
	t.Logf("%d of %d profile names have a regular-session feed and exist at block %s", len(assets), len(all), block)
	h := newHarnessWith(t, assets, harnessOpts{profile: func(p *profile.Profile) { p.Sender.MaxBatch = 100 }})
	h.ds.Latency = 150 * time.Millisecond
	start := time.Now()
	res := h.run()
	require.Len(t, res.Pushed, len(h.assets), "%+v", res.Skipped)
	var gas uint64
	for _, tx := range res.Txs {
		gas += h.receipt(common.HexToHash(tx.Hash)).GasUsed
	}
	t.Logf("%d names: run %s, %d tx, L2 gas %d (%d/asset), Data Streams calls %d",
		len(res.Pushed), time.Since(start).Round(time.Millisecond), len(res.Txs), gas, gas/uint64(len(res.Pushed)), h.ds.Calls)
}
