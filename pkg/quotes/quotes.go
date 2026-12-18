// Package quotes provides timestamped second-source stock quotes for the
// v2 keeper's blocking stock-price gate (D11). Unlike pkg/sanity, every
// quote carries the vendor's own timestamp so the gate can reject stale
// data, and the price is the raw stock price (no multiplier).
package quotes

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"resty.dev/v3"
)

// Quote is one vendor quote for a stock.
type Quote struct {
	Price float64
	// Time is the vendor's own trade/quote time, not the fetch time.
	Time time.Time
	// Field records which vendor field was used (for audit logs).
	Field string
}

// Source returns quotes for tickers. A ticker missing from the result
// means "no data" (not an error). An error means the whole source failed.
type Source interface {
	Name() string
	Quotes(ctx context.Context, tickers []string) (map[string]Quote, error)
}

var newYork = mustLoad("America/New_York")

func mustLoad(name string) *time.Location {
	l, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return l
}

func newHTTP(baseURL string) *resty.Client {
	return resty.New().
		SetBaseURL(strings.TrimRight(baseURL, "/")).
		SetTimeout(10 * time.Second).
		SetRetryCount(2).
		SetRetryWaitTime(500 * time.Millisecond).
		AddRetryConditions(func(r *resty.Response, err error) bool {
			return err != nil || r.StatusCode() == 429 || r.StatusCode() >= 500
		})
}

// --- Alpha Vantage REALTIME_BULK_QUOTES ---

// AlphaVantage reads REALTIME_BULK_QUOTES (premium, up to 100 symbols per
// call). Schema (from AV's sample): symbol, timestamp ("2024-10-18
// 19:59:55.291", US/Eastern), close, extended_hours_quote, ... There is
// no "price" field: during extended hours "close" is the regular-session
// close and extended_hours_quote is the live price.
type AlphaVantage struct {
	http   *resty.Client
	apiKey string
	log    *slog.Logger
	// Now is the clock used to choose regular vs extended fields.
	Now func() time.Time
}

func NewAlphaVantage(log *slog.Logger, baseURL, apiKey string) *AlphaVantage {
	if baseURL == "" {
		baseURL = "https://www.alphavantage.co"
	}
	return &AlphaVantage{http: newHTTP(baseURL), apiKey: apiKey, log: log, Now: time.Now}
}

func (a *AlphaVantage) Name() string { return "alphavantage" }

type avBulk struct {
	Data []struct {
		Symbol             string `json:"symbol"`
		Timestamp          string `json:"timestamp"`
		Close              string `json:"close"`
		ExtendedHoursQuote string `json:"extended_hours_quote"`
	} `json:"data"`
	Message string `json:"message"`
}

func (a *AlphaVantage) Quotes(ctx context.Context, tickers []string) (map[string]Quote, error) {
	out := map[string]Quote{}
	for start := 0; start < len(tickers); start += 100 {
		end := min(start+100, len(tickers))
		var resp avBulk
		r, err := a.http.R().SetContext(ctx).SetResult(&resp).SetQueryParams(map[string]string{
			"function": "REALTIME_BULK_QUOTES",
			"symbol":   strings.ToUpper(strings.Join(tickers[start:end], ",")),
			"apikey":   a.apiKey,
		}).Get("/query")
		if err != nil {
			return nil, fmt.Errorf("alphavantage: %w", err)
		}
		if r.IsStatusFailure() {
			return nil, fmt.Errorf("alphavantage: status %d", r.StatusCode())
		}
		if len(resp.Data) == 0 && resp.Message != "" {
			return nil, fmt.Errorf("alphavantage: %s", resp.Message)
		}
		for _, q := range resp.Data {
			ts, err := time.ParseInLocation("2006-01-02 15:04:05.000", q.Timestamp, newYork)
			if err != nil {
				ts, err = time.ParseInLocation("2006-01-02 15:04:05", q.Timestamp, newYork)
			}
			if err != nil {
				a.log.WarnContext(ctx, "alphavantage: bad timestamp", "symbol", q.Symbol, "timestamp", q.Timestamp)
				continue
			}
			// Regular session: close is the live price. Outside it, close
			// is the previous regular close, so only the extended-hours
			// quote counts; without one the ticker has no data (never the
			// old close under a fresh timestamp, KEEP-3).
			field, raw := "close", q.Close
			if !inRegularSession(ts) {
				if q.ExtendedHoursQuote == "" {
					continue
				}
				field, raw = "extended_hours_quote", q.ExtendedHoursQuote
			}
			p, err := strconv.ParseFloat(raw, 64)
			if err != nil || p <= 0 {
				continue
			}
			out[strings.ToUpper(q.Symbol)] = Quote{Price: p, Time: ts, Field: field}
		}
	}
	return out, nil
}

// inRegularSession reports 09:30-16:00 US/Eastern on a weekday.
func inRegularSession(t time.Time) bool {
	et := t.In(newYork)
	if et.Weekday() == time.Saturday || et.Weekday() == time.Sunday {
		return false
	}
	m := et.Hour()*60 + et.Minute()
	return m >= 9*60+30 && m < 16*60
}

// --- Polygon / Massive single-ticker snapshot ---

// Polygon reads /v2/snapshot/locale/us/markets/stocks/tickers/{T}, one
// call per ticker, Workers at a time. Uses lastTrade (price, SIP ns
// timestamp); falls back to the last minute bar.
type Polygon struct {
	http   *resty.Client
	apiKey string
	// Workers is the number of tickers fetched concurrently (default 8),
	// so 500 names fit inside the run timeout.
	Workers int
}

func NewPolygon(baseURL, apiKey string) *Polygon {
	if baseURL == "" {
		baseURL = "https://api.polygon.io"
	}
	return &Polygon{http: newHTTP(baseURL), apiKey: apiKey, Workers: 8}
}

func (p *Polygon) Name() string { return "polygon" }

type polySnap struct {
	Ticker struct {
		LastTrade struct {
			P float64 `json:"p"`
			T int64   `json:"t"` // ns
		} `json:"lastTrade"`
		Min struct {
			C float64 `json:"c"`
			T int64   `json:"t"` // ms
		} `json:"min"`
		Updated int64 `json:"updated"` // ns
	} `json:"ticker"`
	Status string `json:"status"`
}

func (p *Polygon) Quotes(ctx context.Context, tickers []string) (map[string]Quote, error) {
	out := map[string]Quote{}
	var lastErr error
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(1, p.Workers))
	for _, t := range tickers {
		wg.Add(1)
		sem <- struct{}{}
		go func(t string) {
			defer wg.Done()
			defer func() { <-sem }()
			q, ok, err := p.one(ctx, t)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				lastErr = err
				return
			}
			if ok {
				out[strings.ToUpper(t)] = q
			}
		}(t)
	}
	wg.Wait()
	if len(out) == 0 && lastErr != nil {
		return nil, lastErr
	}
	return out, nil
}

func (p *Polygon) one(ctx context.Context, t string) (Quote, bool, error) {
	var s polySnap
	r, err := p.http.R().SetContext(ctx).SetResult(&s).SetQueryParam("apiKey", p.apiKey).
		Get("/v2/snapshot/locale/us/markets/stocks/tickers/" + strings.ToUpper(t))
	if err != nil || r.IsStatusFailure() {
		if err == nil {
			err = fmt.Errorf("status %d", r.StatusCode())
		}
		return Quote{}, false, fmt.Errorf("polygon %s: %w", t, err)
	}
	switch {
	case s.Ticker.LastTrade.P > 0 && s.Ticker.LastTrade.T > 0:
		return Quote{Price: s.Ticker.LastTrade.P, Time: time.Unix(0, s.Ticker.LastTrade.T), Field: "lastTrade"}, true, nil
	case s.Ticker.Min.C > 0 && s.Ticker.Min.T > 0:
		return Quote{Price: s.Ticker.Min.C, Time: time.UnixMilli(s.Ticker.Min.T), Field: "min.c"}, true, nil
	}
	return Quote{}, false, nil
}
