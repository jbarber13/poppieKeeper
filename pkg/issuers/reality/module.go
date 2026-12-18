// Package reality is the Reality (Bitget) rToken issuer module: the asset
// list per chain (generated, coverage-only), the on-chain reader, the action
// registry watcher, the split gate and the keeper issuer. It is
// self-contained: pkg/pushv2 only sees it through pkg/issuer.
//
// The rToken is the oracle base (no wrapper, RE-1): price = underlying
// equity (Chainlink Data Streams) x uiMultiplier() / 1e18. Chainlink has no
// rToken feeds (RE-11).
package reality

import (
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/issuer"
)

// Name is the module name chains list in Chain.Issuers.
const Name = "reality"

// Type is the multiplier type of every Reality asset.
const Type chains.MultiplierType = "reality"

// Deployment is Reality's shared contracts on a chain (poppieOracle
// docs/issuerResearch/Reality.md, reference addresses).
type Deployment struct {
	// Registry is the action registry every rToken must point at.
	Registry common.Address
	// Beacon serves every rToken; Implementation is the reviewed
	// implementation it must return (any other halts every rToken).
	Beacon         common.Address
	Implementation common.Address
	// StartBlock: where the registry scan starts with no keeper state
	// (0: head minus the scan lookback). Dev override:
	// POPPIE_DEV_REALITY_START_BLOCK.
	StartBlock uint64
}

// ArbitrumDeployment is Reality on Arbitrum One. Implementation is the one
// live since 2026-10-17 (RE-1), verified as RWAToken since 2026-12-10
// (RE-20); the beacon is unverified, so an upgrade to anything else halts
// every rToken until reviewed.
var ArbitrumDeployment = Deployment{
	Registry:       common.HexToAddress("0xd01f8AA971A3f4d13d52299bDD30225B1D7F40F1"),
	Beacon:         common.HexToAddress("0x9a570740FaF9C77255e389a7BcCB7D460A5f4948"),
	Implementation: common.HexToAddress("0x752C8073033046898aF127b3C78210E0D6e6C764"),
}

// Deployments maps chain names to Reality's contracts there.
var Deployments = map[string]Deployment{"arbitrum": ArbitrumDeployment}

// AssetsByChain is the compiled-in asset list per chain (arbitrum_gen.go).
var AssetsByChain = map[string][]chains.Asset{"arbitrum": ArbitrumAssets}

// NewAsset builds a Reality rToken asset: the token is the priced and
// escrowed asset; the multiplier is its uiMultiplier().
func NewAsset(symbol, ticker string, token common.Address, feeds chains.ChainlinkSessionFeeds) chains.Asset {
	return chains.Asset{
		Label:          symbol,
		Symbol:         symbol,
		Ticker:         ticker,
		Address:        token,
		Token:          token,
		ChainlinkFeeds: feeds,
		Multiplier:     chains.Multiplier{Type: Type},
		PriceSource:    chains.PriceSourceChainlink,
	}
}

// asset is the generated-list shorthand: session feeds (v11) and the
// all-hours feed (v8); any may be empty.
func asset(symbol, ticker string, token common.Address, reg, ext, on, alt string) chains.Asset {
	return NewAsset(symbol, ticker, token, chains.ChainlinkSessionFeeds{Reg: reg, Ext: ext, On: on, Alt: alt})
}

func init() {
	chains.RegisterIssuer(chains.IssuerDef{
		Name:          Name,
		Type:          Type,
		Assets:        func(chain string) []chains.Asset { return append([]chains.Asset(nil), AssetsByChain[chain]...) },
		ValidateAsset: validateAsset,
		DevOverrides:  devOverrides,
	})
	issuer.Register(issuer.Module{Name: Name, New: newFromDeps})
}

func validateAsset(ch *chains.Chain, a chains.Asset) error {
	if a.Symbol == "" || a.Ticker == "" {
		return fmt.Errorf("reality asset requires symbol and ticker")
	}
	if a.Token != (common.Address{}) && a.Token != a.Address {
		return fmt.Errorf("reality token %s must be the priced address %s (the rToken is the oracle base)", a.Token, a.Address)
	}
	d, ok := Deployments[ch.Name]
	if !ok || d.Registry == (common.Address{}) || d.Beacon == (common.Address{}) || d.Implementation == (common.Address{}) {
		return fmt.Errorf("reality has no registry, beacon and implementation for chain %s", ch.Name)
	}
	return nil
}

// devOverrides applies POPPIE_DEV_REALITY_ASSETS: rTokens created on a
// rehearsal fork (SYMBOL:TICKER:ADDRESS,...), feeds copied from the
// compiled-in Reality asset with the same ticker. The start-block override
// is read by the issuer (newFromDeps).
func devOverrides(c *config.Config, ch *chains.Chain) error {
	if c.DevRealityAssets == "" {
		return nil
	}
	assets := append([]chains.Asset(nil), ch.Assets...)
	for _, spec := range strings.Split(c.DevRealityAssets, ",") {
		parts := strings.Split(strings.TrimSpace(spec), ":")
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || !common.IsHexAddress(parts[2]) {
			return fmt.Errorf("POPPIE_DEV_REALITY_ASSETS entry %q: want SYMBOL:TICKER:ADDRESS", spec)
		}
		var feeds chains.ChainlinkSessionFeeds
		for _, a := range AssetsByChain[ch.Name] {
			if a.Ticker == parts[1] {
				feeds = a.ChainlinkFeeds
				break
			}
		}
		if len(feeds.AllFeedIDs()) == 0 {
			return fmt.Errorf("POPPIE_DEV_REALITY_ASSETS entry %q: no compiled-in Reality asset with ticker %s to copy feeds from", spec, parts[1])
		}
		addr := common.HexToAddress(parts[2])
		for _, a := range assets {
			if a.Address == addr || a.Symbol == parts[0] {
				return fmt.Errorf("POPPIE_DEV_REALITY_ASSETS entry %q duplicates %s", spec, a.Symbol)
			}
		}
		assets = append(assets, NewAsset(parts[0], parts[1], addr, feeds))
	}
	ch.Assets = assets
	return nil
}
