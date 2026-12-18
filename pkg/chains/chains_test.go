package chains

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/config"
)

func validChain() Chain {
	return Chain{
		Name:                  "testchain",
		ChainID:               31337,
		RPCURLSecretName:      "rpc-url-test",
		OracleAddress:         common.HexToAddress("0x000000000000000000000000000000000000dEaD"),
		MulticallAddress:      common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11"),
		SyntheticSharesOracle: common.HexToAddress("0x9BC39DB6fbB44B91a48b8D5A6C208B82B1741bE6"),
		GasBufferBps:          2000,
		GasLimitBufferBps:     3000,
		ConfirmTimeout:        30 * time.Second,
		KeeperBalanceWarnWei:  uint256.NewInt(1),
		KeeperBalanceMinWei:   uint256.NewInt(1),
		Assets: []Asset{{
			Label:   "NVDAon",
			Address: common.HexToAddress("0x1111111111111111111111111111111111111111"),
			Feeds: SessionFeeds{
				Reg: "0xb1073854ed24cbc755dc527418f52b7d271f6cc967bbf8d8129112b18860a593",
				On:  "0x67be9e0e6e0b89b6c1b21e2bf1a525b3b59c476a8a86c30b988b746cd2a16f15",
			},
			Multiplier:  Multiplier{Type: MultiplierOndoGM},
			PriceSource: PriceSourcePyth,
		}},
	}
}

func TestChainValidateOK(t *testing.T) {
	ch := validChain()
	require.NoError(t, ch.Validate())
}

func TestChainValidateFailures(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Chain)
		wantMsg string
	}{
		{"zero oracle", func(c *Chain) { c.OracleAddress = common.Address{} }, "oracle address"},
		{"no assets", func(c *Chain) { c.Assets = nil }, "no assets"},
		{"zero asset address", func(c *Chain) { c.Assets[0].Address = common.Address{} }, "zero address"},
		{"bad reg feed id", func(c *Chain) { c.Assets[0].Feeds.Reg = "0x1234" }, "pyth feed id"},
		{"bad session feed id", func(c *Chain) { c.Assets[0].Feeds.On = "bogus" }, "pyth feed id"},
		{"missing reg feed", func(c *Chain) { c.Assets[0].Feeds.Reg = "" }, "pyth regular-session"},
		{"missing label", func(c *Chain) { c.Assets[0].Label = "" }, "no label"},
		{"unknown multiplier", func(c *Chain) { c.Assets[0].Multiplier.Type = "bogus" }, "unknown multiplier"},
		{"fixed multiplier zero", func(c *Chain) {
			c.Assets[0].Multiplier = Multiplier{Type: MultiplierFixed, FixedValue: uint256.NewInt(0)}
		}, "non-zero"},
		{"ondoGM without sso", func(c *Chain) { c.SyntheticSharesOracle = common.Address{} }, "SyntheticSharesOracle"},
		{"duplicate asset", func(c *Chain) { c.Assets = append(c.Assets, c.Assets[0]) }, "duplicate"},
		{"no gas buffer", func(c *Chain) { c.GasBufferBps = 0 }, "gas buffer"},
		{"no confirm timeout", func(c *Chain) { c.ConfirmTimeout = 0 }, "confirm timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ch := validChain()
			tt.mutate(&ch)
			err := ch.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantMsg)
		})
	}
}

func devBSCConfig() *config.Config {
	c := config.DefaultConfig()
	c.Chain = "bsc"
	return &c
}

func TestResolveDevBSC(t *testing.T) {
	ch, err := Resolve(devBSCConfig())
	require.NoError(t, err)
	assert.Equal(t, uint64(56), ch.ChainID)
	assert.Len(t, ch.Assets, 37)
	assert.NotEqual(t, common.Address{}, ch.OracleAddress)
}

func TestResolveUnknownChain(t *testing.T) {
	c := devBSCConfig()
	c.Chain = "dogechain"
	_, err := Resolve(c)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dogechain")
}

func TestResolveOracleOverride(t *testing.T) {
	c := devBSCConfig()
	c.OracleAddress = "0x000000000000000000000000000000000000bEEF"
	ch, err := Resolve(c)
	require.NoError(t, err)
	assert.Equal(t, common.HexToAddress("0x000000000000000000000000000000000000bEEF"), ch.OracleAddress)

	c.OracleAddress = "not-an-address"
	_, err = Resolve(c)
	require.Error(t, err)
}

func manifestFile(t *testing.T, chainID int, oracle string) string {
	p := filepath.Join(t.TempDir(), "m.json")
	body := fmt.Sprintf(`{"chainId": %d, "oracle": {"address": %q}}`, chainID, oracle)
	require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
	return p
}

func TestResolveManifest(t *testing.T) {
	const oracle = "0x9F9C71aDf39Fa22d588011e8f664A6Cefb7Cd3A2"
	nochain := validChain() // chain id 31337, no compiled oracle
	nochain.OracleAddress = common.Address{}
	Dev["testchain"] = nochain
	t.Cleanup(func() { delete(Dev, "testchain") })
	withManifest := func(manifest string) *config.Config {
		c := config.DefaultConfig()
		c.Chain, c.Manifest = "testchain", manifest
		return &c
	}

	ch, err := Resolve(withManifest(manifestFile(t, 31337, oracle)))
	require.NoError(t, err)
	assert.Equal(t, common.HexToAddress(oracle), ch.OracleAddress, "oracle from the manifest")
	require.NotNil(t, ch.Manifest)

	_, err = Resolve(withManifest(manifestFile(t, 42161, oracle)))
	require.ErrorContains(t, err, "manifest chain id 42161, chain testchain has 31337", "a manifest for another chain is refused")

	_, err = Resolve(withManifest(filepath.Join(t.TempDir(), "missing.json")))
	require.Error(t, err, "an unreadable manifest is refused")

	c := withManifest(manifestFile(t, 31337, oracle))
	c.OracleAddress = "0x000000000000000000000000000000000000bEEF"
	_, err = Resolve(c)
	require.ErrorContains(t, err, "differs from manifest", "a conflicting POPPIE_ORACLE_ADDRESS is refused")

	c.OracleAddress = oracle
	ch, err = Resolve(c)
	require.NoError(t, err, "the same address is not a conflict")
	assert.Equal(t, common.HexToAddress(oracle), ch.OracleAddress)

	// A compiled-in address (BSC) the manifest disagrees with is refused too.
	b := devBSCConfig()
	b.Manifest = manifestFile(t, 56, oracle)
	_, err = Resolve(b)
	require.ErrorContains(t, err, "differs from manifest")
}

func TestResolveWithoutManifest(t *testing.T) {
	ch, err := Resolve(devBSCConfig())
	require.NoError(t, err)
	assert.Nil(t, ch.Manifest)
	assert.Equal(t, common.HexToAddress("0x8cCFe4A49614DE7F3204D436b254fC874De9AC76"), ch.OracleAddress, "compiled address kept")
}

func TestResolveProdBSC(t *testing.T) {
	c := devBSCConfig()
	c.Environment = "prod"
	ch, err := Resolve(c)
	require.NoError(t, err)
	assert.Equal(t, "bsc", ch.Name)
	assert.Len(t, ch.Assets, 37)
}

// TestCompiledRegistries is the CI gate for dev.go / prod.go / assets.go:
// every compiled-in chain must have structurally valid fields, and every
// defined asset must be fully valid. (Oracle address and asset lists may
// be empty pre-deployment; Resolve still requires them at runtime.)
func TestCompiledRegistries(t *testing.T) {
	require.NotEmpty(t, Registries["dev"], "dev registry must exist")
	for env, registry := range Registries {
		for name, ch := range registry {
			t.Run(env+"/"+name, func(t *testing.T) {
				assert.Equal(t, name, ch.Name)
				assert.NotZero(t, ch.ChainID, "chain id")
				assert.NotEmpty(t, ch.RPCURLSecretName, "rpc url secret name")
				assert.NotEqual(t, common.Address{}, ch.MulticallAddress, "multicall address")
				assert.NotZero(t, ch.GasBufferBps, "gas buffer")
				assert.NotZero(t, ch.GasLimitBufferBps, "gas limit buffer")
				assert.Positive(t, int64(ch.ConfirmTimeout), "confirm timeout")
				require.NotNil(t, ch.KeeperBalanceWarnWei, "keeper balance warn threshold")
				assert.False(t, ch.KeeperBalanceWarnWei.IsZero(), "keeper balance warn threshold")
				require.NoError(t, ch.validateAssets())
			})
		}
	}
}

func TestDevBSCAssetsComplete(t *testing.T) {
	// The 37 Ondo GM tokens ported from PoppieEulerBSC.
	assert.Len(t, BSCAssets, 37)
}

func TestCollectFeedIDs(t *testing.T) {
	assets := validChain().Assets
	ids := CollectFeedIDs(assets, []config.Session{config.SessionReg, config.SessionOn})
	assert.Len(t, ids, 2)
	ids = CollectFeedIDs(assets, []config.Session{config.SessionReg})
	assert.Len(t, ids, 1)
	// pre/post feeds absent: deduped out.
	ids = CollectFeedIDs(assets, config.AllSessions)
	assert.Len(t, ids, 2)
}

// A test-only issuer module exercises the registry: assembly from the
// chain's Issuers list, validation by type, and the listed-issuer rule.
func TestIssuerRegistry(t *testing.T) {
	const typ MultiplierType = "test-issuer"
	tok := common.HexToAddress("0x00000000000000000000000000000000000000c1")
	RegisterIssuer(IssuerDef{
		Name: "test-issuer", Type: typ,
		Assets: func(chain string) []Asset {
			if chain != "testchain" {
				return nil
			}
			return []Asset{{Label: "tX", Symbol: "tX", Ticker: "X", Address: tok, Token: tok,
				ChainlinkFeeds: ChainlinkSessionFeeds{Alt: "0x0008e64e9538dea4c50f9a8203d2c8993b6f3756da73cabafbb204637310c450"},
				Multiplier:     Multiplier{Type: typ}, PriceSource: PriceSourceChainlink}}
		},
		ValidateAsset: func(_ *Chain, a Asset) error {
			if a.Ticker == "" {
				return fmt.Errorf("needs ticker")
			}
			return nil
		},
	})
	ch := validChain()
	ch.Name, ch.Pipeline, ch.Issuers = "testchain", PipelineV2, []string{"test-issuer"}
	ch, err := Assemble(ch)
	require.NoError(t, err)
	require.Equal(t, "tX", ch.Assets[len(ch.Assets)-1].Symbol)
	require.NoError(t, ch.Validate(), "an Alt-only feed is enough")

	bad := ch
	bad.Assets = append([]Asset(nil), ch.Assets...)
	bad.Assets[len(bad.Assets)-1].Ticker = ""
	require.ErrorContains(t, bad.Validate(), "needs ticker")

	bad.Assets[len(bad.Assets)-1].Ticker = "X"
	bad.Issuers = nil
	require.ErrorContains(t, bad.Validate(), "not listed")

	bad.Issuers = []string{"test-issuer"}
	bad.Pipeline = PipelineV1
	bad.Assets[len(bad.Assets)-1].ChainlinkFeeds.Reg = bad.Assets[len(bad.Assets)-1].ChainlinkFeeds.Alt
	require.ErrorContains(t, bad.Validate(), "v2 pipeline")

	missing := validChain()
	missing.Issuers = []string{"nope"}
	_, err = Assemble(missing)
	require.ErrorContains(t, err, "not linked")
}
