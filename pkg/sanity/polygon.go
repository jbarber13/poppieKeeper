package sanity

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"resty.dev/v3"
)

// polygon implements Source using the Polygon.io (Massive) snapshot API.
// One API call returns prices for all US tickers; we filter client-side.
type polygon struct {
	log  *slog.Logger
	http *resty.Client
}

// NewPolygon creates a Polygon/Massive sanity source.
func NewPolygon(log *slog.Logger, apiKey string) Source {
	c := resty.New().
		SetBaseURL("https://api.polygon.io").
		SetQueryParam("apiKey", apiKey).
		SetTimeout(10 * time.Second)
	return &polygon{
		log:  log.With(slog.String("source", "polygon")),
		http: c,
	}
}

func (p *polygon) Name() string { return "polygon" }

// snapshotResponse is the Polygon /v2/snapshot/locale/us/markets/stocks/tickers response.
type snapshotResponse struct {
	Status  string           `json:"status"`
	Tickers []snapshotTicker `json:"tickers"`
}

type snapshotTicker struct {
	Ticker string       `json:"ticker"`
	Day    snapshotDay  `json:"day"`
	Min    snapshotMin  `json:"min"`
	PrevDay snapshotDay `json:"prevDay"`
}

type snapshotDay struct {
	Close float64 `json:"c"`
	Open  float64 `json:"o"`
	High  float64 `json:"h"`
	Low   float64 `json:"l"`
}

type snapshotMin struct {
	Close float64 `json:"c"`
}

func (p *polygon) GetPrices(ctx context.Context, tickers []string) (map[string]float64, error) {
	// Use per-ticker snapshots to stay within Starter tier.
	// The all-tickers snapshot requires a higher tier.
	result := make(map[string]float64, len(tickers))

	for _, ticker := range tickers {
		price, err := p.getTickerPrice(ctx, ticker)
		if err != nil {
			p.log.WarnContext(ctx, "polygon ticker fetch failed",
				slog.String("op", "sanity_fetch"),
				slog.String("ticker", ticker),
				slog.String("error", err.Error()),
			)
			continue
		}
		if price > 0 {
			result[ticker] = price
		}
	}

	return result, nil
}

type tickerSnapshotResponse struct {
	Status  string         `json:"status"`
	Ticker  snapshotTicker `json:"ticker"`
}

func (p *polygon) getTickerPrice(ctx context.Context, ticker string) (float64, error) {
	var resp tickerSnapshotResponse
	r, err := p.http.R().
		SetContext(ctx).
		SetResult(&resp).
		Get(fmt.Sprintf("/v2/snapshot/locale/us/markets/stocks/tickers/%s", strings.ToUpper(ticker)))
	if err != nil {
		return 0, fmt.Errorf("polygon request: %w", err)
	}
	if r.IsStatusFailure() {
		return 0, fmt.Errorf("polygon status %d: %s", r.StatusCode(), r.String())
	}

	// Prefer the latest minute bar, fall back to day close, then prev day.
	if resp.Ticker.Min.Close > 0 {
		return resp.Ticker.Min.Close, nil
	}
	if resp.Ticker.Day.Close > 0 {
		return resp.Ticker.Day.Close, nil
	}
	if resp.Ticker.PrevDay.Close > 0 {
		return resp.Ticker.PrevDay.Close, nil
	}
	return 0, nil
}
