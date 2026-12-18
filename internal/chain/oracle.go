package chain

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gfx-labs/ghost/abi"
	"github.com/gfx-labs/ghost/utility/multicall"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/internal/decide"
	"github.com/oku-trade/poppie/internal/issuer"
	"github.com/oku-trade/poppie/internal/profile"
)

var (
	sigPushPrices      = abi.SIG("keeperPushPrices", abi.SLICE(abi.ADDRESS), abi.SLICE(abi.UINT128))
	sigPauseAssets     = abi.SIG("pauseAssets", abi.SLICE(abi.ADDRESS))
	sigGetAssetConfig  = abi.SIG("getAssetConfig", abi.ADDRESS)
	sigAnchorWindow    = abi.SIG("anchorWindow")
	sigKeeper          = abi.SIG("keeper")
	sigLatestRoundData = abi.SIG("latestRoundData")
)

// Oracle event topics.
var (
	TopicPriceUpdated          = crypto.Keccak256Hash([]byte("PriceUpdated(address,uint128,uint128,uint40)"))
	TopicAdminPriceForced      = crypto.Keccak256Hash([]byte("AdminPriceForced(address,uint128)"))
	TopicAssetPaused           = crypto.Keccak256Hash([]byte("AssetPaused(address)"))
	TopicAssetUnpaused         = crypto.Keccak256Hash([]byte("AssetUnpaused(address)"))
	TopicAssetThresholds       = crypto.Keccak256Hash([]byte("AssetThresholdsUpdated(address,uint16,uint16)"))
	TopicKeeperUpdated         = crypto.Keccak256Hash([]byte("KeeperUpdated(address,address)"))
	TopicAdminTransferStarted  = crypto.Keccak256Hash([]byte("AdminTransferStarted(address,address)"))
	TopicAdminTransferred      = crypto.Keccak256Hash([]byte("AdminTransferred(address,address)"))
	TopicMaxPriceAgeUpdated    = crypto.Keccak256Hash([]byte("MaxPriceAgeUpdated(uint256,uint256)"))
	TopicAnchorWindowUpdated   = crypto.Keccak256Hash([]byte("AnchorWindowUpdated(uint256,uint256)"))
	TopicAssetMaxPriceAgeUpdtd = crypto.Keccak256Hash([]byte("AssetMaxPriceAgeUpdated(address,uint40,uint40)"))
)

// oracleEvents names the events the follower watches (not the per-push ones).
var oracleEvents = map[common.Hash]string{
	TopicAdminPriceForced:      "AdminPriceForced",
	TopicAssetPaused:           "AssetPaused",
	TopicAssetUnpaused:         "AssetUnpaused",
	TopicAssetThresholds:       "AssetThresholdsUpdated",
	TopicKeeperUpdated:         "KeeperUpdated",
	TopicAdminTransferStarted:  "AdminTransferStarted",
	TopicAdminTransferred:      "AdminTransferred",
	TopicMaxPriceAgeUpdated:    "MaxPriceAgeUpdated",
	TopicAnchorWindowUpdated:   "AnchorWindowUpdated",
	TopicAssetMaxPriceAgeUpdtd: "AssetMaxPriceAgeUpdated",
}

// Oracle is the PoppieEulerOracle binding.
type Oracle struct {
	c         *Client
	addr      common.Address
	sequencer common.Address
}

// NewOracle binds the profile's oracle and sequencer feed.
func NewOracle(c *Client, p *profile.Profile) *Oracle {
	return &Oracle{c: c, addr: p.Oracle, sequencer: p.SequencerFeed}
}

// Address is the oracle address.
func (o *Oracle) Address() common.Address { return o.addr }

// Filter is the oracle events the follower watches.
func (o *Oracle) Filter() issuer.Filter {
	f := issuer.Filter{Addresses: []common.Address{o.addr}}
	for t := range oracleEvents {
		f.Topics = append(f.Topics, t)
	}
	return f
}

// Reads is the oracle-side input of one cycle, all at one pinned block.
type Reads struct {
	Keeper       common.Address
	AnchorWindow uint64
	Assets       map[common.Address]decide.OracleAsset
	Sequencer    decide.Sequencer
	Balance      *big.Int // signer balance
}

// Read reads keeper(), anchorWindow(), the sequencer feed, every asset's
// config and signer's balance at b.
func (o *Oracle) Read(ctx context.Context, b issuer.Block, signer common.Address, assets []common.Address) (Reads, error) {
	calls := []multicall.Call3{
		{Target: o.addr, AllowFailure: true, Data: sigKeeper.Fn()},
		{Target: o.addr, AllowFailure: true, Data: sigAnchorWindow.Fn()},
		{Target: o.sequencer, AllowFailure: true, Data: sigLatestRoundData.Fn()},
	}
	res, err := o.c.Aggregate(ctx, append(calls, configCalls(o.addr, assets)...), b)
	if err != nil {
		return Reads{}, err
	}
	var r Reads
	for i, name := range []string{"keeper()", "anchorWindow()", "sequencer latestRoundData()"} {
		if !res[i].Success {
			return Reads{}, fmt.Errorf("oracle read at block %d: %s reverted", b.Number, name)
		}
	}
	d := abi.NewDecoder(res[0].Data)
	if r.Keeper, err = d.Address(); err != nil {
		return Reads{}, fmt.Errorf("decode keeper(): %w", err)
	}
	w, err := abi.NewDecoder(res[1].Data).Uint256()
	if err != nil {
		return Reads{}, fmt.Errorf("decode anchorWindow(): %w", err)
	}
	r.AnchorWindow = w.Uint64()
	if r.Sequencer, err = decodeSequencer(res[2].Data); err != nil {
		return Reads{}, err
	}
	if r.Assets, err = decodeConfigs(assets, res[3:]); err != nil {
		return Reads{}, err
	}
	if r.Balance, err = o.c.BalanceAt(ctx, signer, b.Hash); err != nil {
		return Reads{}, err
	}
	return r, nil
}

// Configs reads getAssetConfig for assets at b (D21 reads the asset at the
// AdminPriceForced block).
func (o *Oracle) Configs(ctx context.Context, b issuer.Block, assets []common.Address) (map[common.Address]decide.OracleAsset, error) {
	res, err := o.c.Aggregate(ctx, configCalls(o.addr, assets), b)
	if err != nil {
		return nil, err
	}
	return decodeConfigs(assets, res)
}

// Sequencer reads the sequencer uptime feed at b.
func (o *Oracle) Sequencer(ctx context.Context, b issuer.Block) (decide.Sequencer, error) {
	raw, err := o.c.CallAt(ctx, ethereum.CallMsg{To: &o.sequencer, Data: sigLatestRoundData.Fn()}, b.Hash)
	if err != nil {
		return decide.Sequencer{}, fmt.Errorf("sequencer feed at block %d: %w", b.Number, err)
	}
	return decodeSequencer(raw)
}

// HasCode fails unless the oracle has code at b.
func (o *Oracle) HasCode(ctx context.Context, b issuer.Block) error {
	code, err := o.c.CodeAt(ctx, o.addr, b.Hash)
	if err != nil {
		return err
	}
	if len(code) == 0 {
		return fmt.Errorf("oracle %s has no code at block %d", o.addr.Hex(), b.Number)
	}
	return nil
}

func configCalls(oracle common.Address, assets []common.Address) []multicall.Call3 {
	out := make([]multicall.Call3, len(assets))
	for i, a := range assets {
		out[i] = multicall.Call3{Target: oracle, AllowFailure: true, Data: new(abi.Builder).Address(a).Finish(sigGetAssetConfig.Fn())}
	}
	return out
}

func decodeConfigs(assets []common.Address, res []*multicall.CallResult) (map[common.Address]decide.OracleAsset, error) {
	out := make(map[common.Address]decide.OracleAsset, len(assets))
	for i, a := range assets {
		if !res[i].Success {
			return nil, fmt.Errorf("getAssetConfig(%s) reverted", a.Hex())
		}
		c, err := DecodeAssetConfig(res[i].Data)
		if err != nil {
			return nil, fmt.Errorf("getAssetConfig(%s): %w", a.Hex(), err)
		}
		out[a] = c
	}
	return out, nil
}

// DecodeAssetConfig decodes getAssetConfig's AssetConfig (configured,
// paused, breaker, cumulative cap, last price time, anchor time, last price,
// anchor price, per-asset max age; the last is not used).
func DecodeAssetConfig(data []byte) (decide.OracleAsset, error) {
	var c decide.OracleAsset
	if len(data) < 8*32 {
		return c, fmt.Errorf("asset config is %d bytes, want at least %d", len(data), 8*32)
	}
	w := make([]*uint256.Int, 8)
	d := abi.NewDecoder(data)
	for i := range w {
		v, err := d.Uint256()
		if err != nil {
			return c, err
		}
		w[i] = v
	}
	for i, max := range []uint64{1, 1, 0xffff, 0xffff, 1<<40 - 1, 1<<40 - 1} {
		if !w[i].IsUint64() || w[i].Uint64() > max {
			return c, fmt.Errorf("asset config word %d out of range", i)
		}
	}
	for _, i := range []int{6, 7} {
		if w[i].BitLen() > 128 {
			return c, fmt.Errorf("asset config word %d out of range", i)
		}
	}
	c.Configured, c.Paused = w[0].Uint64() == 1, w[1].Uint64() == 1
	c.BreakerBps, c.CumulativeCapBps = w[2].Uint64(), w[3].Uint64()
	c.LastPriceTime, c.AnchorTime = w[4].Uint64(), w[5].Uint64()
	c.LastPrice, c.AnchorPrice = w[6], w[7]
	return c, nil
}

// decodeSequencer decodes latestRoundData (roundId, answer, startedAt,
// updatedAt, answeredInRound): a non-zero answer is down.
func decodeSequencer(data []byte) (decide.Sequencer, error) {
	d := abi.NewDecoder(data)
	var w [3]*uint256.Int
	for i := range w {
		v, err := d.Uint256()
		if err != nil {
			return decide.Sequencer{}, fmt.Errorf("decode sequencer feed: %w", err)
		}
		w[i] = v
	}
	s := decide.Sequencer{Down: !w[1].IsZero()}
	if !w[2].IsUint64() || w[2].Uint64() > 1<<40 {
		return s, fmt.Errorf("sequencer feed startedAt out of range")
	}
	if t := w[2].Uint64(); t != 0 {
		s.StartedAt = time.Unix(int64(t), 0).UTC()
	}
	return s, nil
}

// EncodePushPrices is keeperPushPrices(assets, prices) calldata. Prices must
// fit in uint128.
func EncodePushPrices(assets []common.Address, prices []*uint256.Int) ([]byte, error) {
	if len(assets) == 0 || len(assets) != len(prices) {
		return nil, fmt.Errorf("push: %d assets, %d prices", len(assets), len(prices))
	}
	b := new(abi.Builder)
	arr := b.EnterDynamicArray()
	for _, a := range assets {
		arr.Address(a)
	}
	arr.Exit()
	arr = b.EnterDynamicArray()
	for i, p := range prices {
		if p == nil || p.IsZero() || p.BitLen() > 128 {
			return nil, fmt.Errorf("push: price for %s is zero or exceeds uint128", assets[i].Hex())
		}
		arr.Uint256(p)
	}
	arr.Exit()
	return b.Finish(sigPushPrices.Fn()), nil
}

// EncodePauseAssets is pauseAssets(assets) calldata.
func EncodePauseAssets(assets []common.Address) ([]byte, error) {
	if len(assets) == 0 {
		return nil, fmt.Errorf("pause: no assets")
	}
	b := new(abi.Builder)
	arr := b.EnterDynamicArray()
	for _, a := range assets {
		arr.Address(a)
	}
	arr.Exit()
	return b.Finish(sigPauseAssets.Fn()), nil
}

// Event is one decoded oracle log.
type Event struct {
	Name  string
	Asset common.Address // zero when the event has none
	Price *big.Int       // AdminPriceForced, PriceUpdated (new price)
	Log   types.Log
}

// DecodeEvent decodes a log emitted by the oracle at addr. ok is false for
// other emitters, unknown topics and removed logs.
func DecodeEvent(addr common.Address, l types.Log) (Event, bool) {
	if l.Removed || l.Address != addr || len(l.Topics) == 0 {
		return Event{}, false
	}
	e := Event{Log: l}
	switch t := l.Topics[0]; t {
	case TopicPriceUpdated:
		e.Name = "PriceUpdated"
		if len(l.Data) != 3*32 {
			return Event{}, false
		}
		e.Price = new(big.Int).SetBytes(l.Data[32:64])
	case TopicAdminPriceForced:
		e.Name = "AdminPriceForced"
		if len(l.Data) != 32 {
			return Event{}, false
		}
		e.Price = new(big.Int).SetBytes(l.Data)
	default:
		name, ok := oracleEvents[t]
		if !ok {
			return Event{}, false
		}
		e.Name = name
	}
	switch l.Topics[0] {
	case TopicPriceUpdated, TopicAdminPriceForced, TopicAssetPaused, TopicAssetUnpaused, TopicAssetThresholds, TopicAssetMaxPriceAgeUpdtd:
		if len(l.Topics) != 2 {
			return Event{}, false
		}
		e.Asset = common.BytesToAddress(l.Topics[1].Bytes())
	}
	return e, true
}
