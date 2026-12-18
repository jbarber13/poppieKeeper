package ondo

import (
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/holiman/uint256"
	"resty.dev/v3"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/perrors"
)

// apiCacheTTL bounds how long one API snapshot serves multipliers. One
// fetch covers every asset in a push run; long-running server processes
// refresh on the next run.
const apiCacheTTL = 30 * time.Second

// apiFetcher resolves multipliers from the Ondo GM API:
//
//	GET /v1/assets/all/prices/latest  (header x-api-key)
//	multiplier = primaryMarket.price / underlyingMarket.price
//
// matching the previous keeper's math at 18-decimal precision.
type apiFetcher struct {
	http *resty.Client
	log  *slog.Logger

	mu        sync.Mutex
	cache     map[string]*uint256.Int // keyed by primaryMarket.symbol
	fetchedAt time.Time
}

// NewAPIFetcher constructs the Ondo GM API multiplier source.
func NewAPIFetcher(log *slog.Logger, baseURL, apiKey string) Fetcher {
	c := resty.New().SetBaseURL(baseURL).SetHeader("x-api-key", apiKey)
	return &apiFetcher{
		http: c,
		log:  log.With(slog.String("component", "multiplier")),
	}
}

// ondoPricesResponse mirrors /v1/assets/all/prices/latest.
type ondoPricesResponse []struct {
	PrimaryMarket struct {
		Symbol string `json:"symbol"`
		Price  string `json:"price"`
	} `json:"primaryMarket"`
	UnderlyingMarket struct {
		Ticker string `json:"ticker"`
		Price  string `json:"price"`
	} `json:"underlyingMarket"`
}

func (f *apiFetcher) GetMultiplier(ctx context.Context, asset chains.Asset) (*uint256.Int, error) {
	if asset.Multiplier.Type != chains.MultiplierOndoGM {
		return nil, perrors.Newf(perrors.KindMultiplier, false, "asset %s: ondo api source only supports ondoGM assets", asset.Label)
	}
	multipliers, err := f.getAll(ctx)
	if err != nil {
		return nil, err
	}
	v, ok := multipliers[asset.Label]
	if !ok {
		return nil, perrors.Newf(perrors.KindMultiplier, false, "asset %s: not present in ondo api response", asset.Label)
	}
	f.log.DebugContext(ctx, "api multiplier resolved",
		slog.String("op", "get_multiplier"),
		slog.String("asset", asset.Label),
		slog.String("source", "ondo_api"),
		slog.String("multiplier_18dec", v.Dec()),
	)
	return v, nil
}

// getAll returns the cached multiplier snapshot, refreshing it when stale.
func (f *apiFetcher) getAll(ctx context.Context) (map[string]*uint256.Int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cache != nil && time.Since(f.fetchedAt) < apiCacheTTL {
		return f.cache, nil
	}

	start := time.Now()
	var out ondoPricesResponse
	res, err := f.http.R().
		SetContext(ctx).
		SetResult(&out).
		Get("/v1/assets/all/prices/latest")
	if err != nil {
		return nil, perrors.New(perrors.KindMultiplier, true, fmt.Errorf("ondo api request: %w", err))
	}
	if res.IsStatusFailure() {
		return nil, perrors.Newf(perrors.KindMultiplier, true, "ondo api status %d: %s", res.StatusCode(), res.String())
	}

	multipliers := make(map[string]*uint256.Int, len(out))
	for _, entry := range out {
		symbol := entry.PrimaryMarket.Symbol
		tokenPrice, err := ParseDecimal18(entry.PrimaryMarket.Price)
		if err != nil || tokenPrice.IsZero() {
			continue // mirror the previous keeper: skip non-positive entries
		}
		stockPrice, err := ParseDecimal18(entry.UnderlyingMarket.Price)
		if err != nil || stockPrice.IsZero() {
			continue
		}
		// multiplier = tokenPrice * 1e18 / stockPrice
		m, overflow := new(uint256.Int).MulDivOverflow(tokenPrice, oneE18, stockPrice)
		if overflow || m.IsZero() {
			continue
		}
		multipliers[symbol] = m
	}
	f.log.InfoContext(ctx, "ondo api multipliers fetched",
		slog.String("op", "get_multiplier"),
		slog.Int("entries", len(out)),
		slog.Int("multipliers", len(multipliers)),
		slog.Duration("duration", time.Since(start)),
	)
	f.cache = multipliers
	f.fetchedAt = time.Now()
	return multipliers, nil
}

// ParseDecimal18 parses a non-negative decimal string (e.g. "184.1234")
// into an 18-decimal uint256, truncating sub-wei precision.
//
// It uses big.Float for parsing so it handles arbitrary decimal formats
// correctly (scientific notation, leading dots, etc.) and then converts
// to big.Int -> uint256.Int. Slower than string manipulation but more
// obviously correct for financial math.
func ParseDecimal18(s string) (*uint256.Int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("invalid decimal %q", s)
	}

	f, _, err := new(big.Float).SetPrec(256).Parse(s, 10)
	if err != nil {
		return nil, fmt.Errorf("invalid decimal %q: %w", s, err)
	}
	if f.Sign() < 0 {
		return nil, fmt.Errorf("invalid decimal %q: negative", s)
	}

	// Multiply by 1e18, then truncate to integer.
	e18 := new(big.Float).SetPrec(256).SetInt(new(big.Int).SetUint64(1_000_000_000_000_000_000))
	scaled := new(big.Float).SetPrec(256).Mul(f, e18)

	// Truncate (round toward zero) to big.Int.
	bi, _ := scaled.Int(nil)

	// Convert big.Int -> uint256.Int.
	out, overflow := uint256.FromBig(bi)
	if overflow {
		return nil, fmt.Errorf("decimal %q overflows uint256", s)
	}
	return out, nil
}
