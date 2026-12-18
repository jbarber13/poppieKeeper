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

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/gates"
	"github.com/oku-trade/poppie/pkg/issuers/reality"
	"github.com/oku-trade/poppie/test/fakes"
)

// TestCleanPush: first run bootstraps every multiplier and pushes
// equity price x uiMultiplier through the KMS emulator.
func TestCleanPush(t *testing.T) {
	h := newHarness(t, pickReality("rAAPL", "rSPY", "rNVDA", "rTSLA", "rQQQ", "rMSFT", "rGOOGL", "rNFLX", "rCOST"))
	h.prices["AAPL"] = 272 // +0.7% vs the seed
	h.refreshFeeds(fakes.StatusRegular)
	res := h.run()
	require.Len(t, res.Pushed, len(h.assets), "skipped: %+v\nlogs:%s", res.Skipped, h.logs.String())
	require.Len(t, res.TxHashes, 1)
	a := pickReality("rAAPL")[0]
	want := mul18(fakes.Price18(272), h.onchainMultiplier(a))
	require.Equal(t, want.Dec(), h.oraclePrice(a).Dec())
	require.Greater(t, h.kms.Signs.Load(), int64(0))
	// The only alert is the bootstrap: no keeper state yet, so current
	// multipliers are accepted unchecked (one ERROR per run, KEEP-7).
	require.Equal(t, []string{gates.AlertBootstrap}, h.logs.errors(), h.logs.String())

	// Second run: state exists, nothing alerts.
	h.refreshFeeds(fakes.StatusRegular)
	res = h.run()
	require.Len(t, res.Pushed, len(h.assets))
	require.Empty(t, h.logs.errors(), h.logs.String())
}

// TestRealityScaleAllCovered pushes every generated Reality name that
// exists at the fork block (the coverage list, 80+ names) in chunks of 100
// with 150 ms Data Streams latency, and reports run time and gas per asset.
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
	var assets []chains.Asset
	for _, a := range reality.ArbitrumAssets {
		if a.ChainlinkFeeds.Reg == "" && a.ChainlinkFeeds.Alt == "" {
			continue // no feed serves the regular session the fakes publish
		}
		code, err := up.CodeAt(context.Background(), a.Address, &n)
		require.NoError(t, err)
		if len(code) > 0 {
			assets = append(assets, a)
		}
	}
	t.Logf("%d of %d Reality names have a regular-session feed and exist at block %s", len(assets), len(reality.ArbitrumAssets), block)
	h := newHarness(t, assets)
	h.ds.Latency = 150 * time.Millisecond
	h.runner = rebuildWithBatch(h, 100)
	start := time.Now()
	res := h.run()
	require.Len(t, res.Pushed, len(h.assets), "%+v", res.Skipped)
	var gas uint64
	for _, tx := range res.TxHashes {
		gas += h.receipt(common.HexToHash(tx)).GasUsed
	}
	t.Logf("%d names: run %s, %d tx, L2 gas %d (%d/asset), Data Streams calls %d",
		len(res.Pushed), time.Since(start).Round(time.Millisecond), len(res.TxHashes), gas, gas/uint64(len(res.Pushed)), h.ds.Calls)
}
