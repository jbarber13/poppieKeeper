// Package quotes provides timestamped second-source stock quotes for the
// stock-price gate (D11). Every quote carries the vendor's own timestamp, and
// the price is the raw stock price.
package quotes

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/oku-trade/poppie/internal/httpx"
)

// AlpacaURL is Alpaca's market data API (not the trading API).
const AlpacaURL = "https://data.alpaca.markets"

// alpacaBatch is the number of symbols per snapshots request.
const alpacaBatch = 100

// Quote is one vendor quote.
type Quote struct {
	Price float64
	// Time is the vendor's trade time, not the fetch time.
	Time time.Time
}

// Source returns quotes by ticker. A missing ticker is "no data"; an error
// means the whole source failed.
type Source interface {
	Name() string
	Quotes(ctx context.Context, tickers []string) (map[string]Quote, error)
}

// Alpaca reads multi-symbol snapshots from one feed (the profile's
// stock_gate.feed; the free one is IEX, "iex"), with the credentials in
// headers only.
//
// The gate compares the Data Streams mid with the quote and judges freshness
// by the quote's own time. Alpaca's latestTrade is used in every session: it
// is an execution at the market, and its time is when it printed, so a name
// that has not traded on the feed within the session's max_quote_age is "no
// data" rather than an old price under a fresh time. latestQuote is not used:
// on IEX it is that venue's own book, not the NBBO, and outside the regular session it is often
// one-sided or wide, so its midpoint is not comparable with the consolidated
// mid of the Data Streams report. IEX trades only 08:00-17:00 ET, so before
// 08:00 and after 17:00 every name is stale.
type Alpaca struct {
	base, key, secret, feed string
	http                    *httpx.Client
}

// NewAlpaca returns the production client for feed.
func NewAlpaca(key, secret, feed string) *Alpaca { return NewAlpacaAt(AlpacaURL, key, secret, feed) }

// NewAlpacaAt is NewAlpaca against another base URL (tests only).
func NewAlpacaAt(base, key, secret, feed string) *Alpaca {
	return &Alpaca{base: strings.TrimRight(base, "/"), key: key, secret: secret, feed: feed, http: httpx.New("alpaca", 10*time.Second, 3)}
}

func (a *Alpaca) Name() string { return "alpaca" }

type alpacaSnapshot struct {
	LatestTrade *struct {
		P float64   `json:"p"`
		T time.Time `json:"t"`
	} `json:"latestTrade"`
}

// Quotes fails if any request fails; a symbol without a positive, dated
// latest trade is missing.
func (a *Alpaca) Quotes(ctx context.Context, tickers []string) (map[string]Quote, error) {
	h := http.Header{}
	h.Set("APCA-API-KEY-ID", a.key)
	h.Set("APCA-API-SECRET-KEY", a.secret)
	out := map[string]Quote{}
	for start := 0; start < len(tickers); start += alpacaBatch {
		syms := strings.ToUpper(strings.Join(tickers[start:min(start+alpacaBatch, len(tickers))], ","))
		q := url.Values{"feed": {a.feed}, "symbols": {syms}}
		var resp map[string]*alpacaSnapshot
		code, err := a.http.GetJSON(ctx, a.base+"/v2/stocks/snapshots?"+q.Encode(), h, &resp)
		if err != nil {
			return nil, err
		}
		if code < 200 || code > 299 {
			return nil, fmt.Errorf("alpaca: HTTP %d", code)
		}
		for sym, s := range resp {
			if s == nil || s.LatestTrade == nil || !(s.LatestTrade.P > 0) || s.LatestTrade.T.IsZero() {
				continue
			}
			out[strings.ToUpper(sym)] = Quote{Price: s.LatestTrade.P, Time: s.LatestTrade.T}
		}
	}
	return out, nil
}
