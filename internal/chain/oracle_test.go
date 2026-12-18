package chain

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
)

func configWords(w ...*uint256.Int) []byte {
	b := new(abi.Builder)
	for _, v := range w {
		b.Uint256(v)
	}
	return b.Finish()
}

func TestDecodeAssetConfig(t *testing.T) {
	good := []*uint256.Int{u(1), u(0), u(2000), u(3000), u(1_700_000_000), u(1_699_999_000), e18(101), e18(100), u(0)}
	c, err := DecodeAssetConfig(configWords(good...))
	require.NoError(t, err)
	require.True(t, c.Configured)
	require.False(t, c.Paused)
	require.EqualValues(t, 2000, c.BreakerBps)
	require.EqualValues(t, 3000, c.CumulativeCapBps)
	require.EqualValues(t, 1_700_000_000, c.LastPriceTime)
	require.EqualValues(t, 1_699_999_000, c.AnchorTime)
	require.Equal(t, e18(101), c.LastPrice)
	require.Equal(t, e18(100), c.AnchorPrice)

	_, err = DecodeAssetConfig(configWords(good[:7]...))
	require.ErrorContains(t, err, "want at least 256")
	for i, bad := range map[int]*uint256.Int{0: u(2), 1: u(7), 2: u(0x10000), 5: u(1 << 40), 6: new(uint256.Int).Lsh(u(1), 128)} {
		w := append([]*uint256.Int(nil), good...)
		w[i] = bad
		_, err := DecodeAssetConfig(configWords(w...))
		require.ErrorContains(t, err, "out of range", "word %d", i)
	}
}

func TestDecodeSequencer(t *testing.T) {
	at := time.Unix(1_700_000_000, 0).UTC()
	s, err := decodeSequencer(configWords(u(1), u(0), u(uint64(at.Unix())), u(0), u(1)))
	require.NoError(t, err)
	require.False(t, s.Down)
	require.Equal(t, at, s.StartedAt)
	s, err = decodeSequencer(configWords(u(1), u(1), u(0), u(0), u(1)))
	require.NoError(t, err)
	require.True(t, s.Down)
	require.True(t, s.StartedAt.IsZero(), "round not started")
	_, err = decodeSequencer(configWords(u(1), u(0)))
	require.Error(t, err)
}

func TestDecodeEvent(t *testing.T) {
	oracle := common.HexToAddress("0x9F9C71aDf39Fa22d588011e8f664A6Cefb7Cd3A2")
	forced := types.Log{Address: oracle, Topics: []common.Hash{TopicAdminPriceForced, common.BytesToHash(assetA.Bytes())},
		Data: configWords(e18(42))}
	e, ok := DecodeEvent(oracle, forced)
	require.True(t, ok)
	require.Equal(t, "AdminPriceForced", e.Name)
	require.Equal(t, assetA, e.Asset)
	require.Equal(t, e18(42).ToBig(), e.Price)

	upd := types.Log{Address: oracle, Topics: []common.Hash{TopicPriceUpdated, common.BytesToHash(assetB.Bytes())},
		Data: configWords(e18(1), e18(2), u(5))}
	e, ok = DecodeEvent(oracle, upd)
	require.True(t, ok)
	require.Equal(t, assetB, e.Asset)
	require.Equal(t, e18(2).ToBig(), e.Price, "the new price")

	keeper := types.Log{Address: oracle, Topics: []common.Hash{TopicKeeperUpdated, {1}, {2}}}
	e, ok = DecodeEvent(oracle, keeper)
	require.True(t, ok)
	require.Equal(t, "KeeperUpdated", e.Name)
	require.Equal(t, common.Address{}, e.Asset)

	// Negative: another emitter, a removed log, an unknown topic, bad shapes.
	other := forced
	other.Address = assetA
	removed := forced
	removed.Removed = true
	short := forced
	short.Data = nil
	noAsset := forced
	noAsset.Topics = forced.Topics[:1]
	for name, l := range map[string]types.Log{"emitter": other, "removed": removed, "data": short, "topics": noAsset,
		"unknown": {Address: oracle, Topics: []common.Hash{{9}}}, "anonymous": {Address: oracle}} {
		_, ok := DecodeEvent(oracle, l)
		require.False(t, ok, name)
	}
}

func TestEncodeWrites(t *testing.T) {
	data, err := EncodePushPrices([]common.Address{assetA, assetB}, []*uint256.Int{e18(1), e18(2)})
	require.NoError(t, err)
	require.Equal(t, sigPushPrices.Fn(), data[:4])
	// head (2 offsets) + 2 x (length + 2 words)
	require.Len(t, data, 4+32*2+2*32*3)
	require.Equal(t, new(big.Int).SetBytes(data[4+32*7:4+32*8]), e18(2).ToBig())

	for name, prices := range map[string][]*uint256.Int{
		"length":  {e18(1)},
		"zero":    {e18(1), u(0)},
		"uint128": {e18(1), new(uint256.Int).Lsh(u(1), 128)},
		"nil":     {e18(1), nil},
	} {
		_, err := EncodePushPrices([]common.Address{assetA, assetB}, prices)
		require.Error(t, err, name)
	}
	_, err = EncodePushPrices(nil, nil)
	require.Error(t, err)

	data, err = EncodePauseAssets([]common.Address{assetA})
	require.NoError(t, err)
	require.Equal(t, sigPauseAssets.Fn(), data[:4])
	_, err = EncodePauseAssets(nil)
	require.Error(t, err)
}
