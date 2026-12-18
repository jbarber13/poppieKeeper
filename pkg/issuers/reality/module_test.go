package reality

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
)

func arbConfig() config.Config {
	c := config.DefaultConfig()
	c.Environment, c.Chain = "dev", "arbitrum"
	c.OracleAddress = "0x000000000000000000000000000000000000bEEF"
	return c
}

// The dev Arbitrum target lists only Reality; its assets are the generated
// coverage list, every one valid and priced from an equity feed.
func TestArbitrumIsRealityOnly(t *testing.T) {
	c := arbConfig()
	ch, err := chains.Resolve(&c)
	require.NoError(t, err)
	assert.Equal(t, []string{Name}, ch.Issuers)
	require.Len(t, ch.Assets, len(ArbitrumAssets))
	require.GreaterOrEqual(t, len(ArbitrumAssets), 80, "coverage list shrank: regenerate and review")
	seen := map[string]bool{}
	for _, a := range ch.Assets {
		assert.Equal(t, Type, a.Multiplier.Type, a.Symbol)
		assert.Equal(t, a.Address, a.Token, a.Symbol)
		assert.Equal(t, "r"+a.Ticker, a.Symbol, "symbol is r + equity ticker")
		assert.NotEmpty(t, a.ChainlinkFeeds.AllFeedIDs(), a.Symbol)
		assert.False(t, seen[a.Ticker], "one rToken per ticker: %s", a.Ticker)
		seen[a.Ticker] = true
	}
	// Single-feed tickers (no session feeds) are included, priced from Alt.
	for _, sym := range []string{"rJPM", "rGLD", "rAVGO"} {
		var got *chains.Asset
		for i := range ch.Assets {
			if ch.Assets[i].Symbol == sym {
				got = &ch.Assets[i]
			}
		}
		require.NotNil(t, got, sym)
		assert.NotEmpty(t, got.ChainlinkFeeds.Alt, sym)
	}
}

func TestDevRealityOverrides(t *testing.T) {
	c := arbConfig()
	c.DevRealityAssets = "rMOCK:AAPL:0x00000000000000000000000000000000000000aa"
	c.DevRealityStartBlock = 123
	ch, err := chains.Resolve(&c)
	require.NoError(t, err)
	last := ch.Assets[len(ch.Assets)-1]
	assert.Equal(t, "rMOCK", last.Symbol)
	assert.Equal(t, Type, last.Multiplier.Type)
	assert.Equal(t, last.Address, last.Token)
	assert.NotEmpty(t, last.ChainlinkFeeds.Reg)
	assert.Len(t, ArbitrumAssets, len(ch.Assets)-1, "compiled-in assets untouched")
	assert.Equal(t, uint64(0), ArbitrumDeployment.StartBlock, "compiled-in deployment untouched")

	for _, bad := range []string{"rMOCK:AAPL", "rMOCK:ZZZZ:0x00000000000000000000000000000000000000aa",
		"rAAPL:AAPL:0x00000000000000000000000000000000000000ab"} {
		c.DevRealityAssets = bad
		_, err = chains.Resolve(&c)
		require.Error(t, err, bad)
	}
	c.DevRealityAssets = "rMOCK:AAPL:0x00000000000000000000000000000000000000aa"
	c.Environment = "prod"
	_, err = chains.Resolve(&c)
	require.ErrorContains(t, err, "dev-only")
}

func TestValidateAsset(t *testing.T) {
	ch := chains.Chain{Name: "arbitrum"}
	ok := ArbitrumAssets[0]
	require.NoError(t, validateAsset(&ch, ok))
	noTicker := ok
	noTicker.Ticker = ""
	require.ErrorContains(t, validateAsset(&ch, noTicker), "symbol and ticker")
	wrapped := ok
	wrapped.Token = common.HexToAddress("0x9")
	require.ErrorContains(t, validateAsset(&ch, wrapped), "oracle base")
	require.ErrorContains(t, validateAsset(&chains.Chain{Name: "nochain"}, ok), "no registry")
}
