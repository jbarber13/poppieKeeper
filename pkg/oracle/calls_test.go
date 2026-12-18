package oracle

import (
	"math/big"
	"strings"
	"testing"

	gethabi "github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ABI matching the current PoppieEulerOracle contract (post-cleanup).
const oracleABIJSON = `[
	{"type":"function","name":"keeperPushPrices","inputs":[
		{"name":"assets","type":"address[]"},
		{"name":"prices","type":"uint128[]"}
	],"outputs":[]},
	{"type":"function","name":"getAssetConfig","inputs":[
		{"name":"asset","type":"address"}
	],"outputs":[{"name":"","type":"tuple","components":[
		{"name":"configured","type":"bool"},
		{"name":"paused","type":"bool"},
		{"name":"circuitBreakerThreshold","type":"uint16"},
		{"name":"cumulativeDeviationCap","type":"uint16"},
		{"name":"lastPriceTimestamp","type":"uint40"},
		{"name":"anchorTimestamp","type":"uint40"},
		{"name":"lastPrice","type":"uint128"},
		{"name":"anchorPrice","type":"uint128"}
	]}]}
]`

func mustBig(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, 10)
	if !ok {
		panic("bad big int: " + s)
	}
	return v
}

func TestEncodePushPricesMatchesGeth(t *testing.T) {
	parsed, err := gethabi.JSON(strings.NewReader(oracleABIJSON))
	require.NoError(t, err)

	assets := []common.Address{
		common.HexToAddress("0x1111111111111111111111111111111111111111"),
		common.HexToAddress("0x2222222222222222222222222222222222222222"),
	}
	prices := []*uint256.Int{
		uint256.MustFromDecimal("193329629619000000000"),
		uint256.MustFromDecimal("175230000000000000000"),
	}
	bigPrices := []*big.Int{prices[0].ToBig(), prices[1].ToBig()}

	want, err := parsed.Pack("keeperPushPrices", assets, bigPrices)
	require.NoError(t, err)

	got := EncodePushPrices(assets, prices)
	assert.Equal(t, want, got, "ghost encoding must match go-ethereum reference encoding")
}

func TestDecodeAssetStateMatchesGeth(t *testing.T) {
	parsed, err := gethabi.JSON(strings.NewReader(oracleABIJSON))
	require.NoError(t, err)

	type gethAssetConfig struct {
		Configured              bool
		Paused                  bool
		CircuitBreakerThreshold uint16
		CumulativeDeviationCap  uint16
		LastPriceTimestamp      *big.Int
		AnchorTimestamp         *big.Int
		LastPrice               *big.Int
		AnchorPrice             *big.Int
	}
	in := gethAssetConfig{
		Configured:              true,
		Paused:                  false,
		CircuitBreakerThreshold: 500,
		CumulativeDeviationCap:  10000,
		LastPrice:               mustBig("175230000000000000000"),
		LastPriceTimestamp:      big.NewInt(1_770_000_000),
		AnchorPrice:             mustBig("170000000000000000000"),
		AnchorTimestamp:         big.NewInt(1_769_900_000),
	}
	data, err := parsed.Methods["getAssetConfig"].Outputs.Pack(in)
	require.NoError(t, err)

	state, err := decodeAssetState(data)
	require.NoError(t, err)
	assert.True(t, state.Configured)
	assert.Equal(t, uint64(500), state.CircuitBreakerThreshold)
	assert.Equal(t, uint64(10000), state.CumulativeDeviationCap)
	assert.Equal(t, in.LastPrice.String(), state.LastPrice.String())
	assert.Equal(t, uint64(1_770_000_000), state.LastPriceTimestamp)
	assert.Equal(t, in.AnchorPrice.String(), state.AnchorPrice.String())
	assert.Equal(t, uint64(1_769_900_000), state.AnchorTimestamp)
}

func TestDecodeAssetStateUnconfigured(t *testing.T) {
	// all-zero return (8 words: configured, paused, cb, cumCap, lastPrice, lastTs, anchorPrice, anchorTs)
	state, err := decodeAssetState(make([]byte, 8*32))
	require.NoError(t, err)
	assert.False(t, state.Configured)
	assert.Equal(t, 0, state.LastPrice.Sign())
	assert.Equal(t, 0, state.AnchorPrice.Sign())
}
