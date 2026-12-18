package oracle

import (
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gfx-labs/ghost/abi"
	"github.com/gfx-labs/ghost/utility/multicall"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/perrors"
)

// Reader reads PoppieEulerOracleV2 state.
type Reader struct {
	client    evm.Client
	oracle    common.Address
	multicall common.Address
	log       *slog.Logger
}

// NewReader constructs a Reader for the given chain.
func NewReader(log *slog.Logger, chain chains.Chain, client evm.Client) *Reader {
	return &Reader{
		client:    client,
		oracle:    chain.OracleAddress,
		multicall: chain.MulticallAddress,
		log:       log.With(slog.String("component", "oracle_reader")),
	}
}

// GetAssetStates batch-reads getAssetConfig for every asset via Multicall3.
func (r *Reader) GetAssetStates(ctx context.Context, assets []common.Address) (map[common.Address]AssetState, error) {
	return r.GetAssetStatesAt(ctx, assets, nil)
}

// GetAssetStatesAt is GetAssetStates at a given block (nil = latest).
func (r *Reader) GetAssetStatesAt(ctx context.Context, assets []common.Address, block *big.Int) (map[common.Address]AssetState, error) {
	if len(assets) == 0 {
		return map[common.Address]AssetState{}, nil
	}
	calls := make([]multicall.Call3, 0, len(assets))
	for _, a := range assets {
		b := new(abi.Builder)
		b.Address(a)
		calls = append(calls, multicall.Call3{
			Target:       r.oracle,
			AllowFailure: false,
			Data:         b.Finish(sigGetAssetConfig.Fn()),
		})
	}
	r.log.DebugContext(ctx, "reading asset states",
		slog.String("op", "get_asset_states"),
		slog.String("oracle", r.oracle.Hex()),
		slog.Int("assets", len(assets)),
	)
	start := time.Now()
	raw, err := r.client.CallContract(ctx, ethereum.CallMsg{
		To:   &r.multicall,
		Data: multicall.EncodeAggregate3(calls),
	}, block)
	if err != nil {
		return nil, perrors.New(perrors.KindRPC, true, fmt.Errorf("multicall getAssetConfig: %w", err))
	}
	results, err := multicall.DecodeResult(raw)
	if err != nil {
		return nil, perrors.New(perrors.KindRPC, false, fmt.Errorf("decode multicall result: %w", err))
	}
	if len(results) != len(assets) {
		return nil, perrors.Newf(perrors.KindRPC, false, "multicall returned %d results for %d calls", len(results), len(assets))
	}

	states := make(map[common.Address]AssetState, len(assets))
	for i, res := range results {
		if !res.Success {
			return nil, perrors.Newf(perrors.KindRPC, false, "getAssetConfig(%s) reverted", assets[i])
		}
		state, err := decodeAssetState(res.Data)
		if err != nil {
			return nil, perrors.New(perrors.KindRPC, false, fmt.Errorf("decode asset state %s: %w", assets[i], err))
		}
		states[assets[i]] = state
		r.log.DebugContext(ctx, "asset state read",
			slog.String("op", "get_asset_states"),
			slog.String("asset_address", assets[i].Hex()),
			slog.Bool("configured", state.Configured),
			slog.String("last_price", state.LastPrice.String()),
			slog.Uint64("last_price_timestamp", state.LastPriceTimestamp),
			slog.String("breaker_threshold_bps", fmt.Sprintf("%d", state.CircuitBreakerThreshold)),
		)
	}
	r.log.InfoContext(ctx, "asset states read",
		slog.String("op", "get_asset_states"),
		slog.Int("assets", len(states)),
		slog.Duration("duration", time.Since(start)),
	)
	return states, nil
}

// MaxPriceAge reads the oracle's read-path freshness window (seconds).
func (r *Reader) MaxPriceAge(ctx context.Context) (uint64, error) {
	ret, err := r.call(ctx, sigMaxPriceAge.Fn())
	if err != nil {
		return 0, err
	}
	v, err := abi.NewDecoder(ret).Uint256()
	if err != nil {
		return 0, perrors.New(perrors.KindRPC, false, fmt.Errorf("decode maxPriceAge: %w", err))
	}
	return v.Uint64(), nil
}

// AnchorWindow reads the oracle's cumulative-cap anchor window (seconds).
func (r *Reader) AnchorWindow(ctx context.Context) (uint64, error) {
	ret, err := r.call(ctx, sigAnchorWindow.Fn())
	if err != nil {
		return 0, err
	}
	v, err := abi.NewDecoder(ret).Uint256()
	if err != nil {
		return 0, perrors.New(perrors.KindRPC, false, fmt.Errorf("decode anchorWindow: %w", err))
	}
	return v.Uint64(), nil
}

// Keeper reads the oracle's authorized keeper address.
func (r *Reader) Keeper(ctx context.Context) (common.Address, error) {
	ret, err := r.call(ctx, sigKeeper.Fn())
	if err != nil {
		return common.Address{}, err
	}
	addr, err := abi.NewDecoder(ret).Address()
	if err != nil {
		return common.Address{}, perrors.New(perrors.KindRPC, false, fmt.Errorf("decode keeper: %w", err))
	}
	return addr, nil
}

func (r *Reader) call(ctx context.Context, calldata []byte) ([]byte, error) {
	ret, err := r.client.CallContract(ctx, ethereum.CallMsg{To: &r.oracle, Data: calldata}, nil)
	if err != nil {
		return nil, perrors.New(perrors.KindRPC, true, fmt.Errorf("oracle call: %w", err))
	}
	return ret, nil
}
