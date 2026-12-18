// Package sanity cross-checks Pyth-derived prices against independent
// market data sources (Polygon/Massive, Alpha Vantage) to catch corrupt
// or wildly wrong feeds. The checker is intentionally non-blocking: it
// logs errors on deviation but never prevents a push. This lets us
// observe signal quality before deciding to enforce.
package sanity

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/holiman/uint256"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/config"
	"github.com/oku-trade/poppie/pkg/secrets"
)

// Source provides reference prices for stock tickers. Implementations
// call external market data APIs. A nil return for a ticker means the
// source has no data — it is not an error.
type Source interface {
	// Name identifies this source in logs (e.g. "polygon", "alphavantage").
	Name() string
	// GetPrices fetches current/recent prices for the given stock tickers.
	// Returns a map of ticker -> price in USD (float64). Missing tickers
	// are omitted from the map (not an error).
	GetPrices(ctx context.Context, tickers []string) (map[string]float64, error)
}

// Checker compares Pyth-derived final prices against independent sources.
// It is non-blocking: deviations are logged but never prevent the push.
type Checker struct {
	log          *slog.Logger
	sources      []Source
	thresholdPct float64 // e.g. 15.0 means 15%
}

// New creates a Checker with the given sources and deviation threshold.
// If no sources are configured (both API keys missing), returns nil.
func New(log *slog.Logger, cfg *config.Config, provider secrets.Provider) *Checker {
	var sources []Source

	if cfg.PolygonAPIKeySecretName != "" {
		key, err := provider.GetSecret(context.Background(), cfg.PolygonAPIKeySecretName)
		if err != nil {
			log.Warn("failed to resolve polygon api key — polygon sanity source disabled",
				slog.String("component", "sanity"),
				slog.String("error", err.Error()),
			)
		} else {
			sources = append(sources, NewPolygon(log, key))
		}
	}

	if cfg.AlphaVantageAPIKeySecretName != "" {
		key, err := provider.GetSecret(context.Background(), cfg.AlphaVantageAPIKeySecretName)
		if err != nil {
			log.Warn("failed to resolve alphavantage api key — alphavantage sanity source disabled",
				slog.String("component", "sanity"),
				slog.String("error", err.Error()),
			)
		} else {
			sources = append(sources, NewAlphaVantage(log, key))
		}
	}

	if len(sources) == 0 {
		log.Info("no sanity check sources configured — sanity checks disabled",
			slog.String("component", "sanity"),
		)
		return nil
	}

	threshold := cfg.SanityThresholdPct
	if threshold <= 0 {
		threshold = 15.0 // default 15%
	}

	log.Info("sanity checker initialized",
		slog.String("component", "sanity"),
		slog.Int("sources", len(sources)),
		slog.Float64("threshold_pct", threshold),
	)

	return &Checker{
		log:          log.With(slog.String("component", "sanity")),
		sources:      sources,
		thresholdPct: threshold,
	}
}

// Check compares final prices (18-decimal uint256) against reference
// sources. It logs errors for deviations but never returns an error —
// the push pipeline should always continue.
//
// assetPrices maps asset label (e.g. "NVDAon") to the final 18-decimal
// price that will be pushed on-chain.
func (c *Checker) Check(ctx context.Context, assets []chains.Asset, assetPrices map[string]*uint256.Int) {
	// Build ticker list — strip the "on" suffix from Ondo labels to get
	// the stock ticker (e.g. "NVDAon" -> "NVDA").
	tickers := make([]string, 0, len(assetPrices))
	labelToTicker := make(map[string]string, len(assetPrices))
	for _, a := range assets {
		if _, ok := assetPrices[a.Label]; !ok {
			continue
		}
		ticker := ondoLabelToTicker(a.Label)
		tickers = append(tickers, ticker)
		labelToTicker[a.Label] = ticker
	}
	if len(tickers) == 0 {
		return
	}

	for _, src := range c.sources {
		refPrices, err := src.GetPrices(ctx, tickers)
		if err != nil {
			c.log.WarnContext(ctx, "sanity source failed",
				slog.String("op", "sanity_check"),
				slog.String("source", src.Name()),
				slog.String("error", err.Error()),
			)
			continue
		}

		for label, finalPrice := range assetPrices {
			ticker := labelToTicker[label]
			refPrice, ok := refPrices[ticker]
			if !ok || refPrice <= 0 {
				continue
			}

			// Convert 18-decimal uint256 to float64 USD for comparison.
			ourPriceUSD := uint256ToFloat(finalPrice)
			if ourPriceUSD <= 0 {
				continue
			}

			deviationPct := abs((ourPriceUSD - refPrice) / refPrice * 100)

			if deviationPct > c.thresholdPct {
				c.log.ErrorContext(ctx, "sanity check deviation exceeded",
					slog.String("op", "sanity_check"),
					slog.String("error_kind", "sanity_deviation"),
					slog.String("source", src.Name()),
					slog.String("asset", label),
					slog.String("ticker", ticker),
					slog.Float64("our_price_usd", ourPriceUSD),
					slog.Float64("ref_price_usd", refPrice),
					slog.Float64("deviation_pct", deviationPct),
					slog.Float64("threshold_pct", c.thresholdPct),
				)
			} else {
				c.log.DebugContext(ctx, "sanity check passed",
					slog.String("op", "sanity_check"),
					slog.String("source", src.Name()),
					slog.String("asset", label),
					slog.String("ticker", ticker),
					slog.Float64("our_price_usd", ourPriceUSD),
					slog.Float64("ref_price_usd", refPrice),
					slog.Float64("deviation_pct", deviationPct),
				)
			}
		}
	}
}

// ondoLabelToTicker converts "NVDAon" -> "NVDA", "SPYon" -> "SPY", etc.
func ondoLabelToTicker(label string) string {
	return strings.TrimSuffix(label, "on")
}

// uint256ToFloat converts an 18-decimal uint256 price to a float64 USD value.
func uint256ToFloat(v *uint256.Int) float64 {
	if v == nil || v.IsZero() {
		return 0
	}
	// Divide by 1e18 using float — this is only for comparison, not on-chain math.
	f := new(uint256.Int).Set(v).Float64()
	return f / 1e18
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// FormatDeviationBps converts a percentage deviation to a human-friendly string.
func FormatDeviationBps(pct float64) string {
	return fmt.Sprintf("%.1f%%", pct)
}
