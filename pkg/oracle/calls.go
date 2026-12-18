// Package oracle reads from and writes to the PoppieEulerOracle contract.
package oracle

import (
	"github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"
	"go.uber.org/fx"
)

// Module provides the Reader and Writer.
var Module = fx.Module("oracle",
	fx.Provide(NewReader),
	fx.Provide(NewWriter),
)

// Function signatures on PoppieEulerOracle.
var (
	sigKeeperPushPrices = abi.SIG("keeperPushPrices", abi.SLICE(abi.ADDRESS), abi.SLICE(abi.UINT128))
	sigPauseAssets      = abi.SIG("pauseAssets", abi.SLICE(abi.ADDRESS))
	sigGetAssetConfig   = abi.SIG("getAssetConfig", abi.ADDRESS)
	sigMaxPriceAge      = abi.SIG("maxPriceAge")
	sigAnchorWindow     = abi.SIG("anchorWindow")
	sigKeeper           = abi.SIG("keeper")
)

// AssetState mirrors the contract's packed AssetConfig struct:
//
//	struct AssetConfig {
//	    bool configured;                  // 1 byte
//	    bool paused;                      // 1 byte
//	    uint16 circuitBreakerThreshold;   // bps
//	    uint16 cumulativeDeviationCap;    // bps
//	    uint40 lastPriceTimestamp;
//	    uint40 anchorTimestamp;
//	    uint128 lastPrice;               // 18 decimals; 0 = uninitialized/paused
//	    uint128 anchorPrice;             // cumulative check reference
//	}
//
// ABI-encoded as 8 words (each field padded to 32 bytes).
type AssetState struct {
	Configured              bool
	Paused                  bool
	CircuitBreakerThreshold uint64 // uint16 on-chain, fits in uint64
	CumulativeDeviationCap  uint64
	LastPriceTimestamp      uint64
	AnchorTimestamp         uint64
	LastPrice               *uint256.Int // uint128 on-chain, read as uint256
	AnchorPrice             *uint256.Int
}

// decodeAssetState decodes a getAssetConfig return blob.
func decodeAssetState(data []byte) (AssetState, error) {
	d := abi.NewDecoder(data)
	var s AssetState
	var err error

	// bool configured
	if s.Configured, err = d.Bool(); err != nil {
		return s, err
	}
	// bool paused
	if s.Paused, err = d.Bool(); err != nil {
		return s, err
	}
	// uint16 circuitBreakerThreshold (ABI-padded to 32 bytes)
	cb, err := d.Uint256()
	if err != nil {
		return s, err
	}
	s.CircuitBreakerThreshold = cb.Uint64()
	// uint16 cumulativeDeviationCap
	cc, err := d.Uint256()
	if err != nil {
		return s, err
	}
	s.CumulativeDeviationCap = cc.Uint64()
	// uint40 lastPriceTimestamp
	lts, err := d.Uint256()
	if err != nil {
		return s, err
	}
	s.LastPriceTimestamp = lts.Uint64()
	// uint40 anchorTimestamp
	ats, err := d.Uint256()
	if err != nil {
		return s, err
	}
	s.AnchorTimestamp = ats.Uint64()
	// uint128 lastPrice
	if s.LastPrice, err = d.Uint256(); err != nil {
		return s, err
	}
	// uint128 anchorPrice
	if s.AnchorPrice, err = d.Uint256(); err != nil {
		return s, err
	}

	return s, nil
}
