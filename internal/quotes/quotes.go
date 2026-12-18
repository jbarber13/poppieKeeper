// Package quotes provides timestamped second-source stock quotes for the
// stock-price gate. Every quote carries the vendor's own timestamp, and the
// price is the raw stock price.
package quotes

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // America/New_York in any container

	"github.com/oku-trade/poppie/internal/httpx"
)

// Vendor base URLs.
const (
	AlphaVantageURL = "https://www.alphavantage.co"
	PolygonURL      = "https://api.polygon.io"
)

// Quote is one vendor quote.
type Quote struct {
	Price float64
	// Time is the vendor's trade or quote time, not the fetch time.
	Time time.Time
	// Field is the vendor field used.
	Field string
}

// Source returns quotes by ticker. A missing ticker is "no data"; an error
// means the whole source failed.
type Source interface {
	Name() string
	Quotes(ctx context.Context, tickers []string) (map[string]Quote, error)
}

func newYork() *time.Location {
	l, err := time.LoadLocation("America/New_York")
	if err != nil {
		panic(err) // embedded by time/tzdata
	}
	return l
}

// AlphaVantage reads REALTIME_BULK_QUOTES (up to 100 symbols per call).
// During extended hours "close" is the regular close and only
// extended_hours_quote is live. The key can only go in the query string;
// httpx keeps it out of errors.
type AlphaVantage struct {
	base, key string
	http      *httpx.Client
}

// NewAlphaVantage returns the production client.
func NewAlphaVantage(key string) *AlphaVantage { return NewAlphaVantageAt(AlphaVantageURL, key) }

// NewAlphaVantageAt is NewAlphaVantage against another base URL (tests only).
func NewAlphaVantageAt(base, key string) *AlphaVantage {
	return &AlphaVantage{base: strings.TrimRight(base, "/"), key: key, http: httpx.New("alphavantage", 10*time.Second, 3)}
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
	ny := newYork()
	out := map[string]Quote{}
	for start := 0; start < len(tickers); start += 100 {
		end := min(start+100, len(tickers))
		q := url.Values{"function": {"REALTIME_BULK_QUOTES"}, "symbol": {strings.ToUpper(strings.Join(tickers[start:end], ","))}, "apikey": {a.key}}
		var resp avBulk
		code, err := a.http.GetJSON(ctx, a.base+"/query?"+q.Encode(), nil, &resp)
		if err != nil {
			return nil, err
		}
		if code < 200 || code > 299 {
			return nil, fmt.Errorf("alphavantage: HTTP %d", code)
		}
		if len(resp.Data) == 0 && resp.Message != "" {
			return nil, fmt.Errorf("alphavantage: vendor message (%d chars)", len(resp.Message))
		}
		for _, d := range resp.Data {
			ts, err := time.ParseInLocation("2006-01-02 15:04:05.000", d.Timestamp, ny)
			if err != nil {
				if ts, err = time.ParseInLocation("2006-01-02 15:04:05", d.Timestamp, ny); err != nil {
					continue
				}
			}
			// Outside the regular session only the extended-hours quote counts,
			// never the old close under a fresh timestamp (KEEP-3).
			field, raw := "close", d.Close
			if !inRegularSession(ts, ny) {
				if d.ExtendedHoursQuote == "" {
					continue
				}
				field, raw = "extended_hours_quote", d.ExtendedHoursQuote
			}
			p, err := strconv.ParseFloat(raw, 64)
			if err != nil || !(p > 0) {
				continue
			}
			out[strings.ToUpper(d.Symbol)] = Quote{Price: p, Time: ts, Field: field}
		}
	}
	return out, nil
}

// inRegularSession reports 09:30-16:00 New York on a weekday.
func inRegularSession(t time.Time, ny *time.Location) bool {
	et := t.In(ny)
	if et.Weekday() == time.Saturday || et.Weekday() == time.Sunday {
		return false
	}
	m := et.Hour()*60 + et.Minute()
	return m >= 9*60+30 && m < 16*60
}

// Polygon reads the single-ticker snapshot, Workers at a time, with the key
// in the Authorization header. Uses lastTrade, else the last minute bar.
type Polygon struct {
	base, key string
	http      *httpx.Client
	Workers   int
}

// NewPolygon returns the production client.
func NewPolygon(key string) *Polygon { return NewPolygonAt(PolygonURL, key) }

// NewPolygonAt is NewPolygon against another base URL (tests only).
func NewPolygonAt(base, key string) *Polygon {
	return &Polygon{base: strings.TrimRight(base, "/"), key: key, http: httpx.New("polygon", 10*time.Second, 3), Workers: 8}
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
	} `json:"ticker"`
}

// Quotes fails only when every ticker failed.
func (p *Polygon) Quotes(ctx context.Context, tickers []string) (map[string]Quote, error) {
	out := map[string]Quote{}
	var lastErr error
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(1, p.Workers))
	for _, t := range tickers {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			q, ok, err := p.one(ctx, t)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				lastErr = err
			} else if ok {
				out[strings.ToUpper(t)] = q
			}
		}()
	}
	wg.Wait()
	if len(out) == 0 && lastErr != nil {
		return nil, lastErr
	}
	return out, nil
}

func (p *Polygon) one(ctx context.Context, t string) (Quote, bool, error) {
	var s polySnap
	code, err := p.http.GetJSON(ctx, p.base+"/v2/snapshot/locale/us/markets/stocks/tickers/"+url.PathEscape(strings.ToUpper(t)),
		http.Header{"Authorization": {"Bearer " + p.key}}, &s)
	if err != nil {
		return Quote{}, false, err
	}
	if code < 200 || code > 299 {
		return Quote{}, false, fmt.Errorf("polygon %s: HTTP %d", t, code)
	}
	switch {
	case s.Ticker.LastTrade.P > 0 && s.Ticker.LastTrade.T > 0:
		return Quote{Price: s.Ticker.LastTrade.P, Time: time.Unix(0, s.Ticker.LastTrade.T), Field: "lastTrade"}, true, nil
	case s.Ticker.Min.C > 0 && s.Ticker.Min.T > 0:
		return Quote{Price: s.Ticker.Min.C, Time: time.UnixMilli(s.Ticker.Min.T), Field: "min.c"}, true, nil
	}
	return Quote{}, false, nil
}
