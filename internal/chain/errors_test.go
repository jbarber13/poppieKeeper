package chain

import (
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
)

func TestDecodeRevertBySelector(t *testing.T) {
	asset := common.HexToAddress("0x00000000000000000000000000000000000000a1")
	withAsset := func(name string, nums ...uint64) []byte {
		types := []abi.TypeName{abi.ADDRESS}
		b := new(abi.Builder).Address(asset)
		for _, n := range nums {
			types = append(types, abi.UINT256)
			b.Uint256(uint256.NewInt(n))
		}
		return b.Finish(abi.SIG(name, types...).SelectorB())
	}
	for _, tc := range []struct {
		data  []byte
		name  string
		asset common.Address
		args  []*big.Int
		text  string
	}{
		{withAsset("CircuitBreakerTriggered", 2500, 2000), "CircuitBreakerTriggered", asset, []*big.Int{big.NewInt(2500), big.NewInt(2000)},
			"execution reverted: CircuitBreakerTriggered(0x00000000000000000000000000000000000000A1, 2500, 2000)"},
		{withAsset("CumulativeDeviationExceeded", 3100, 3000), "CumulativeDeviationExceeded", asset, []*big.Int{big.NewInt(3100), big.NewInt(3000)}, ""},
		{withAsset("AssetNotConfigured"), "AssetNotConfigured", asset, nil, ""},
		{withAsset("AssetIsPaused"), "AssetIsPaused", asset, nil, ""},
		{withAsset("AssetAlreadyPaused"), "AssetAlreadyPaused", asset, nil, ""},
		{abi.SIG("OnlyKeeper").SelectorB(), "OnlyKeeper", common.Address{}, nil, "execution reverted: OnlyKeeper()"},
		{abi.SIG("PriceNotInitialized").SelectorB(), "PriceNotInitialized", common.Address{}, nil, ""},
		{new(abi.Builder).DString("nope").Finish(selErrorString[:]), "Error", common.Address{}, nil, `execution reverted: Error("nope")`},
		{new(abi.Builder).Uint256(uint256.NewInt(0x11)).Finish(selPanic[:]), "Panic", common.Address{}, []*big.Int{big.NewInt(0x11)}, ""},
		// Negative: unknown selector, no data, truncated arguments.
		{[]byte{0xde, 0xad, 0xbe, 0xef, 1}, "", common.Address{}, nil, "execution reverted: unknown error 0xdeadbeef"},
		{nil, "", common.Address{}, nil, "execution reverted"},
		{withAsset("CircuitBreakerTriggered", 2500, 2000)[:4+32+16], "", common.Address{}, nil, ""},
	} {
		e := DecodeRevert(tc.data)
		require.Equal(t, tc.name, e.Name, "%x", tc.data)
		require.Equal(t, tc.asset, e.Asset, tc.name)
		require.Equal(t, tc.args, e.Args, tc.name)
		require.Equal(t, tc.asset != common.Address{}, e.HasAsset())
		if tc.text != "" {
			require.Equal(t, tc.text, e.Error())
		}
	}
}

// rpcErr is a JSON-RPC error as go-ethereum's client returns it.
type rpcErr struct {
	code int
	msg  string
	data any
}

func (e rpcErr) Error() string  { return e.msg }
func (e rpcErr) ErrorCode() int { return e.code }
func (e rpcErr) ErrorData() any { return e.data }

func TestRevertOfRPCError(t *testing.T) {
	data := new(abi.Builder).Address(assetB).Finish(abi.SIG("AssetIsPaused", abi.ADDRESS).SelectorB())
	rev := revertOf(fmt.Errorf("wrapped: %w", rpcErr{3, "execution reverted", hexutil.Encode(data)}))
	require.NotNil(t, rev)
	require.Equal(t, "AssetIsPaused", rev.Name)
	require.Equal(t, assetB, rev.Asset)

	rev = revertOf(rpcErr{-32000, "execution reverted", nil})
	require.NotNil(t, rev)
	require.Empty(t, rev.Name)

	require.Nil(t, revertOf(rpcErr{-32000, "insufficient funds for gas * price + value", nil}))
	require.Nil(t, revertOf(errors.New("rpc: timeout")))
}
