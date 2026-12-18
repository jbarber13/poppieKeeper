// Package multiplier resolves the per-asset shares multiplier that
// converts an underlying Pyth price into the GM token's price (e.g. a
// token represents >1 share after dividend reinvestment).
//
// Sources, in priority order:
//
//  1. Ondo GM API (primary): multiplier = primaryMarket.price /
//     underlyingMarket.price, matching the previous keeper. Covers every
//     listed asset. Enabled when POPPIE_ONDO_API_KEY_SECRET is set.
//  2. On-chain SyntheticSharesOracle getSValue(address) (fallback): Ondo
//     pushes sValues on-chain, but coverage lags the API.
//
// Unlike the previous keeper there is no silent fallback to 1.0: if every
// configured source fails for an asset, pricing that asset fails loudly.
package ondo

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gfx-labs/ghost/abi"
	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/perrors"
	"github.com/oku-trade/poppie/pkg/secrets"
)

// Fetcher resolves the 18-decimal shares multiplier for an asset
// (1e18 == 1.0).
type Fetcher interface {
	GetMultiplier(ctx context.Context, asset chains.Asset) (*uint256.Int, error)
}

// New wires the configured multiplier sources: API-with-SSO-fallback when
// an Ondo API key is configured, SSO-only otherwise.
func New(log *slog.Logger, cfg *config.Config, chain chains.Chain, client evm.Client, provider secrets.Provider) (Fetcher, error) {
	sso := NewSSOFetcher(log, chain, client)
	if cfg.OndoAPIKeySecretName == "" {
		log.Warn("ondo api key not configured; multipliers come from the on-chain SyntheticSharesOracle only",
			slog.String("component", "multiplier"))
		return sso, nil
	}
	key, err := provider.GetSecret(context.Background(), cfg.OndoAPIKeySecretName)
	if err != nil {
		return nil, fmt.Errorf("resolve ondo api key: %w", err)
	}
	api := NewAPIFetcher(log, cfg.OndoAPIURL, key)
	return NewFallback(log, api, sso), nil
}

// --- Fallback chain ---

// fallbackFetcher tries the primary source and falls back per asset.
type fallbackFetcher struct {
	log      *slog.Logger
	primary  Fetcher
	fallback Fetcher
}

// NewFallback chains two fetchers: fallback is consulted only when the
// primary fails for an asset.
func NewFallback(log *slog.Logger, primary, fallback Fetcher) Fetcher {
	return &fallbackFetcher{
		log:      log.With(slog.String("component", "multiplier")),
		primary:  primary,
		fallback: fallback,
	}
}

func (f *fallbackFetcher) GetMultiplier(ctx context.Context, asset chains.Asset) (*uint256.Int, error) {
	v, err := f.primary.GetMultiplier(ctx, asset)
	if err == nil {
		return v, nil
	}
	f.log.WarnContext(ctx, "primary multiplier source failed, falling back to on-chain sValue",
		slog.String("op", "get_multiplier"),
		slog.String("asset", asset.Label),
		slog.String("error", err.Error()),
	)
	return f.fallback.GetMultiplier(ctx, asset)
}

// --- On-chain SyntheticSharesOracle source ---

// getSValue(address) on Ondo's SyntheticSharesOracle, keyed by the GM
// token address (verified against the live BSC deployment).
var sigGetSValue = abi.SIG("getSValue", abi.ADDRESS)

type ssoFetcher struct {
	client evm.Client
	sso    common.Address
	log    *slog.Logger
}

// NewSSOFetcher constructs the on-chain SyntheticSharesOracle source.
func NewSSOFetcher(log *slog.Logger, chain chains.Chain, client evm.Client) Fetcher {
	return &ssoFetcher{
		client: client,
		sso:    chain.SyntheticSharesOracle,
		log:    log.With(slog.String("component", "multiplier")),
	}
}

func (f *ssoFetcher) GetMultiplier(ctx context.Context, asset chains.Asset) (*uint256.Int, error) {
	switch asset.Multiplier.Type {
	case chains.MultiplierFixed:
		f.log.DebugContext(ctx, "using fixed multiplier",
			slog.String("op", "get_multiplier"),
			slog.String("asset", asset.Label),
			slog.String("multiplier_18dec", asset.Multiplier.FixedValue.Dec()),
		)
		return asset.Multiplier.FixedValue, nil
	case chains.MultiplierOndoGM:
		return f.getSValue(ctx, asset)
	default:
		return nil, perrors.Newf(perrors.KindConfig, false, "asset %s: unknown multiplier type %q", asset.Label, asset.Multiplier.Type)
	}
}

func (f *ssoFetcher) getSValue(ctx context.Context, asset chains.Asset) (*uint256.Int, error) {
	b := new(abi.Builder)
	b.Address(asset.Address)
	calldata := b.Finish(sigGetSValue.Fn())

	start := time.Now()
	ret, err := f.client.CallContract(ctx, ethereum.CallMsg{To: &f.sso, Data: calldata}, nil)
	if err != nil {
		return nil, perrors.New(perrors.KindMultiplier, true, fmt.Errorf("asset %s: getSValue call: %w", asset.Label, err))
	}
	v, err := abi.NewDecoder(ret).Uint256()
	if err != nil {
		return nil, perrors.New(perrors.KindMultiplier, false, fmt.Errorf("asset %s: decode sValue: %w", asset.Label, err))
	}
	if v.IsZero() {
		return nil, perrors.Newf(perrors.KindMultiplier, false, "asset %s: sValue is zero", asset.Label)
	}
	f.log.DebugContext(ctx, "sValue fetched",
		slog.String("op", "get_multiplier"),
		slog.String("asset", asset.Label),
		slog.String("source", "sso"),
		slog.String("sso", f.sso.Hex()),
		slog.String("asset_address", asset.Address.Hex()),
		slog.String("multiplier_18dec", v.Dec()),
		slog.Duration("duration", time.Since(start)),
	)
	return v, nil
}
