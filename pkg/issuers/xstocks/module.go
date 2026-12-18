// Package xstocks is the xStocks (Backed) issuer module: the generated
// Arbitrum asset list, the wrapper/token reader, Backed's API client, the
// multiplier gate and the keeper issuer. Parked: no chain lists it today
// (Reality only, D10); list "xstocks" in a chain's Issuers to price these.
//
// The V2 wrapper is the oracle base; price = equity x convertToAssets(1e18).
package xstocks

import (
	"fmt"

	"github.com/ethereum/go-ethereum/common"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/issuer"
)

// Name is the module name chains list in Chain.Issuers.
const Name = "xstocks"

// Type is the multiplier type of every xStocks asset: the token multiplier
// read on-chain at the push block (V2 wrapper convertToAssets(1e18)),
// cross-checked against Backed's multiplier API.
const Type chains.MultiplierType = "xstocks"

// AssetsByChain is the compiled-in asset list per chain (arbitrum_gen.go).
var AssetsByChain = map[string][]chains.Asset{"arbitrum": ArbitrumAssets}

// xs builds an xStocks asset: the priced and escrowed asset is the V2
// wrapper; the multiplier comes from the token behind it.
func xs(symbol, ticker string, wrapper, token common.Address, feeds chains.ChainlinkSessionFeeds) chains.Asset {
	return chains.Asset{
		Label:          symbol,
		Symbol:         symbol,
		Ticker:         ticker,
		Address:        wrapper,
		Token:          token,
		ChainlinkFeeds: feeds,
		Multiplier:     chains.Multiplier{Type: Type},
		PriceSource:    chains.PriceSourceChainlink,
	}
}

func cl(reg, ext, on string) chains.ChainlinkSessionFeeds {
	return chains.ChainlinkSessionFeeds{Reg: reg, Ext: ext, On: on}
}

func init() {
	chains.RegisterIssuer(chains.IssuerDef{
		Name:   Name,
		Type:   Type,
		Assets: func(chain string) []chains.Asset { return append([]chains.Asset(nil), AssetsByChain[chain]...) },
		ValidateAsset: func(_ *chains.Chain, a chains.Asset) error {
			if a.Token == (common.Address{}) || a.Symbol == "" || a.Ticker == "" {
				return fmt.Errorf("xstocks asset requires token, symbol and ticker")
			}
			return nil
		},
	})
	issuer.Register(issuer.Module{Name: Name, New: newFromDeps})
}

// newFromDeps builds the issuer with Backed's API from config
// (POPPIE_XSTOCKS_API_URL, POPPIE_XSTOCKS_NETWORK).
func newFromDeps(d issuer.Deps) (issuer.Issuer, error) {
	conc := 4
	if d.Cfg != nil && d.Cfg.FetchConcurrency > 0 {
		conc = d.Cfg.FetchConcurrency
	}
	var url, network string
	if d.Cfg != nil {
		url, network = d.Cfg.XStocksAPIURL, d.Cfg.XStocksNetwork
	}
	return &Issuer{Log: d.Log, Reader: NewReader(d.Client, d.Chain.MulticallAddress), API: NewAPI(url, network),
		Calendar: d.Calendar, Cfg: DefaultMultiplierConfig(), FetchConcurrency: conc}, nil
}
