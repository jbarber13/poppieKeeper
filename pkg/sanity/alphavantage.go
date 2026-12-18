package sanity

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"resty.dev/v3"
)

// alphaVantage implements Source using the Alpha Vantage REALTIME_BULK_QUOTES
// endpoint. One API call fetches up to 100 symbols including extended hours
// (pre-market and post-market, 4:00 AM - 8:00 PM ET).
type alphaVantage struct {
	log  *slog.Logger
	http *resty.Client
}

// NewAlphaVantage creates an Alpha Vantage sanity source.
func NewAlphaVantage(log *slog.Logger, apiKey string) Source {
	c := resty.New().
		SetBaseURL("https://www.alphavantage.co").
		SetQueryParam("apikey", apiKey).
		SetTimeout(15 * time.Second)
	return &alphaVantage{
		log:  log.With(slog.String("source", "alphavantage")),
		http: c,
	}
}

func (a *alphaVantage) Name() string { return "alphavantage" }

// bulkResponse is the Alpha Vantage REALTIME_BULK_QUOTES response.
type bulkResponse struct {
	Data []bulkQuote `json:"data"`
}

type bulkQuote struct {
	Symbol string `json:"symbol"`
	Open   string `json:"open"`
	High   string `json:"high"`
	Low    string `json:"low"`
	Price  string `json:"price"`
	Volume string `json:"volume"`
}

func (a *alphaVantage) GetPrices(ctx context.Context, tickers []string) (map[string]float64, error) {
	if len(tickers) == 0 {
		return nil, nil
	}

	// Bulk endpoint accepts up to 100 symbols comma-separated.
	symbols := strings.Join(tickers, ",")

	var resp bulkResponse
	r, err := a.http.R().
		SetContext(ctx).
		SetResult(&resp).
		SetQueryParams(map[string]string{
			"function": "REALTIME_BULK_QUOTES",
			"symbol":   strings.ToUpper(symbols),
		}).
		Get("/query")
	if err != nil {
		return nil, fmt.Errorf("alphavantage request: %w", err)
	}
	if r.IsStatusFailure() {
		return nil, fmt.Errorf("alphavantage status %d: %s", r.StatusCode(), r.String())
	}

	if len(resp.Data) == 0 {
		a.log.WarnContext(ctx, "alphavantage returned no quotes",
			slog.String("op", "sanity_fetch"),
			slog.Int("requested", len(tickers)),
		)
		return nil, nil
	}

	result := make(map[string]float64, len(resp.Data))
	for _, q := range resp.Data {
		if q.Price == "" {
			continue
		}
		price, err := strconv.ParseFloat(q.Price, 64)
		if err != nil {
			a.log.WarnContext(ctx, "alphavantage parse price failed",
				slog.String("op", "sanity_fetch"),
				slog.String("symbol", q.Symbol),
				slog.String("raw_price", q.Price),
				slog.String("error", err.Error()),
			)
			continue
		}
		if price > 0 {
			result[q.Symbol] = price
		}
	}

	a.log.DebugContext(ctx, "alphavantage bulk quotes fetched",
		slog.String("op", "sanity_fetch"),
		slog.Int("requested", len(tickers)),
		slog.Int("received", len(result)),
	)

	return result, nil
}
